package isolation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hongzio/psps/internal/krun"
	"github.com/hongzio/psps/internal/shimproto"
	"github.com/hongzio/psps/internal/vmexec"
	"golang.org/x/sys/unix"
)

// An isolation is run by one of two runtimes: Apple's container, a VM per
// container that container manages, or krun, a VM per isolation psps runs
// itself on libkrun (internal/krun). Which one an isolation has is in its
// container's name, so everything that names one finds its runtime.
const (
	RuntimeContainer = "container"
	RuntimeKrun      = "krun"
)

const krunPrefix = "krun-"

// KrunName is a new krun isolation's container; its volumes are named
// after it as a container's are.
func KrunName(id string) string { return krunPrefix + id }

// IsKrun is whether a container, or a volume named after one, is krun's.
func IsKrun(name string) bool { return strings.HasPrefix(name, krunPrefix) }

// RuntimeOf is the runtime of the isolation whose container this is.
func RuntimeOf(container string) string {
	if IsKrun(container) {
		return RuntimeKrun
	}
	return RuntimeContainer
}

// krunImagePrefix marks a krun image's ref, as container's are psps-base:.
const krunImagePrefix = "krun:"

// Krun is where krun's isolations live on the Mac, and the psps that runs
// their VMs.
type Krun struct {
	// Dir holds images/, volumes/ and vms/, one directory per VM: its
	// config, root disk, exec socket, lock and logs.
	Dir string
	// Self is the psps executable: `psps krun run` is a VM, `psps krun
	// exec` a command in one.
	Self string
}

// Krun's sizes. Disks are sparse: the Mac holds what is written to them,
// and with discard gets back what is let go.
const (
	krunRootSize   = 64 << 30
	krunVolumeSize = 256 << 30
	// krunDefaultMemory is a VM's when none is asked for, as container's.
	krunDefaultMemory = 1 << 30
	krunDefaultCPUs   = 4
)

func (k Krun) vmDir(name string) string  { return filepath.Join(k.Dir, "vms", name) }
func (k Krun) volume(name string) string { return filepath.Join(k.Dir, "volumes", name+".img") }
func (k Krun) imageDir(ref string) string {
	return filepath.Join(k.Dir, "images", strings.TrimPrefix(ref, krunImagePrefix))
}
func (k Krun) execSocket(name string) string { return filepath.Join(k.vmDir(name), "exec.sock") }
func (k Krun) specFile(name string) string   { return filepath.Join(k.vmDir(name), "spec.json") }
func (k Krun) lockFile(name string) string   { return filepath.Join(k.vmDir(name), "vm.lock") }
func (k Krun) pidFile(name string) string    { return filepath.Join(k.vmDir(name), "vm.pid") }
func (k Krun) vmmLog(name string) string     { return filepath.Join(k.vmDir(name), "vmm.log") }
func (k Krun) consoleLog(name string) string { return filepath.Join(k.vmDir(name), "console.log") }
func (k Krun) available() error              { _, err := krunLibDir(); return err }
func (k Krun) rootDisk(name string) string   { return filepath.Join(k.vmDir(name), "root.img") }
func (k Krun) configFile(name string) string { return filepath.Join(k.vmDir(name), krun.ConfigFile) }
func (k Krun) imageRootfs(ref string) string { return filepath.Join(k.imageDir(ref), "rootfs.img") }
func (k Krun) imageConfig(ref string) string { return filepath.Join(k.imageDir(ref), "image.json") }
func (k Krun) buildDir(ref string) string    { return k.imageDir(ref) + ".build" }
func (k Krun) layerCache(digest string) string {
	return filepath.Join(k.Dir, "layers", strings.ReplaceAll(digest, ":", "-")+".tar.gz")
}

// krunImage is what a built image says about running it.
type krunImage struct {
	Env        []string `json:"env"`
	Entrypoint []string `json:"entrypoint"`
	// Shim is the shimproto.Version of the psps-shim in it; "" for an
	// image built before images said.
	Shim string `json:"shim,omitempty"`
}

