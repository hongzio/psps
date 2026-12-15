package krun

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
)

// virtio-net features libkrun gives a unixgram backend, as gvproxy's:
// checksums and TCP/UDP segmentation offloaded.
const (
	netFeatures   = 1<<0 | 1<<1 | 1<<7 | 1<<10 | 1<<11 | 1<<14
	netFlagDHCP   = 1 << 1
	freePageFresh = 1 // KRUN_FREE_PAGE_REPORTING_MODE_REPLACE
	// semanticsSimplified is KRUN_SEMANTICS_LINUX_SIMPLIFIED (Share.AsCaller).
	semanticsSimplified = 1
)

// Run runs the VM dir's config describes, in this process: it returns only
// if the VM did not start. Once it has, the process is the VM's, and ends
// with the VM's main process's exit code when that exits.
func Run(dir string) error {
	b, err := os.ReadFile(filepath.Join(dir, ConfigFile))
	if err != nil {
		return err
	}
	var cfg Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return fmt.Errorf("%s: %w", ConfigFile, err)
	}
	return start(cfg)
}

func start(cfg Config) error {
	runtime.LockOSThread()
	l, err := load()
	if err != nil {
		return err
	}
	// Which build runs the VM: psps's own, or Homebrew's as a fallback.
	fmt.Fprintln(os.Stderr, "libkrun:", l.path)
	cwd, _ := os.Getwd()
	os.Chdir(fwDir())
	l.setLogLevel(1)
	c := l.createCtx()
	os.Chdir(cwd)
	if c < 0 {
		return fmt.Errorf("krun_create_ctx: %d", c)
	}
	ctx := uint32(c)
	check := func(what string, r int32) error {
		if r < 0 {
			return fmt.Errorf("libkrun %s: %w", what, errno(r))
		}
		return nil
	}

	cpus, mem := cfg.CPUs, cfg.MemoryMiB
	if cpus <= 0 {
		cpus = 4
	}
	if mem <= 0 {
		mem = 1024
	}
	if err := check("vm config", l.setVMConfig(ctx, uint8(cpus), uint32(mem))); err != nil {
		return err
	}
	if cfg.Root != "" {
		if err := check("root", l.setRoot(ctx, cfg.Root)); err != nil {
			return err
		}
	}
	for i, d := range cfg.Disks {
		if err := check("disk "+d.Path, l.addDisk(ctx, fmt.Sprintf("vd%c", 'a'+i), d.Path, d.ReadOnly)); err != nil {
			return err
		}
	}
	if cfg.Root == "" {
		if len(cfg.Disks) == 0 {
			return fmt.Errorf("a VM needs a root")
		}
		if err := check("root disk", l.setRootDiskRemount(ctx, "/dev/vda", "ext4", "discard")); err != nil {
			return err
		}
	}
	for _, s := range cfg.Share {
		var r int32
		if s.AsCaller {
			r = l.addVirtiofs4(ctx, s.Tag, s.Path, 0, s.ReadOnly, semanticsSimplified)
		} else {
			r = l.addVirtiofs3(ctx, s.Tag, s.Path, 0, s.ReadOnly)
		}
		if err := check("share "+s.Path, r); err != nil {
			return err
		}
	}

	netFD, err := startNetwork(context.Background(), cfg)
	if err != nil {
		return fmt.Errorf("network: %w", err)
	}
	mac, _ := net.ParseMAC(GuestMAC)
	if err := check("network", l.addNetUnixgram(ctx, nil, int32(netFD), &mac[0], netFeatures, netFlagDHCP)); err != nil {
		return err
	}

	// A vsock device with no socket hijacking: the network is the one
	// above, not the VM's sockets made the Mac's.
	if err := check("vsock", l.disableVsock(ctx)); err != nil {
		return err
	}
	if err := check("vsock", l.addVsock(ctx, 0)); err != nil {
		return err
	}
	if cfg.ExecSocket != "" {
		os.Remove(cfg.ExecSocket)
		if err := check("exec socket", l.addVsockPort2(ctx, 1024, cfg.ExecSocket, true)); err != nil {
			return err
		}
	}
	if cfg.Console != "" {
		if err := check("console", l.setConsoleOutput(ctx, cfg.Console)); err != nil {
			return err
		}
	}
	// What the VM's kernel reports free goes back to the Mac.
	if err := check("free page reporting", l.setFreePageMode(ctx, freePageFresh)); err != nil {
		return err
	}
	env := cfg.Env
	if cfg.Hostname != "" {
		env = append(append([]string{}, env...), "HOSTNAME="+cfg.Hostname)
	}
	argv, keepA := cstrings(cfg.Args)
	envp, keepE := cstrings(env)
	r := l.setExec(ctx, cfg.Exec, argv, envp)
	runtime.KeepAlive(keepA)
	runtime.KeepAlive(keepE)
	if err := check("exec", r); err != nil {
		return err
	}
	return check("start", l.startEnter(ctx))
}

func errno(r int32) error {
	if r < 0 {
		return fmt.Errorf("%w (%d)", syscallErrno(-r), r)
	}
	return nil
}

func syscallErrno(n int32) error { return syscall.Errno(n) }
