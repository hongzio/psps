package isolation

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// PruneImages removes the krun images no isolation needs: neither the one
// this psps builds (KrunImageTag) nor one in keep, the isolations' own.
// Each is about a gigabyte, and an upgrade leaves the one it moved off.
// One being built is left, and all of them when the current one cannot be
// told. It returns the images it removed. Container's images are left to
// container.
func (c CLI) PruneImages(keep []string) ([]string, error) {
	cur, err := KrunImageTag()
	if err != nil {
		return nil, err
	}
	return c.Krun.pruneImages(append([]string{cur}, keep...))
}

// krunImageName is an image's name in images/: its tag, without "krun:".
var krunImageName = regexp.MustCompile(`^[0-9a-f]{12}$`)

// pruneImages removes the images in images/ that are not in keep, and what
// a build that ended without finishing left (NAME.build), each under the
// image's build lock: one held is a build under way, and is left.
func (k Krun) pruneImages(keep []string) ([]string, error) {
	kept := map[string]bool{}
	for _, r := range keep {
		kept[strings.TrimPrefix(r, krunImagePrefix)] = true
	}
	ents, err := os.ReadDir(filepath.Join(k.Dir, "images"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range ents {
		// NAME, NAME.lock, NAME.build
		if name, _, _ := strings.Cut(e.Name(), "."); krunImageName.MatchString(name) && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	var removed []string
	for _, name := range names {
		ref := krunImagePrefix + name
		ok, err := k.pruneImage(ref, !kept[name])
		if err != nil {
			return removed, err
		}
		if ok {
			removed = append(removed, ref)
		}
	}
	return removed, nil
}

// pruneImage removes what a build of ref left behind and, with image, ref
// itself, unless it is being built; it says whether there was an image to
// remove.
func (k Krun) pruneImage(ref string, image bool) (bool, error) {
	lockPath := k.imageDir(ref) + ".lock"
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return false, nil
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	if err := os.RemoveAll(k.buildDir(ref)); err != nil {
		return false, err
	}
	if !image {
		return false, nil
	}
	_, err = os.Lstat(k.imageDir(ref))
	had := err == nil
	if err := os.RemoveAll(k.imageDir(ref)); err != nil {
		return false, err
	}
	return had, os.Remove(lockPath)
}
