package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestOwnDirKeepsItsOwnAndMovesAsideWhatIsNot(t *testing.T) {
	uid := os.Getuid()
	top := t.TempDir()
	victim := filepath.Join(top, "victim")
	os.Mkdir(victim, 0o755)
	os.WriteFile(filepath.Join(victim, "keep"), []byte("x"), 0o644)

	// One that is already it stays, with what it holds.
	dir := filepath.Join(top, "ok")
	os.Mkdir(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "f"), nil, 0o644)
	if err := ownDir(dir, uid, 0o777|fs.ModeSticky); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o777 || fi.Mode()&fs.ModeSticky == 0 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if _, err := os.Stat(filepath.Join(dir, "f")); err != nil {
		t.Fatalf("its file went: %v", err)
	}

	// A symlink an agent left is moved aside, never followed.
	link := filepath.Join(top, "link")
	os.Symlink(victim, link)
	if err := ownDir(link, uid, 0o755); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Lstat(link); !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
		t.Fatalf("link is %v", fi.Mode())
	}
	if fi, _ := os.Stat(victim); fi.Mode().Perm() != 0o755 {
		t.Fatalf("what the link named was changed: %v", fi.Mode())
	}
	moved, _ := filepath.Glob(link + ".moved-*")
	if len(moved) != 1 {
		t.Fatalf("moved aside: %v", moved)
	}

	// A file, and a directory of someone else's, likewise.
	file := filepath.Join(top, "file")
	os.WriteFile(file, []byte("x"), 0o644)
	if err := ownDir(file, uid, 0o755); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(top, "other")
	os.Mkdir(other, 0o755)
	os.WriteFile(filepath.Join(other, "theirs"), nil, 0o644)
	if err := ownDir(other, uid+1, 0o755); err != nil {
		t.Fatal(err)
	}
	if moved, _ := filepath.Glob(other + ".moved-*"); len(moved) != 1 {
		t.Fatalf("someone else's: moved aside %v", moved)
	} else if _, err := os.Stat(filepath.Join(moved[0], "theirs")); err != nil {
		t.Fatalf("what was theirs: %v", err)
	}
}

func TestEmptyDirRemovesWhatItHoldsAndNoMore(t *testing.T) {
	top := t.TempDir()
	outside := filepath.Join(top, "outside")
	os.Mkdir(outside, 0o755)
	os.WriteFile(filepath.Join(outside, "keep"), nil, 0o644)

	dir := filepath.Join(top, "tmp")
	os.MkdirAll(filepath.Join(dir, "a", "b"), 0o755)
	os.WriteFile(filepath.Join(dir, "a", "b", "f"), nil, 0o644)
	os.WriteFile(filepath.Join(dir, ".hidden"), nil, 0o644)
	os.Symlink(outside, filepath.Join(dir, "link"))

	if err := emptyDir(dir); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("left %v", ents)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Fatalf("followed the link: %v", err)
	}
	if err := emptyDir(dir); err != nil {
		t.Fatalf("empty again: %v", err)
	}
}
