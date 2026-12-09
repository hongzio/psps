package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hongzio/psps/internal/vmexec"
	"golang.org/x/sys/unix"
)

// vmInit is a krun isolation's main process, as libkrun's init starts it:
// it mounts the isolation's disks and shared folders, serves commands on
// vsock in place of `container exec`, and runs the image's entrypoint,
// whose exit ends the VM. What it does is in the init share
// (vmexec.InitSpec).
func vmInit(args []string) error {
	spec, err := readInitSpec()
	if err != nil {
		return err
	}
	entry, dns := spec.Entrypoint, spec.DNS
	if len(entry) == 0 {
		return errors.New("vm-init: no entrypoint")
	}

	// As docker gives every container, so tools that open many files
	// (node's watchers, git) do not run out.
	lim := &unix.Rlimit{Cur: 1 << 20, Max: 1 << 20}
	unix.Setrlimit(unix.RLIMIT_NOFILE, lim)

	if len(dns) > 0 {
		var b strings.Builder
		for _, ns := range dns {
			fmt.Fprintf(&b, "nameserver %s\n", ns)
		}
		if err := writeReplacing("/etc/resolv.conf", b.String()); err != nil {
			fmt.Fprintln(os.Stderr, "psps-shim: resolv.conf:", err)
		}
	}
	if h, err := os.Hostname(); err == nil {
		hosts := "127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\n127.0.1.1\t" + h + "\n"
		writeReplacing("/etc/hosts", hosts)
	}

	for _, d := range spec.Disks {
		if err := mountDisk(d.Device, d.Dir); err != nil {
			return err
		}
	}
	for _, s := range spec.Shares {
		// nosuid: a file there shows as owned by whoever asks
		// (krun.Share.AsCaller), so a setuid one an agent made would run
		// as root once root had looked at it (measured: 40 of 1661 runs).
		var flags uintptr = unix.MS_NOSUID | unix.MS_NODEV
		if s.ReadOnly {
			flags |= unix.MS_RDONLY
		}
		if err := os.MkdirAll(s.Dir, 0o755); err != nil {
			return err
		}
		if err := unix.Mount(s.Tag, s.Dir, "virtiofs", flags, ""); err != nil {
			// A share that does not mount is not there, as with container;
			// the isolation still starts.
			fmt.Fprintf(os.Stderr, "psps-shim: share %s at %s: %v\n", s.Tag, s.Dir, err)
		}
	}

	go reclaimIdleCache()

	cmd := exec.Command(entry[0], entry[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	var once sync.Once
	stop := func(grace time.Duration) {
		once.Do(func() {
			cmd.Process.Signal(syscall.SIGTERM)
			go func() {
				time.Sleep(grace)
				cmd.Process.Kill()
			}()
		})
	}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigs
		stop(10 * time.Second)
	}()

	l, err := vmexec.Listen(vmexec.Port)
	if err != nil {
		cmd.Process.Kill()
		return err
	}
	srv := &vmexec.Server{Env: os.Environ(), Shutdown: func(grace time.Duration) {
		if grace <= 0 {
			grace = 10 * time.Second
		}
		stop(grace)
	}}
	go srv.Serve(l)

	err = cmd.Wait()
	unix.Sync()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			os.Exit(ee.ExitCode() & 0xff)
		}
		return err
	}
	return nil
}

// reclaimEvery is how often the VM lets go of the file cache it has not
// used lately; reclaimLeast the least worth asking for.
const (
	reclaimEvery = time.Minute
	reclaimLeast = 32 << 20
)

