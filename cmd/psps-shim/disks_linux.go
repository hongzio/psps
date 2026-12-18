package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/hongzio/psps/internal/ext4"
	"github.com/hongzio/psps/internal/vmexec"
	"golang.org/x/sys/unix"
)

// initState is how a krun VM's start goes, as vmexec's Status says it: its
// disks are readied first, which a resize can make minutes, and only then
// does its main process start. A shutdown asked for before then waits for
// the disks: a resize cut short leaves a filesystem nobody can mount.
type initState struct {
	mu sync.Mutex
	st vmexec.InitStatus
	// stop ends the main process, once it runs; pending is a shutdown
	// asked for before it did.
	stop    func(grace time.Duration)
	pending bool
}

func (s *initState) status() vmexec.InitStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.st
	st.Disks = append([]vmexec.DiskStatus(nil), s.st.Disks...)
	return st
}

// doing says what the VM is at, to Status and its console.
func (s *initState) doing(format string, args ...any) {
	what := fmt.Sprintf(format, args...)
	s.mu.Lock()
	s.st.Doing = what
	s.mu.Unlock()
	fmt.Fprintln(os.Stderr, "psps-shim:", what)
}

// shutdown ends the main process, or once it starts, if the disks are
// not ready yet.
func (s *initState) shutdown(grace time.Duration) {
	s.mu.Lock()
	stop := s.stop
	if stop == nil {
		s.pending = true
	}
	s.mu.Unlock()
	if stop != nil {
		stop(grace)
	}
}

// start runs start (the main process) unless a shutdown came first, and
// makes stop what a shutdown does from then on; it says whether it ran.
func (s *initState) start(disks []vmexec.DiskStatus, start func() error, stop func(time.Duration)) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st = vmexec.InitStatus{Ready: true, Disks: disks}
	if s.pending {
		return false, nil
	}
	if err := start(); err != nil {
		return false, err
	}
	s.stop = stop
	return true, nil
}

// prepareDisks readies and mounts each disk (prepareDisk).
func prepareDisks(disks []vmexec.InitDisk, ist *initState) ([]vmexec.DiskStatus, error) {
	var out []vmexec.DiskStatus
	for _, d := range disks {
		st, err := prepareDisk(d, ist)
		if err != nil {
			return out, err
		}
		if st.Problem != "" {
			fmt.Fprintf(os.Stderr, "psps-shim: %s: %s\n", d.Dir, st.Problem)
		}
		out = append(out, st)
	}
	return out, nil
}

// prepareDisk makes a filesystem on a disk that has none, checks one that
// was not left clean and resizes one whose size is not the one asked for
// (vmexec.PlanDisk), then mounts it. What cannot be done is said in its
// Problem, and it is mounted all the same, as it was before: only a disk
// that does not mount keeps the VM from starting.
func prepareDisk(d vmexec.InitDisk, ist *initState) (vmexec.DiskStatus, error) {
	st := vmexec.DiskStatus{Dir: d.Dir}
	sb, device, sbErr := readDisk(d.Device)
	plan, err := vmexec.PlanDisk(sb, sbErr, device, d.Size)
	if err != nil {
		st.Problem = fmt.Sprintf("not looked at: %v", err)
	}
	switch {
	case plan.Format:
		ist.doing("making a filesystem on %s", d.Dir)
		args := []string{"-q", "-F", "-E", "lazy_itable_init=1,lazy_journal_init=1,discard", d.Device}
		if plan.Size > 0 {
			args = append(args, strconv.FormatInt(plan.Size>>10, 10)+"k")
		}
		if out, err := exec.Command("mkfs.ext4", args...).CombinedOutput(); err != nil {
			return st, fmt.Errorf("making a filesystem on %s: %w: %s", d.Device, err, bytes.TrimSpace(out))
		}
	case plan.Resize:
		verb := "growing"
		if plan.Shrink {
			verb = "shrinking"
		}
		ist.doing("checking %s before %s it from %s to %s", d.Dir, verb, gib(sb.Size()), gib(plan.Size))
		if code, out := fsck(d.Device, "-f"); code >= 4 {
			st.Problem = fmt.Sprintf("not resized to %s: e2fsck found errors it fixes only when asked (%s); stop the isolation and run e2fsck -f -y on its volume", gib(plan.Size), lastLine(out))
			break
		}
		ist.doing("%s %s from %s to %s", verb, d.Dir, gib(sb.Size()), gib(plan.Size))
		out, err := exec.Command("resize2fs", d.Device, strconv.FormatInt(plan.Size>>10, 10)+"K").CombinedOutput()
		if err != nil {
			st.Problem = fmt.Sprintf("not resized to %s: resize2fs: %s", gib(plan.Size), lastLine(string(out)))
			break
		}
		if plan.Shrink {
			// What lay past the new end, moved inside by resize2fs, is
			// still held by the Mac until it is let go.
			ist.doing("giving what %s no longer holds back to the Mac", d.Dir)
			if err := discard(d.Device, plan.Size, device); err != nil {
				fmt.Fprintf(os.Stderr, "psps-shim: %s: discard: %v\n", d.Dir, err)
			}
		}
	case plan.Check:
		ist.doing("checking %s, which was not left clean", d.Dir)
		if code, out := fsck(d.Device); code >= 4 {
			st.Problem = fmt.Sprintf("e2fsck found errors it fixes only when asked (%s); stop the isolation and run e2fsck -f -y on its volume", lastLine(out))
		}
	}
	if err := os.MkdirAll(d.Dir, 0o755); err != nil {
		return st, err
	}
	if err := unix.Mount(d.Device, d.Dir, "ext4", unix.MS_RELATIME, "discard"); err != nil {
		return st, fmt.Errorf("mounting %s at %s: %w", d.Device, d.Dir, err)
	}
	if sb, _, err := readDisk(d.Device); err == nil {
		st.Size = sb.Size()
	}
	return st, nil
}