// Running is whether the VM's process is up: it holds its lock while it
// lives.
func (k Krun) running(name string) bool {
	f, err := os.OpenFile(k.lockFile(name), os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return true
	}
	unix.Flock(int(f.Fd()), unix.LOCK_UN)
	return false
}

func (k Krun) state(name string) string {
	if _, err := os.Stat(k.configFile(name)); err != nil {
		return "missing"
	}
	if k.running(name) {
		return "running"
	}
	return "stopped"
}

func (k Krun) pid(name string) int {
	b, _ := os.ReadFile(k.pidFile(name))
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

// start starts name's VM, unless it runs, and waits for its process to
// take the VM's lock: a VM that could not start says why.
func (k Krun) start(ctx context.Context, name string) error {
	if k.running(name) {
		return nil
	}
	if err := k.available(); err != nil {
		return err
	}
	dir := k.vmDir(name)
	logf, err := os.OpenFile(k.vmmLog(name), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	os.Remove(k.consoleLog(name))
	cmd := exec.Command(k.Self, "krun", "run", dir)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = logf, logf
	// Its own session: the VM outlives the daemon, as container's do.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting the VM: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case err := <-exited:
			return fmt.Errorf("the VM did not start (%v): %s", err, tail(k.vmmLog(name), 1500))
		case <-deadline:
			return fmt.Errorf("the VM did not start in 15s: %s", tail(k.vmmLog(name), 1500))
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
			if _, err := os.Stat(k.execSocket(name)); err == nil && k.running(name) {
				return nil
			}
		}
	}
}

func tail(path string, n int) string {
	b, _ := os.ReadFile(path)
	b = bytes.TrimSpace(b)
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return string(b)
}

// stop asks the VM's main process to end, waits for it up to grace, and
// then ends the VM itself.
//
// A VM still readying its disks is not ended until it has: it ends by
// itself then, and a resize cut short leaves a filesystem nobody can mount.
func (k Krun) stop(name string, grace time.Duration) {
	if !k.running(name) {
		return
	}
	if vmexec.Shutdown(k.execSocket(name), grace, 5*time.Second) == nil {
		end := time.Now().Add(grace + 5*time.Second)
		for patience := time.Now().Add(krunPrepareMax); time.Now().Before(patience); time.Sleep(100 * time.Millisecond) {
			if !k.running(name) {
				return
			}
			if time.Now().After(end) {
				if _, busy := k.preparing(name); !busy {
					break
				}
				end = time.Now().Add(5 * time.Second)
			}
		}
	}
	k.kill(name)
}

// kill ends the VM's process at once, as pulling its plug would.
func (k Krun) kill(name string) []int {
	if !k.running(name) {
		return nil
	}
	pid := k.pid(name)
	if pid <= 0 {
		return nil
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		return nil
	}
	for i := 0; i < 50 && k.running(name); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	return []int{pid}
}

func (k Krun) remove(name string) error {
	k.stop(name, 10*time.Second)
	return os.RemoveAll(k.vmDir(name))
}

func (k Krun) volumeEnsure(name string) error { return k.volumeSized(name, 0) }

