package krun

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/ebitengine/purego"
)

// libDirs are where Homebrew puts libkrun; PSPS_LIBKRUN_DIR comes first.
func libDirs() []string {
	var dirs []string
	if d := os.Getenv("PSPS_LIBKRUN_DIR"); d != "" {
		dirs = append(dirs, d)
	}
	return append(dirs, "/opt/homebrew/lib", "/usr/local/lib")
}

// LibDir is the directory libkrun and libkrunfw are in, or an error that
// says how to install them.
func LibDir() (string, error) {
	for _, d := range libDirs() {
		if _, err := os.Stat(filepath.Join(d, "libkrun.dylib")); err == nil {
			return d, nil
		}
	}
	return "", errors.New("libkrun is not installed; install it with `brew install libkrun`")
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
}

var (
	loadOnce sync.Once
	loaded   *lib
	loadErr  error
)

// load opens libkrun. libkrun opens libkrunfw, the guest's kernel, by its
// bare name, which dyld looks for in the working directory among others:
// the process is in libkrun's directory while it does.
func load() (*lib, error) {
	loadOnce.Do(func() {
		dir, err := LibDir()
		if err != nil {
			loadErr = err
			return
		}
		h, err := purego.Dlopen(filepath.Join(dir, "libkrun.dylib"), purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			loadErr = fmt.Errorf("loading libkrun: %w", err)
			return
		}
		l := &lib{}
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