// reclaimIdleCache keeps the kernel from holding on to cache nobody reads:
// left alone it fills the VM's memory with files read once, and memory
// the kernel holds is memory the Mac cannot have. What it frees goes back
// to the Mac (free page reporting). Only the inactive list goes, what has
// not been touched lately, so what is in use stays cached.
func reclaimIdleCache() {
	for range time.Tick(reclaimEvery) {
		b, err := os.ReadFile("/sys/fs/cgroup/memory.stat")
		if err != nil {
			return
		}
		var idle uint64
		for line := range strings.SplitSeq(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "inactive_file "); ok {
				idle, _ = strconv.ParseUint(strings.TrimSpace(v), 10, 64)
			}
		}
		if idle < reclaimLeast {
			continue
		}
		// swappiness=0: cache only, never the agents' memory to swap.
		req := strconv.FormatUint(idle, 10)
		if os.WriteFile("/sys/fs/cgroup/memory.reclaim", []byte(req+" swappiness=0"), 0) != nil {
			os.WriteFile("/sys/fs/cgroup/memory.reclaim", []byte(req), 0)
		}
	}
}

// readInitSpec reads the init share, mounted for as long as that takes.
func readInitSpec() (vmexec.InitSpec, error) {
	var spec vmexec.InitSpec
	dir := "/run/" + vmexec.InitTag
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return spec, err
	}
	if err := unix.Mount(vmexec.InitTag, dir, "virtiofs", unix.MS_RDONLY, ""); err != nil {
		return spec, fmt.Errorf("vm-init: mounting its spec: %w", err)
	}
	b, err := os.ReadFile(filepath.Join(dir, vmexec.InitFile))
	unix.Unmount(dir, 0)
	os.Remove(dir)
	if err != nil {
		return spec, err
	}
	if err := json.Unmarshal(b, &spec); err != nil {
		return spec, fmt.Errorf("vm-init: %w", err)
	}
	return spec, nil
}

// writeReplacing writes a file the image may have as a symlink (resolv.conf
// often is), replacing the link rather than following it.
func writeReplacing(path, content string) error {
	os.Remove(path)
	return os.WriteFile(path, []byte(content), 0o644)
}

// mountDisk mounts dev at dir, making an ext4 filesystem on it first when
// it has never had one: its superblock is all zeroes.
func mountDisk(dev, dir string) error {
	blank, err := blankDisk(dev)
	if err != nil {
		return err
	}
	if blank {
		out, err := exec.Command("mkfs.ext4", "-q", "-F", "-E", "lazy_itable_init=1,lazy_journal_init=1,discard", dev).CombinedOutput()
		if err != nil {
			return fmt.Errorf("making a filesystem on %s: %w: %s", dev, err, bytes.TrimSpace(out))
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := unix.Mount(dev, dir, "ext4", unix.MS_RELATIME, "discard"); err != nil {
		return fmt.Errorf("mounting %s at %s: %w", dev, dir, err)
	}
	return nil
}

func blankDisk(dev string) (bool, error) {
	f, err := os.Open(dev)
	if err != nil {
		return false, err
	}
	defer f.Close()
	// The primary superblock is the 1024 bytes at 1024.
	b := make([]byte, 1024)
	if _, err := f.ReadAt(b, 1024); err != nil {
		return false, fmt.Errorf("reading %s: %w", dev, err)
	}
	for _, c := range b {
		if c != 0 {
			return false, nil
		}
	}
	return true, nil
}

// mountAll mounts what a chroot needs to run commands in.
func mountChrootFS(root string) ([]string, error) {
	var mounted []string
	for _, m := range []struct{ src, dir, fstype string }{
		{"proc", "proc", "proc"},
		{"sysfs", "sys", "sysfs"},
		{"devtmpfs", "dev", "devtmpfs"},
		{"devpts", "dev/pts", "devpts"},
		{"tmpfs", "dev/shm", "tmpfs"},
	} {
		p := filepath.Join(root, m.dir)
		os.MkdirAll(p, 0o755)
		if err := unix.Mount(m.src, p, m.fstype, 0, ""); err != nil {
			unmountAll(mounted)
			return nil, fmt.Errorf("mounting %s: %w", p, err)
		}
		mounted = append(mounted, p)
	}
	return mounted, nil
}

func unmountAll(mounted []string) {
	for i := len(mounted) - 1; i >= 0; i-- {
		if err := unix.Unmount(mounted[i], 0); err != nil {
			unix.Unmount(mounted[i], unix.MNT_DETACH)
		}
	}
}