// volumeSized makes a volume of size bytes (0: krunVolumeSize) unless it
// is there, and makes one there bigger when it is smaller than that: the
// file is sparse, so its size sets nothing aside, and its filesystem is
// grown to it in the VM (vmexec.PlanDisk). A volume is never cut shorter:
// its filesystem is made smaller inside it instead.
func (k Krun) volumeSized(name string, size int64) error {
	if size <= 0 {
		size = krunVolumeSize
	}
	p := k.volume(name)
	if fi, err := os.Stat(p); err == nil {
		if fi.Size() >= size {
			return nil
		}
		return os.Truncate(p, size)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return sparse(p, size)
}

func sparse(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	return f.Close()
}

// create makes name's VM afresh, on a copy of the image's root (an APFS
// clone, which costs nothing until written), with its volumes, and starts
// it.
func (k Krun) create(ctx context.Context, s Spec, dns []string) error {
	if err := k.available(); err != nil {
		return err
	}
	var img krunImage
	b, err := os.ReadFile(k.imageConfig(s.Image))
	if err != nil {
		return fmt.Errorf("image %s: %w", s.Image, err)
	}
	if err := json.Unmarshal(b, &img); err != nil {
		return fmt.Errorf("image %s: %w", s.Image, err)
	}
	if len(img.Entrypoint) == 0 {
		return fmt.Errorf("image %s has no entrypoint", s.Image)
	}
	dir := k.vmDir(s.Container)
	if k.running(s.Container) {
		return fmt.Errorf("%s exists", s.Container)
	}
	os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := unix.Clonefile(k.imageRootfs(s.Image), k.rootDisk(s.Container), 0); err != nil {
		return fmt.Errorf("copying the image's root: %w", err)
	}
	home, state := HomeVolume(s.Container), StateVolume(s.Container)
	if err := k.volumeSized(home, s.Disk); err != nil {
		return err
	}
	if err := k.volumeEnsure(state); err != nil {
		return err
	}
	// A home whose filesystem is to change size waits for the VM to have
	// changed it, so what asked for it hears how that went; only a shim
	// that knows how is asked.
	plan, err := k.homePlan(s.Container, s.Disk)
	if err != nil {
		return err
	}
	if plan.Resize && !shimproto.AtLeast(img.Shim, shimproto.DiskVersion) {
		if s.Disk != 0 {
			return fmt.Errorf("image %s cannot resize a disk: psps iso upgrade first, which moves the isolation onto one that can", s.Image)
		}
		// No limit asked: its shim mounts the home as it is, as before.
		plan.Resize = false
	}
	mem := uint64(krunDefaultMemory)
	if s.Memory != "" {
		if mem, err = MemoryBytes(s.Memory); err != nil {
			return err
		}
	}
	cpus := s.CPUs
	if cpus <= 0 {
		cpus = krunDefaultCPUs
	}
	init := vmexec.InitSpec{
		DNS:        []string{krun.GatewayIP},
		Disks:      []vmexec.InitDisk{{Device: "/dev/vdb", Dir: AgentHome, Size: s.Disk, Tmp: true}, {Device: "/dev/vdc", Dir: StateRoot(s.Container)}},
		Entrypoint: img.Entrypoint,
	}
	initDir := filepath.Join(dir, "init")
	cfg := krun.Config{
		CPUs: cpus, MemoryMiB: int(mem >> 20),
		Disks: []krun.Disk{{Path: k.rootDisk(s.Container)}, {Path: k.volume(home)}, {Path: k.volume(state)}},
		Exec:  img.Entrypoint[0], Env: img.Env,
		ExecSocket: k.execSocket(s.Container), Console: k.consoleLog(s.Container),
		Hostname: s.Container, Fence: s.Fence, DNS: dns,
	}
	cfg.Share, init.Shares = krunShares(initDir, s.Mounts, shimproto.AtLeast(img.Shim, shimproto.SharesVersion))
	cfg.Args = []string{"vm-init"}
	if err := os.Mkdir(initDir, 0o700); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(initDir, vmexec.InitFile), init); err != nil {
		return err
	}
	if err := writeJSON(k.configFile(s.Container), cfg); err != nil {
		return err
	}
	if err := writeJSON(k.specFile(s.Container), s); err != nil {
		return err
	}
	if err := k.start(ctx, s.Container); err != nil {
		return err
	}
	if plan.Resize {
		return k.awaitResize(ctx, s.Container, plan.Size)
	}
	return nil
}

