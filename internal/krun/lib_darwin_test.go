package krun

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// psps's own libkrun comes before Homebrew's, which is still there for
// libkrunfw: the two may be in different directories.
func TestLibDirTakesPspsOwnLibkrunAndHomebrewsLibkrunfw(t *testing.T) {
	own, brew := t.TempDir(), t.TempDir()
	touch(t, filepath.Join(own, libkrunFile))
	touch(t, filepath.Join(brew, libkrunFile))
	touch(t, filepath.Join(brew, libkrunfwFile))
	t.Setenv("PSPS_LIBKRUN_DIR", own)
	defer func(d []string) { brewDirs = d }(brewDirs)
	brewDirs = []string{brew}

	if d, err := LibDir(); err != nil || d != own {
		t.Fatalf("LibDir %q %v, want %q", d, err, own)
	}
	if d := fwDir(); d != brew {
		t.Fatalf("fwDir %q, want %q", d, brew)
	}

	os.Remove(filepath.Join(brew, libkrunfwFile))
	if _, err := LibDir(); err == nil || !strings.Contains(err.Error(), "libkrunfw") {
		t.Fatalf("no libkrunfw: %v", err)
	}
}

// Homebrew runs psps through a link in its bin; the libexec is the keg's.
func TestLibexecOfFollowsHomebrewsLink(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "Cellar", "psps", "1.0.0", "bin", "psps")
	touch(t, exe)
	link := filepath.Join(root, "bin", "psps")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(filepath.Join(root, "Cellar", "psps", "1.0.0"))
	if d := libexecOf(link); d != filepath.Join(want, "libexec") {
		t.Fatalf("libexecOf %q, want %q", d, filepath.Join(want, "libexec"))
	}
	if d := libexecOf(filepath.Join(root, "missing")); d != "" {
		t.Fatalf("libexecOf a missing exe: %q", d)
	}
}
