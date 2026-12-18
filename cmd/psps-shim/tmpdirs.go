package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// A krun VM's /tmp and /var/tmp are on its home disk (vmexec.InitDisk.Tmp),
// in tmpBase at its top, so that the isolation's disk limit holds what is
// left there too. /tmp is emptied when the VM's root is new, which is
// when it was emptied while it was on the root disk: the root is copied
// from the image each time the VM is made anew (an upgrade, a resize, a
// change of shares), and only a root it has booted from has rootBooted.
// /var/tmp is never emptied.
const (
	tmpBase    = ".psps"
	rootBooted = "/etc/psps-shim.booted"
)

var tmpDirs = []struct {
	sub, at string
	empty   bool // emptied when the root is new
}{{"tmp", "/tmp", true}, {"var-tmp", "/var/tmp", false}}

// ownDir makes path a directory owned by uid with mode, keeping one that
// is already that. Anything else in its place (a symlink, a file, a
// directory of an agent's) is moved aside first, kept for whoever made it,
// so that root never follows what an agent left there.
func ownDir(path string, uid int, mode fs.FileMode) error {
	fi, err := os.Lstat(path)
	switch {
	case err == nil && fi.IsDir() && ownerOf(fi) == uid:
	case err == nil:
		if err := os.Rename(path, path+".moved-"+strconv.FormatInt(time.Now().Unix(), 10)); err != nil {
			return err
		}
		fallthrough
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Mkdir(path, 0o700); err != nil {
			return err
		}
	default:
		return err
	}
	return os.Chmod(path, mode)
}

func ownerOf(fi fs.FileInfo) int {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid)
	}
	return -1
}

// emptyDir removes what dir holds. A symlink in it is removed, never
// followed.
func emptyDir(dir string) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if rerr := os.RemoveAll(filepath.Join(dir, e.Name())); rerr != nil && err == nil {
			err = rerr
		}
	}
	return err
}