// krunShares are a VM's shared directories: psps's own init directory, as
// libkrun keeps any, and the Mac's folders of mounts; and where vm-init
// mounts each of the latter. asCaller, for an image whose shim mounts them
// nosuid, shows each file there as the agent's own (krun.Share.AsCaller),
// so that a writable one is writable by it; an older image's VM keeps the
// Mac's owner, whom only root in the VM can write as.
func krunShares(initDir string, mounts []Mount, asCaller bool) ([]krun.Share, []vmexec.InitShare) {
	shares := []krun.Share{{Tag: vmexec.InitTag, Path: initDir, ReadOnly: true}}
	var in []vmexec.InitShare
	for i, m := range mounts {
		tag := "share" + strconv.Itoa(i)
		shares = append(shares, krun.Share{Tag: tag, Path: m.Source, ReadOnly: m.ReadOnly, AsCaller: asCaller})
		in = append(in, vmexec.InitShare{Tag: tag, Dir: m.Target, ReadOnly: m.ReadOnly})
	}
	return shares, in
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

func (k Krun) mounts(name string) ([]Mount, error) {
	b, err := os.ReadFile(k.specFile(name))
	if err != nil {
		return nil, err
	}
	var s Spec
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	return s.Mounts, nil
}

// execArgs is `psps krun exec` for argv in name, as `container exec`.
func (k Krun) execArgs(name string, o ExecOpts, argv []string) []string {
	args := []string{"krun", "exec"}
	if o.Interactive {
		args = append(args, "-i")
	}
	if o.TTY {
		args = append(args, "-t")
	}
	if o.User != "" {
		args = append(args, "-u", o.User)
	}
	if o.Workdir != "" {
		args = append(args, "-w", o.Workdir)
	}
	for _, e := range o.Env {
		args = append(args, "-e", e)
	}
	return append(append(args, k.vmDir(name), "--"), argv...)
}

func (k Krun) answers(ctx context.Context, name string) error {
	if !k.running(name) {
		return fmt.Errorf("%s is not running", name)
	}
	timeout := 5 * time.Second
	if d, ok := ctx.Deadline(); ok {
		timeout = time.Until(d)
	}
	done := make(chan error, 1)
	go func() { done <- vmexec.Ping(k.execSocket(name), timeout) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// KrunExecSocket is the exec socket of the VM whose directory `psps krun
// exec` is given.
func KrunExecSocket(dir string) string { return filepath.Join(dir, "exec.sock") }

var errNoContainer = errors.New("Apple's container is not installed: `brew install container`, then `container system start`; or make krun isolations, which need only libkrun")

// krunLibDir is where libkrun is; a variable, so tests can do without.
var krunLibDir = krun.LibDir

// MigratedName is the krun container of isolation id, whose container
// runtime's container this is, once moved to krun (psps iso migrate): an
// isolation's krun name, or for one from gero's time krun-gero-ID, which
// keeps gero's paths (Gero).
func MigratedName(id, container string) string {
	if Gero(container) {
		return krunPrefix + container
	}
	return KrunName(id)
}

// CopyVolume makes krun volume to a copy of container's volume from: both
// are ext4 disk images, so the copy is the file, an APFS clone that takes
// no time and no space until either is written. from must not be in use.
func (c CLI) CopyVolume(ctx context.Context, from, to string) error {
	if IsKrun(from) || !IsKrun(to) {
		return fmt.Errorf("copying volume %s to %s: from container to krun only", from, to)
	}
	if c.Bin == "" {
		return errNoContainer
	}
	out, err := c.run(ctx, "volume", "inspect", from)
	if err != nil {
		return err
	}
	var info []struct {
		Configuration struct {
			Format string `json:"format"`
			Source string `json:"source"`
		} `json:"configuration"`
	}
	if err := json.Unmarshal([]byte(out), &info); err != nil || len(info) == 0 || info[0].Configuration.Source == "" {
		return fmt.Errorf("container volume inspect %s: unexpected output", from)
	}
	vc := info[0].Configuration
	if vc.Format != "" && vc.Format != "ext4" {
		return fmt.Errorf("volume %s is %s, not ext4", from, vc.Format)
	}
	dst := c.Krun.volume(to)
	if _, err := os.Stat(dst); err == nil {
		return fmt.Errorf("krun volume %s exists", to)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	if err := unix.Clonefile(vc.Source, dst, 0); err != nil {
		return fmt.Errorf("cloning volume %s (%s): %w; both must be on one APFS volume", from, vc.Source, err)
	}
	return os.Chmod(dst, 0o600)
}
