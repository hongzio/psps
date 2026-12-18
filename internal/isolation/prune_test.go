package isolation

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPruneImagesKeepsWhatIsNeeded(t *testing.T) {
	k := Krun{Dir: t.TempDir()}
	images := filepath.Join(k.Dir, "images")
	image := func(name string) {
		os.MkdirAll(filepath.Join(images, name), 0o700)
		os.WriteFile(filepath.Join(images, name, "rootfs.img"), []byte("root"), 0o600)
		os.WriteFile(filepath.Join(images, name+".lock"), nil, 0o600)
	}
	exists := func(name string) bool {
		_, err := os.Lstat(filepath.Join(images, name))
		return err == nil
	}
	image("aaaaaaaaaaaa") // current
	image("bbbbbbbbbbbb") // an isolation's
	image("cccccccccccc") // no one's
	image("dddddddddddd") // no one's, being built again
	// A build that ended without finishing, of an image there is no more.
	os.MkdirAll(filepath.Join(images, "eeeeeeeeeeee.build", "layers"), 0o700)
	os.WriteFile(filepath.Join(images, "eeeeeeeeeeee.lock"), nil, 0o600)
	// Not an image.
	os.MkdirAll(filepath.Join(images, "notes"), 0o700)

	held, err := os.OpenFile(filepath.Join(images, "dddddddddddd.lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := unix.Flock(int(held.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	removed, err := k.pruneImages([]string{"krun:aaaaaaaaaaaa", "krun:bbbbbbbbbbbb", ""})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(removed, []string{"krun:cccccccccccc"}) {
		t.Fatalf("removed %v", removed)
	}
	for name, want := range map[string]bool{
		"aaaaaaaaaaaa": true, "aaaaaaaaaaaa.lock": true,
		"bbbbbbbbbbbb": true,
		"cccccccccccc": false, "cccccccccccc.lock": false,
		"dddddddddddd": true, "dddddddddddd.lock": true,
		"eeeeeeeeeeee.build": false, "eeeeeeeeeeee.lock": false,
		"notes": true,
	} {
		if exists(name) != want {
			t.Errorf("%s: there %v, want %v", name, exists(name), want)
		}
	}

	// Once its build is done, the one no one is on goes too.
	unix.Flock(int(held.Fd()), unix.LOCK_UN)
	if removed, err := k.pruneImages([]string{"krun:aaaaaaaaaaaa", "krun:bbbbbbbbbbbb"}); err != nil || !slices.Equal(removed, []string{"krun:dddddddddddd"}) {
		t.Fatalf("after its build: %v, %v", removed, err)
	}

	// No images directory yet: nothing to do.
	if removed, err := (Krun{Dir: t.TempDir()}).pruneImages(nil); err != nil || len(removed) != 0 {
		t.Fatalf("no images: %v, %v", removed, err)
	}
}
