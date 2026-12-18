package customproxy

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/proxy/skillproxy"
)

// File is one of a service's files, by its path inside the service's
// folder.
type File = skillproxy.File

// Limits keep a service something that is copied whole.
const (
	maxFiles     = 2000
	maxFileBytes = 32 << 20
	maxBytes     = 64 << 20
	maxDepth     = 12
)

// Package is a service's folder, checked: its manifest, its usage (the
// skill the isolation gets) and every file, script included.
type Package struct {
	Manifest Manifest
	Usage    skillproxy.Skill
	Files    []File
	Digest   string
	Warnings []string
}

// builtin names services psps has itself, which an installed one cannot
// take, nor the credentials file's other sections.
var builtin = map[string]bool{"account": true, "runs": true}

// Reserve says which names are psps's own services'.
func Reserve(names ...string) {
	for _, n := range names {
		builtin[n] = true
	}
}

// CheckName is a service's name: a skill's rule, since its usage is a
// skill of the same name, and not one of psps's own services.
func CheckName(name string) error {
	if err := skillproxy.CheckName(name); err != nil {
		return proxy.Deny("%q is not a service name: lowercase letters, digits and single hyphens, up to 64, not starting with psps", name)
	}
	if builtin[name] {
		return proxy.Deny("%q is the name of one of psps's own services", name)
	}
	return nil
}

// LoadDir reads and checks the service in dir.
func LoadDir(dir string) (Package, error) {
	st, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Package{}, proxy.Deny("%s does not exist", dir)
	case err != nil:
		return Package{}, err
	case !st.IsDir():
		return Package{}, proxy.Deny("%s is not a folder: a service is a folder with %s in it", dir, ManifestFile)
	}
	var files []File
	total := 0
	if err := readTree(dir, "", 0, &files, &total); err != nil {
		return Package{}, err
	}
	return FromFiles(dir, files)
}

// readTree takes in every file under dir/rel. Links are refused rather
// than followed, as a skill's are: one could point at anything of the
// Mac's.
func readTree(dir, rel string, depth int, out *[]File, total *int) error {
	if depth > maxDepth {
		return proxy.Deny("%s nests deeper than %d folders", path.Join(dir, rel), maxDepth)
	}
	entries, err := os.ReadDir(filepath.Join(dir, rel))
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		p := path.Join(rel, name)
		if skipped(name, e.IsDir()) {
			continue
		}
		switch t := e.Type(); {
		case t&fs.ModeSymlink != 0:
			return proxy.Deny("%s is a link: a service is copied as it is, so put the file itself there", filepath.Join(dir, p))
		case t.IsDir():
			if err := readTree(dir, p, depth+1, out, total); err != nil {
				return err
			}
			continue
		case !t.IsRegular():
			return proxy.Deny("%s is not a file or a folder", filepath.Join(dir, p))
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		if info.Size() > maxFileBytes {
			return proxy.Deny("%s is %d MiB; a service's file may be up to %d MiB", filepath.Join(dir, p), info.Size()>>20, maxFileBytes>>20)
		}
		b, err := os.ReadFile(filepath.Join(dir, p))
		if err != nil {
			return err
		}
		*total += len(b)
		if len(*out) >= maxFiles || *total > maxBytes {
			return proxy.Deny("%s holds more than %d files or %d MiB", dir, maxFiles, maxBytes>>20)
		}
		*out = append(*out, File{Path: p, Exec: info.Mode()&0o111 != 0, Content: b})
	}
	return nil
}

func skipped(name string, dir bool) bool {
	return name == ".DS_Store" || (dir && name == ".git")
}