// readDisk reads a disk's superblock and its size.
func readDisk(dev string) (ext4.Super, int64, error) {
	f, err := os.Open(dev)
	if err != nil {
		return ext4.Super{}, 0, err
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return ext4.Super{}, 0, err
	}
	sb, err := ext4.Read(f)
	return sb, size, err
}

// fsck runs e2fsck -p (preen: what is safe to fix without asking) with
// extra, and returns its exit code: 4 and up are errors left as they were.
func fsck(dev string, extra ...string) (int, string) {
	args := append(append([]string{"-p"}, extra...), dev)
	out, err := exec.Command("e2fsck", args...).CombinedOutput()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0, string(out)
	case errors.As(err, &ee):
		return ee.ExitCode(), string(out)
	}
	return 8, err.Error()
}

// discardChunk bounds one discard, so that each returns soon.
const discardChunk = 16 << 30

// discard lets go of dev's bytes from from to to: the Mac takes back what
// its sparse file held there.
func discard(dev string, from, to int64) error {
	f, err := os.OpenFile(dev, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	for off := from; off < to; off += discardChunk {
		r := [2]uint64{uint64(off), uint64(min(discardChunk, to-off))}
		if _, _, e := unix.Syscall(unix.SYS_IOCTL, f.Fd(), unix.BLKDISCARD, uintptr(unsafe.Pointer(&r[0]))); e != 0 {
			return e
		}
	}
	return nil
}

// mountTmp puts /tmp and /var/tmp on the disk mounted at dir (tmpDirs),
// emptying /tmp first when the root is new, and returns where it mounted
// them. Nothing of an agent's runs yet, so nothing it left can change
// under it.
func mountTmp(dir string, ist *initState) ([]string, error) {
	base := filepath.Join(dir, tmpBase)
	if err := ownDir(base, 0, 0o755); err != nil {
		return nil, err
	}
	_, err := os.Stat(rootBooted)
	newRoot := errors.Is(err, fs.ErrNotExist)
	var at []string
	for _, t := range tmpDirs {
		src := filepath.Join(base, t.sub)
		if err := ownDir(src, 0, 0o777|fs.ModeSticky); err != nil {
			return at, err
		}
		if ents, _ := os.ReadDir(src); newRoot && t.empty && len(ents) > 0 {
			ist.doing("emptying %s, as the VM's root is new", t.at)
			if err := emptyDir(src); err != nil {
				fmt.Fprintf(os.Stderr, "psps-shim: emptying %s: %v\n", t.at, err)
			}
		}
		if err := unix.Mount(src, t.at, "", unix.MS_BIND, ""); err != nil {
			return at, fmt.Errorf("%s on %s: %w", t.at, src, err)
		}
		at = append(at, t.at)
	}
	if newRoot {
		// Kept through a VM killed right after: else its next start would
		// empty /tmp again.
		if err := os.WriteFile(rootBooted, nil, 0o644); err == nil {
			unix.Sync()
		}
	}
	return at, nil
}

// endDisks ends what still runs and unmounts the disks, and binds (on
// them) first, so that one with no journal is left clean and the next
// start checks it only when something went wrong. The VM ends right
// after, which would end them all the same.
func endDisks(disks []vmexec.InitDisk, binds []string) {
	killOthers()
	unix.Sync()
	for i := len(binds) - 1; i >= 0; i-- {
		if err := unix.Unmount(binds[i], 0); err != nil {
			fmt.Fprintf(os.Stderr, "psps-shim: unmounting %s: %v\n", binds[i], err)
		}
	}
	for i := len(disks) - 1; i >= 0; i-- {
		if err := unix.Unmount(disks[i].Dir, 0); err != nil && !errors.Is(err, unix.EINVAL) {
			fmt.Fprintf(os.Stderr, "psps-shim: unmounting %s: %v\n", disks[i].Dir, err)
		}
	}
}

// killOthers kills every process but init and this one, and waits a moment
// for them to be gone: what an agent left running in the background holds
// its files open, and its disk with them.
func killOthers() {
	self := os.Getpid()
	ents, _ := os.ReadDir("/proc")
	var pids []int
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == 1 || pid == self {
			continue
		}
		// Kernel threads have no command line.
		if b, _ := os.ReadFile("/proc/" + e.Name() + "/cmdline"); len(b) == 0 {
			continue
		}
		if unix.Kill(pid, unix.SIGKILL) == nil {
			pids = append(pids, pid)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for _, pid := range pids {
		for time.Now().Before(deadline) && alive(pid) {
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// alive is whether pid is still a process holding anything: a zombie
// holds no files.
func alive(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	// pid (comm) S ...: the state is after the last ')'.
	if i := bytes.LastIndexByte(b, ')'); i >= 0 && i+2 < len(b) {
		return b[i+2] != 'Z'
	}
	return true
}

func gib(n int64) string {
	if n%(1<<30) == 0 {
		return strconv.FormatInt(n>>30, 10) + "G"
	}
	return strconv.FormatFloat(float64(n)/(1<<30), 'f', 1, 64) + "G"
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimSpace(s)
}
