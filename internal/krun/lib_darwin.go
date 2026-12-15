package krun

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/ebitengine/purego"
)

// libkrun, and libkrunfw, the VMs' kernel, which libkrun opens by this bare
// name.
const (
	libkrunFile   = "libkrun.dylib"
	libkrunfwFile = "libkrunfw.5.dylib"
)

// brewDirs are where Homebrew links libraries; a variable, for tests.
var brewDirs = []string{"/opt/homebrew/lib", "/usr/local/lib"}

// libDirs are where to look for both, in order: PSPS_LIBKRUN_DIR; the
// libexec beside the bin psps runs from, where a release and the repo's
// `mise run libkrun` put psps's own build of libkrun, with the fixes in
// third_party/libkrun; Homebrew's.
func libDirs() []string {
	var dirs []string
	if d := os.Getenv("PSPS_LIBKRUN_DIR"); d != "" {
		dirs = append(dirs, d)
	}
	if exe, err := os.Executable(); err == nil {
		if d := libexecOf(exe); d != "" {
			dirs = append(dirs, d)
		}
	}
	return append(dirs, brewDirs...)
}

// libexecOf is the libexec beside the bin exe is in, through the links
// Homebrew makes to it: its keg's.
func libexecOf(exe string) string {
	exe, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(filepath.Dir(exe)), "libexec")
}

func findLib(file string) (string, bool) {
	for _, d := range libDirs() {
		if _, err := os.Stat(filepath.Join(d, file)); err == nil {
			return d, true
		}
	}
	return "", false
}

// LibDir is the directory libkrun is in, or an error that says how to get
// it or libkrunfw.
func LibDir() (string, error) {
	d, ok := findLib(libkrunFile)
	if !ok {
		return "", errors.New("libkrun is not installed: reinstall psps (`brew reinstall psps`), or in the repo `mise run libkrun`")
	}
	if _, ok := findLib(libkrunfwFile); !ok {
		return "", errors.New("libkrunfw, the VMs' kernel, is not installed: `brew install libkrunfw`")
	}
	return d, nil
}

// fwDir is the directory libkrunfw is in.
func fwDir() string {
	d, _ := findLib(libkrunfwFile)
	return d
}

// lib is libkrun's functions psps calls.
type lib struct {
	setLogLevel        func(uint32) int32
	createCtx          func() int32
	setVMConfig        func(uint32, uint8, uint32) int32
	setRoot            func(uint32, string) int32
	addDisk            func(uint32, string, string, bool) int32
	setRootDiskRemount func(uint32, string, string, string) int32
	addVirtiofs3       func(uint32, string, string, uint64, bool) int32
	addVirtiofs4       func(uint32, string, string, uint64, bool, uint32) int32
	addNetUnixgram     func(uint32, *byte, int32, *byte, uint32, uint32) int32
	setExec            func(uint32, string, **byte, **byte) int32
	setWorkdir         func(uint32, string) int32
	disableVsock       func(uint32) int32
	addVsock           func(uint32, uint32) int32
	addVsockPort2      func(uint32, uint32, string, bool) int32
	setConsoleOutput   func(uint32, string) int32
	setFreePageMode    func(uint32, uint32) int32
	startEnter         func(uint32) int32

	path string // the libkrun.dylib opened
}

var (
	loadOnce sync.Once
	loaded   *lib
	loadErr  error
)

// load opens libkrun. libkrun opens libkrunfw, the guest's kernel, by its
// bare name, which dyld looks for in the working directory among others:
// the process is in libkrunfw's directory (fwDir) while it does.
func load() (*lib, error) {
	loadOnce.Do(func() {
		dir, err := LibDir()
		if err != nil {
			loadErr = err
			return
		}
		path := filepath.Join(dir, libkrunFile)
		h, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			loadErr = fmt.Errorf("loading libkrun: %w", err)
			return
		}
		l := &lib{path: path}
		for name, fn := range map[string]any{
			"krun_set_log_level":                        &l.setLogLevel,
			"krun_create_ctx":                           &l.createCtx,
			"krun_set_vm_config":                        &l.setVMConfig,
			"krun_set_root":                             &l.setRoot,
			"krun_add_disk":                             &l.addDisk,
			"krun_set_root_disk_remount":                &l.setRootDiskRemount,
			"krun_add_virtiofs3":                        &l.addVirtiofs3,
			"krun_add_virtiofs4":                        &l.addVirtiofs4,
			"krun_add_net_unixgram":                     &l.addNetUnixgram,
			"krun_set_exec":                             &l.setExec,
			"krun_set_workdir":                          &l.setWorkdir,
			"krun_disable_implicit_vsock":               &l.disableVsock,
			"krun_add_vsock":                            &l.addVsock,
			"krun_add_vsock_port2":                      &l.addVsockPort2,
			"krun_set_console_output":                   &l.setConsoleOutput,
			"krun_set_balloon_free_page_reporting_mode": &l.setFreePageMode,
			"krun_start_enter":                          &l.startEnter,
		} {
			if _, err := purego.Dlsym(h, name); err != nil {
				loadErr = fmt.Errorf("libkrun has no %s; psps needs libkrun 1.19.8 or later (`brew upgrade libkrun`)", name)
				return
			}
			purego.RegisterLibFunc(fn, h, name)
		}
		loaded = l
	})
	return loaded, loadErr
}

// cstrings is a NULL-terminated array of C strings, for libkrun's argv
// and envp; keep holds the bytes until the call is made.
func cstrings(ss []string) (**byte, [][]byte) {
	keep := make([][]byte, len(ss))
	ptrs := make([]*byte, len(ss)+1)
	for i, s := range ss {
		keep[i] = append([]byte(s), 0)
		ptrs[i] = &keep[i][0]
	}
	return &ptrs[0], keep
}