// FromFiles checks a service that is not on disk (one fetched from
// GitHub) as LoadDir checks a folder: where names it in what is said.
func FromFiles(where string, files []File) (Package, error) {
	var pk Package
	total := 0
	for _, f := range files {
		p := path.Clean(f.Path)
		if p != f.Path || p == "." || p == ".." || strings.HasPrefix(p, "../") || path.IsAbs(p) {
			return pk, proxy.Deny("%q in %s is not a path inside the service", f.Path, where)
		}
		segs := strings.Split(p, "/")
		if len(segs)-1 > maxDepth {
			return pk, proxy.Deny("%s nests deeper than %d folders", path.Join(where, path.Dir(p)), maxDepth)
		}
		skip := false
		for i, seg := range segs {
			if skipped(seg, i < len(segs)-1) {
				skip = true
			}
		}
		if skip {
			continue
		}
		if len(f.Content) > maxFileBytes {
			return pk, proxy.Deny("%s is %d MiB; a service's file may be up to %d MiB", path.Join(where, p), len(f.Content)>>20, maxFileBytes>>20)
		}
		total += len(f.Content)
		pk.Files = append(pk.Files, f)
		if len(pk.Files) > maxFiles || total > maxBytes {
			return pk, proxy.Deny("%s holds more than %d files or %d MiB", where, maxFiles, maxBytes>>20)
		}
	}
	slices.SortFunc(pk.Files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	i := slices.IndexFunc(pk.Files, func(f File) bool { return f.Path == ManifestFile })
	if i < 0 {
		return pk, proxy.Deny("%s has no %s at its top: a service is a folder with %s, %s/SKILL.md and its script", where, ManifestFile, ManifestFile, UsageDir)
	}
	m, err := ParseManifest(path.Join(where, ManifestFile), pk.Files[i].Content)
	if err != nil {
		return pk, err
	}
	pk.Manifest = m
	if c := m.Run.Command[0]; strings.Contains(c, "/") && !path.IsAbs(c) {
		rel, _ := relPath(c)
		j := slices.IndexFunc(pk.Files, func(f File) bool { return f.Path == rel })
		switch {
		case j < 0:
			return pk, proxy.Deny("%s: [run] command is %s, and there is no such file in the service", path.Join(where, ManifestFile), c)
		case !pk.Files[j].Exec:
			return pk, proxy.Deny("%s is not executable: chmod +x it (or put an interpreter first in [run] command, as [\"/bin/sh\", %q])", path.Join(where, rel), c)
		}
	}
	var usage []File
	for _, f := range pk.Files {
		if rel, ok := strings.CutPrefix(f.Path, UsageDir+"/"); ok {
			usage = append(usage, File{Path: rel, Exec: f.Exec, Content: f.Content})
		}
	}
	if len(usage) == 0 {
		return pk, proxy.Deny("%s has no %s/SKILL.md: it is how the isolation's agents learn to use the service, and the only part of it they are given", where, UsageDir)
	}
	sk, err := skillproxy.FromFiles(path.Join(where, UsageDir), m.Name, usage)
	if err != nil {
		return pk, err
	}
	pk.Usage = sk
	for _, w := range sk.Warnings {
		pk.Warnings = append(pk.Warnings, UsageDir+"/"+w)
	}
	pk.Digest = Digest(pk.Files)
	return pk, nil
}

// Digest is a service's files, path, mode and content, as one hash.
func Digest(files []File) string {
	fs := slices.Clone(files)
	slices.SortFunc(fs, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	h := sha256.New()
	for _, f := range fs {
		fmt.Fprintf(h, "%s\x00%t\x00%d\x00", f.Path, f.Exec, len(f.Content))
		h.Write(f.Content)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// Install makes pk, already checked, the one kept in dir/NAME, all at
// once: one that fails leaves the kept one as it was.
func Install(dir string, pk Package) error {
	name := pk.Manifest.Name
	dest := filepath.Join(dir, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(dir, ".add-"+name+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	os.Chmod(tmp, 0o700)
	for _, f := range pk.Files {
		p := filepath.Join(tmp, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		mode := fs.FileMode(0o600)
		if f.Exec {
			mode = 0o700
		}
		if err := os.WriteFile(p, f.Content, mode); err != nil {
			return err
		}
	}
	old := ""
	if _, err := os.Lstat(dest); err == nil {
		old = tmp + ".old"
		if err := os.Rename(dest, old); err != nil {
			return err
		}
		defer os.RemoveAll(old)
	}
	if err := os.Rename(tmp, dest); err != nil {
		if old != "" {
			os.Rename(old, dest)
		}
		return err
	}
	return nil
}
