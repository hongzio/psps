package skillproxy

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hongzio/psps/internal/proxy"
)

func TestASourceIsReadAsGitHubSpellsIt(t *testing.T) {
	for in, want := range map[string]Spec{
		"acme/skills":                                                  {Repo: "acme/skills"},
		"acme/skills.git":                                              {Repo: "acme/skills"},
		"acme/skills@v1.2.0":                                           {Repo: "acme/skills", Ref: "v1.2.0"},
		"acme/skills/skills/pdf":                                       {Repo: "acme/skills", Path: "skills/pdf", Exact: true},
		"acme/skills/skills/pdf/SKILL.md":                              {Repo: "acme/skills", Path: "skills/pdf", Exact: true},
		"acme/skills/skills/pdf@main":                                  {Repo: "acme/skills", Ref: "main", Path: "skills/pdf", Exact: true},
		"https://github.com/acme/skills":                               {Repo: "acme/skills"},
		"github.com/acme/skills/":                                      {Repo: "acme/skills"},
		"https://github.com/acme/skills#readme":                        {Repo: "acme/skills"},
		"https://github.com/acme/skills/tree/feature/x/skills/pdf":     {Repo: "acme/skills", Exact: true, refPath: []string{"feature", "x", "skills", "pdf"}},
		"https://github.com/acme/skills/blob/main/skills/pdf/SKILL.md": {Repo: "acme/skills", Exact: true, blob: true, refPath: []string{"main", "skills", "pdf", "SKILL.md"}},
	} {
		got, err := ParseSpec(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if got.Repo != want.Repo || got.Ref != want.Ref || got.Path != want.Path || got.Exact != want.Exact || got.blob != want.blob || !slices.Equal(got.refPath, want.refPath) {
			t.Errorf("%s: got %+v, want %+v", in, got, want)
		}
	}
	for _, in := range []string{"acme", "git@github.com:acme/skills.git", "https://gitlab.com/acme/skills", "acme/skills/../x", "-acme/skills", "acme/skills@", "ftp://github.com/acme/skills", "https://github.com/acme/skills/tree"} {
		if _, err := ParseSpec(in); err == nil {
			t.Errorf("%s was taken", in)
		}
	}
}

// fakeGitHub is a public repository, acme/skills, as GitHub serves it.
type fakeGitHub struct {
	mu      sync.Mutex
	def     string
	refs    map[string]string
	commits map[string]map[string]fakeFile
	calls   int
	// token, when set, makes the repository private: GitHub answers 404
	// to a request without it.
	token string
}

type fakeFile struct {
	body string
	exec bool
	link string
}

func newFakeGitHub(t *testing.T) (*fakeGitHub, Service) {
	f := &fakeGitHub{def: "main", refs: map[string]string{}, commits: map[string]map[string]fakeFile{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, Service{Dir: filepath.Join(t.TempDir(), "skills"), Protected: []string{}, API: srv.URL, Raw: srv.URL + "/raw", Client: srv.Client()}
}

// push makes files the repository's state on ref, and returns the commit.
func (f *fakeGitHub) push(ref string, files map[string]fakeFile) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	h := sha1.New()
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	fmt.Fprint(h, ref, len(f.commits))
	for _, k := range keys {
		fmt.Fprint(h, k, files[k])
	}
	sha := hex.EncodeToString(h.Sum(nil))
	f.commits[sha] = files
	f.refs[ref] = sha
	return sha
}

// treeOf is the tree of dir at a commit: a hash of what is under it.
func treeOf(files map[string]fakeFile, dir string) string {
	h := sha1.New()
	keys := make([]string, 0, len(files))
	for k := range files {
		if dir == "" || strings.HasPrefix(k, dir+"/") {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		fmt.Fprint(h, strings.TrimPrefix(k, dir+"/"), files[k])
	}
	return "t" + hex.EncodeToString(h.Sum(nil))
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	p := r.URL.Path
	if f.token != "" && r.Header.Get("Authorization") != "token "+f.token {
		http.Error(w, "{}", 404)
		return
	}
	commit := func(ref string) (string, bool) {
		if sha, ok := f.refs[ref]; ok {
			return sha, true
		}
		for sha := range f.commits {
			if len(ref) >= 7 && strings.HasPrefix(sha, ref) {
				return sha, true
			}
		}
		return "", false
	}
	js := func(v any) { json.NewEncoder(w).Encode(v) }
	switch {
	case p == "/repos/acme/skills":
		js(map[string]string{"default_branch": f.def})
	case strings.HasPrefix(p, "/repos/acme/skills/commits/"):
		sha, ok := commit(strings.TrimPrefix(p, "/repos/acme/skills/commits/"))
		if !ok {
			http.Error(w, "{}", 422)
			return
		}
		js(map[string]any{"sha": sha, "commit": map[string]any{"tree": map[string]string{"sha": treeOf(f.commits[sha], "")}}})
	case strings.HasPrefix(p, "/repos/acme/skills/contents"):
		files := f.commits[r.URL.Query().Get("ref")]
		parent := strings.Trim(strings.TrimPrefix(p, "/repos/acme/skills/contents"), "/")
		seen := map[string]bool{}
		var out []map[string]string
		for k := range files {
			rest, ok := strings.CutPrefix(k, parent+"/")
			if parent == "" {
				rest, ok = k, true
			}
			if dir, _, isDir := strings.Cut(rest, "/"); ok && isDir && !seen[dir] {
				seen[dir] = true
				out = append(out, map[string]string{"name": dir, "type": "dir", "sha": treeOf(files, path.Join(parent, dir))})
			}
		}
		if out == nil {
			http.NotFound(w, r)
			return
		}
		js(out)
	case strings.HasPrefix(p, "/repos/acme/skills/git/trees/"):
		// A commit's tree, or a folder's by the id contents gave it.
		id := strings.TrimPrefix(p, "/repos/acme/skills/git/trees/")
		files, dir := f.commits[id], ""
		for _, fs := range f.commits {
			for k := range fs {
				for d := path.Dir(k); files == nil && d != "."; d = path.Dir(d) {
					if treeOf(fs, d) == id {
						files, dir = fs, d
					}
				}
			}
		}
		if files == nil {
			http.NotFound(w, r)
			return
		}
		var tree []map[string]string
		for k := range files {
			if rel, ok := strings.CutPrefix(k, dir+"/"); ok || dir == "" {
				if dir == "" {
					rel = k
				}
				tree = append(tree, map[string]string{"path": rel, "type": "blob"})
			}
		}
		js(map[string]any{"tree": tree})
	case strings.HasPrefix(p, "/raw/acme/skills/"):
		sha, file, _ := strings.Cut(strings.TrimPrefix(p, "/raw/acme/skills/"), "/")
		ff, ok := f.commits[sha][file]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(ff.body))
	case strings.HasPrefix(p, "/repos/acme/skills/tarball/"):
		sha := strings.TrimPrefix(p, "/repos/acme/skills/tarball/")
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		top := "acme-skills-" + sha[:7] + "/"
		tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header", PAXRecords: map[string]string{"comment": sha}})
		tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: top, Mode: 0o755})
		keys := make([]string, 0)
		for k := range f.commits[sha] {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			ff := f.commits[sha][k]
			if ff.link != "" {
				tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: top + k, Linkname: ff.link, Mode: 0o777})
				continue
			}
			mode := int64(0o644)
			if ff.exec {
				mode = 0o755
			}
			tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: top + k, Mode: mode, Size: int64(len(ff.body))})
			tw.Write([]byte(ff.body))
		}
		tw.Close()
		gz.Close()
		w.Write(buf.Bytes())
	case strings.HasPrefix(p, "/repos/acme/skills/compare/"):
		a, b, _ := strings.Cut(strings.TrimPrefix(p, "/repos/acme/skills/compare/"), "...")
		from, to := f.commits[a], f.commits[b]
		var out []map[string]any
		for k, v := range to {
			if old, ok := from[k]; !ok {
				out = append(out, map[string]any{"filename": k, "status": "added", "additions": 1})
			} else if old != v {
				out = append(out, map[string]any{"filename": k, "status": "modified", "additions": 1, "deletions": 1})
			}
		}
		for k := range from {
			if _, ok := to[k]; !ok {
				out = append(out, map[string]any{"filename": k, "status": "removed", "deletions": 1})
			}
		}
		js(map[string]any{"files": out})
	default:
		http.NotFound(w, r)
	}
}

func skillMD(name, desc string) fakeFile {
	return fakeFile{body: "---\nname: " + name + "\ndescription: " + desc + "\n---\n\nDo it.\n"}
}

func TestASkillIsFetchedFromGitHubAndUpdatedWhenAsked(t *testing.T) {
	gh, s := newFakeGitHub(t)
	v1 := gh.push("main", map[string]fakeFile{
		"README.md":                  {body: "# skills\n"},
		"skills/pdf/SKILL.md":        skillMD("pdf", "Read PDFs."),
		"skills/pdf/scripts/fill.py": {body: "print(1)\n", exec: true},
		"skills/docx/SKILL.md":       skillMD("docx", "Write Word files."),
		"skills/sheets/SKILL.md":     skillMD("xlsx", "Spreadsheets."),
		"skills/linky/SKILL.md":      skillMD("linky", "Has a link."),
		"skills/linky/run":           {link: "/etc/passwd"},
		"node_modules/x/SKILL.md":    skillMD("nm", "Not looked at."),
	})

	env := map[string]any{"github": "https://github.com/acme/skills"}
	if _, err := s.Normalize("pdf", env); err != nil {
		t.Fatal(err)
	}
	o, ok := originOf(env)
	if !ok || o.Repo != "acme/skills" || o.Ref != "main" || o.Path != "skills/pdf" || o.Commit != v1 || o.Tree == "" || o.Digest == "" {
		t.Fatalf("origin %+v from %v", o, env)
	}
	if env["github"] != nil || env["files"] != 2 || env["description"] != "Read PDFs." {
		t.Fatalf("stored %v", env)
	}
	if st, err := os.Stat(filepath.Join(s.Dir, "pdf/scripts/fill.py")); err != nil || st.Mode().Perm() != 0o755 {
		t.Fatalf("the script was not kept executable: %v", err)
	}
	// A skill's folder need not be called as it is: its name finds it.
	if _, err := s.Normalize("xlsx", map[string]any{"github": "acme/skills"}); err != nil {
		t.Fatal(err)
	}
	// One the repository does not have is refused with what it has.
	_, err := s.Normalize("pptx", map[string]any{"github": "acme/skills"})
	if err == nil || !strings.Contains(err.Error(), "it has: docx, linky, pdf, xlsx") {
		t.Fatalf("%v", err)
	}
	// A link is refused, as in a folder.
	if _, err := s.Normalize("linky", map[string]any{"github": "acme/skills/skills/linky"}); err == nil || !strings.Contains(err.Error(), "is a link") {
		t.Fatalf("a link was taken: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, "linky")); err == nil {
		t.Fatal("a refused skill was kept")
	}
	if _, err := s.Normalize("pdf", map[string]any{"github": "acme/nothing"}); err == nil || !strings.Contains(err.Error(), "--git-env NAME") {
		t.Fatalf("%v", err)
	}

	cfg, _ := json.Marshal(env)
	out, err := s.Check(context.Background(), "pdf", cfg, nil)
	if err != nil || !strings.Contains(out, "up to date with main") {
		t.Fatalf("%s %v", out, err)
	}
	if st := s.Status("pdf", cfg); st == nil || len(st.Chips) != 1 || st.Chips[0].Text != "up to date" {
		t.Fatalf("%+v", st)
	}

	// A push outside the skill's folder is no update.
	gh.push("main", map[string]fakeFile{
		"README.md":                  {body: "# skills, now with more\n"},
		"skills/pdf/SKILL.md":        skillMD("pdf", "Read PDFs."),
		"skills/pdf/scripts/fill.py": {body: "print(1)\n", exec: true},
	})
	if out, _ := s.Check(context.Background(), "pdf", cfg, nil); !strings.Contains(out, "up to date") {
		t.Fatalf("a change elsewhere in the repository was an update: %s", out)
	}
	v3 := gh.push("main", map[string]fakeFile{
		"skills/pdf/SKILL.md":         skillMD("pdf", "Read and fill PDFs."),
		"skills/pdf/scripts/fill.py":  {body: "print(1)\n", exec: true},
		"skills/pdf/scripts/merge.py": {body: "print(2)\n", exec: true},
	})
	out, _ = s.Check(context.Background(), "pdf", cfg, nil)
	for _, want := range []string{"update available: " + v1[:7] + " → " + v3[:7] + ", 2 files changed", "M SKILL.md", "A scripts/merge.py", "--update"} {
		if !strings.Contains(out, want) {
			t.Errorf("check says %q, not %q", out, want)
		}
	}
	if st := s.Status("pdf", cfg); st.Action != "update" || st.Chips[0].Text != "update available" {
		t.Fatalf("%+v", st)
	}
	// Nothing changed until asked.
	if b, _ := os.ReadFile(filepath.Join(s.Dir, "pdf/SKILL.md")); !strings.Contains(string(b), "Read PDFs.") {
		t.Fatal("the kept copy changed without --update")
	}

	// An edit on the Mac is not replaced without --force.
	os.WriteFile(filepath.Join(s.Dir, "pdf/SKILL.md"), []byte("---\nname: pdf\ndescription: Mine.\n---\n\nMine.\n"), 0o644)
	if out, _ := s.Check(context.Background(), "pdf", cfg, nil); !strings.Contains(out, "changed on the Mac") {
		t.Fatalf("%s", out)
	}
	upd := map[string]any{}
	json.Unmarshal(cfg, &upd)
	upd["update"] = true
	if _, err := s.Normalize("pdf", upd); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("an edit on the Mac was replaced: %v", err)
	}
	upd = map[string]any{}
	json.Unmarshal(cfg, &upd)
	upd["update"], upd["force"] = true, true
	if _, err := s.Normalize("pdf", upd); err != nil {
		t.Fatal(err)
	}
	if o, _ := originOf(upd); o.Commit != v3 || upd["update"] != nil || upd["description"] != "Read and fill PDFs." || upd["files"] != 3 {
		t.Fatalf("%v", upd)
	}

	// Pinned to a commit, there is nothing to follow.
	pin := map[string]any{}
	cfg, _ = json.Marshal(upd)
	json.Unmarshal(cfg, &pin)
	pin["ref"] = v1[:12]
	if _, err := s.Normalize("pdf", pin); err != nil {
		t.Fatal(err)
	}
	cfg, _ = json.Marshal(pin)
	if out, _ := s.Check(context.Background(), "pdf", cfg, nil); !strings.Contains(out, "pinned to a commit") {
		t.Fatalf("%s", out)
	}

	// Copied in from a folder, the GitHub source is forgotten.
	local := skill(t, map[string]string{"SKILL.md": "---\nname: pdf\ndescription: Local.\n---\n\nHere.\n"})
	pin["path"] = local
	if _, err := s.Normalize("pdf", pin); err != nil {
		t.Fatal(err)
	}
	if _, ok := originOf(pin); ok || pin["source"] == nil {
		t.Fatalf("%v", pin)
	}
	pin["update"] = true
	if _, err := s.Normalize("pdf", pin); err == nil {
		t.Fatal("a skill from a folder was updated from GitHub")
	}
}

func TestAnAddressNamesTheBranchAndFolder(t *testing.T) {
	gh, s := newFakeGitHub(t)
	gh.push("main", map[string]fakeFile{"skills/pdf/SKILL.md": skillMD("pdf", "Main's.")})
	gh.push("feature/x", map[string]fakeFile{"skills/pdf/SKILL.md": skillMD("pdf", "The feature's.")})
	env := map[string]any{"github": "https://github.com/acme/skills/tree/feature/x/skills/pdf"}
	if _, err := s.Normalize("pdf", env); err != nil {
		t.Fatal(err)
	}
	if o, _ := originOf(env); o.Ref != "feature/x" || o.Path != "skills/pdf" || env["description"] != "The feature's." {
		t.Fatalf("%v", env)
	}
	env = map[string]any{"github": "https://github.com/acme/skills/blob/main/skills/pdf/SKILL.md"}
	if _, err := s.Normalize("pdf", env); err != nil || env["description"] != "Main's." {
		t.Fatalf("%v %v", env, err)
	}
	if _, err := s.Normalize("pdf", map[string]any{"github": "acme/skills", "ref": "nope"}); err == nil || !strings.Contains(err.Error(), "no branch, tag or commit nope") {
		t.Fatalf("%v", err)
	}

	cs, err := s.Choices(context.Background(), "github", map[string]any{"github": "acme/skills", "ref": "feature/x"}, nil)
	if err != nil || len(cs) != 1 || cs[0].Name != "pdf" || cs[0].Value != "acme/skills/skills/pdf" || cs[0].Note != "The feature's." {
		t.Fatalf("%+v %v", cs, err)
	}
}

func TestAFolderWithNoSkillOfItsOwnIsSearched(t *testing.T) {
	gh, s := newFakeGitHub(t)
	gh.push("main", map[string]fakeFile{
		"plugins/docs/skills/pdf/SKILL.md":  skillMD("pdf", "Read PDFs."),
		"plugins/docs/skills/xlsx/SKILL.md": skillMD("xlsx", "Spreadsheets."),
		"plugins/docs/README.md":            {body: "# docs\n"},
		"plugins/other/SKILL.md":            skillMD("other", "Its own."),
		"plugins/other/inner/SKILL.md":      skillMD("inner", "Under a skill."),
		"plugins/empty/README.md":           {body: "# nothing\n"},
		"plugins/bad/skill.md":              skillMD("bad", "Lower case."),
		"skills/top/SKILL.md":               skillMD("top", "Outside the folder."),
	})
	ctx := context.Background()
	names := func(cs []proxy.Choice) string {
		var out []string
		for _, c := range cs {
			out = append(out, c.Name+"="+c.Value)
		}
		return strings.Join(out, " ")
	}

	// A folder of skills lists the skills under it, and only those.
	cs, err := s.Choices(ctx, "github", map[string]any{"github": "acme/skills/plugins/docs"}, nil)
	if err != nil || names(cs) != "pdf=acme/skills/plugins/docs/skills/pdf xlsx=acme/skills/plugins/docs/skills/xlsx" {
		t.Fatalf("%s %v", names(cs), err)
	}
	// A skill's own folder is that skill, not what is under it.
	cs, err = s.Choices(ctx, "github", map[string]any{"github": "acme/skills/plugins/other"}, nil)
	if err != nil || names(cs) != "other=acme/skills/plugins/other" {
		t.Fatalf("%s %v", names(cs), err)
	}
	// An address naming only the branch is the whole repository.
	cs, err = s.Choices(ctx, "github", map[string]any{"github": "https://github.com/acme/skills/tree/main"}, nil)
	if err != nil || !strings.Contains(names(cs), "top=acme/skills/skills/top@main") || !strings.Contains(names(cs), "pdf=") {
		t.Fatalf("%s %v", names(cs), err)
	}
	if _, err := s.Choices(ctx, "github", map[string]any{"github": "acme/skills/plugins/empty"}, nil); err == nil || !strings.Contains(err.Error(), "nor in a folder under it") {
		t.Fatalf("%v", err)
	}
	if _, err := s.Choices(ctx, "github", map[string]any{"github": "acme/skills/plugins/nowhere"}, nil); err == nil || !strings.Contains(err.Error(), "no folder plugins/nowhere") {
		t.Fatalf("%v", err)
	}

	// Added from the folder, by name, it keeps the skill's own folder.
	env := map[string]any{"github": "acme/skills/plugins/docs"}
	if _, err := s.Normalize("xlsx", env); err != nil {
		t.Fatal(err)
	}
	if o, _ := originOf(env); o.Path != "plugins/docs/skills/xlsx" || env["description"] != "Spreadsheets." {
		t.Fatalf("%v", env)
	}
	if _, err := s.Normalize("top", map[string]any{"github": "acme/skills/plugins/docs"}); err == nil || !strings.Contains(err.Error(), "acme/skills/plugins/docs @ main has no skill named top; it has: pdf, xlsx") {
		t.Fatalf("%v", err)
	}
	// A folder with no skill under it is read as one, and its check says why not.
	if _, err := s.Normalize("bad", map[string]any{"github": "acme/skills/plugins/bad"}); err == nil || !strings.Contains(err.Error(), "must be named SKILL.md") {
		t.Fatalf("%v", err)
	}

	// An update reads the skill's folder alone: a skill found under it
	// once its own SKILL.md is gone is not taken in its place.
	gh.push("main", map[string]fakeFile{
		"plugins/docs/skills/xlsx/README.md":       {body: "moved\n"},
		"plugins/docs/skills/xlsx/v2/SKILL.md":     skillMD("xlsx", "Moved down."),
		"plugins/docs/skills/xlsx/v2/notes/one.md": {body: "1\n"},
	})
	env["update"] = true
	if _, err := s.Normalize("xlsx", env); err == nil || !strings.Contains(err.Error(), "no SKILL.md") {
		t.Fatalf("an update took a skill under its folder: %v %v", env, err)
	}
}

func TestWhatBecameOfASkillUpstreamIsToldApart(t *testing.T) {
	gh, s := newFakeGitHub(t)
	gh.push("main", map[string]fakeFile{
		"skills/pdf/SKILL.md":  skillMD("pdf", "Read PDFs."),
		"skills/docx/SKILL.md": skillMD("docx", "Word files."),
		"skills/xlsx/SKILL.md": skillMD("xlsx", "Spreadsheets."),
		"skills/pptx/SKILL.md": skillMD("pptx", "Slides."),
		"skills/odt/SKILL.md":  skillMD("odt", "Open documents."),
	})
	ctx := context.Background()
	envs := map[string]map[string]any{}
	for _, n := range []string{"pdf", "docx", "xlsx", "pptx", "odt"} {
		envs[n] = map[string]any{"github": "acme/skills"}
		if _, err := s.Normalize(n, envs[n]); err != nil {
			t.Fatal(n, err)
		}
	}
	v2 := gh.push("main", map[string]fakeFile{
		"tools/pdf/SKILL.md":   skillMD("pdf", "Read PDFs, moved."),          // its folder moved
		"skills/docx/SKILL.md": skillMD("word", "Word files, renamed."),      // its name changed
		"skills/pptx/NOTES.md": {body: "SKILL.md is gone, the folder not\n"}, // no longer a skill
		"skills/odt/SKILL.md":  skillMD("odt", "Open documents, better."),    // only its content changed
		// xlsx is gone altogether.
	})
	look := func(n string) (string, *proxy.EnvStatus) {
		cfg, _ := json.Marshal(envs[n])
		out, err := s.Check(ctx, n, cfg, nil)
		if err != nil {
			t.Fatal(n, err)
		}
		return out, s.Status(n, cfg)
	}
	for _, c := range []struct{ name, says, chip, action string }{
		{"pdf", "moved from skills/pdf to tools/pdf", "update available", "update"},
		{"docx", "renamed upstream: at " + v2[:7] + " its SKILL.md is named word", "renamed upstream", ""},
		{"xlsx", "removed upstream: at " + v2[:7] + " it has no folder skills/xlsx, nor a skill named xlsx", "removed upstream", ""},
		{"pptx", "no longer a skill: at " + v2[:7] + ", skills/pptx has no SKILL.md", "no longer a skill", ""},
		{"odt", "update available: ", "update available", "update"},
	} {
		out, st := look(c.name)
		if !strings.Contains(out, c.says) {
			t.Errorf("%s: check says %q, not %q", c.name, out, c.says)
		}
		if st == nil || len(st.Chips) != 1 || st.Chips[0].Text != c.chip || st.Action != c.action {
			t.Errorf("%s: status %+v, not %s/%q", c.name, st, c.chip, c.action)
		}
	}
	if out, _ := look("docx"); !strings.Contains(out, "psps env add skill word --github acme/skills/skills/docx@main") {
		t.Errorf("a rename does not say how to take it: %s", out)
	}

	update := func(n string) ([]string, error) {
		envs[n]["update"] = true
		return s.Normalize(n, envs[n])
	}
	// The move is followed when the update is taken.
	w, err := update("pdf")
	if o, _ := originOf(envs["pdf"]); err != nil || o.Path != "tools/pdf" || o.Commit != v2 || envs["pdf"]["description"] != "Read PDFs, moved." {
		t.Fatalf("%v %v", envs["pdf"], err)
	}
	if !strings.Contains(strings.Join(w, " "), "pdf moved in acme/skills: skills/pdf → tools/pdf") {
		t.Errorf("the move was not said: %q", w)
	}
	if out, st := look("pdf"); !strings.Contains(out, "up to date") || st.Chips[0].Text != "up to date" {
		t.Errorf("after the move: %s", out)
	}
	// The rest are refused and left as they were.
	for n, want := range map[string]string{
		"docx": `its name is "word", but it is added as "docx"`,
		"xlsx": "nor a skill named xlsx anywhere: it was removed upstream",
		"pptx": "no SKILL.md",
	} {
		if _, err := update(n); err == nil || !strings.Contains(err.Error(), n+" was left as it was") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", n, err)
		}
		if _, err := os.Stat(filepath.Join(s.Dir, n, "SKILL.md")); err != nil {
			t.Errorf("%s's kept copy went: %v", n, err)
		}
	}
}

// A private repository is read with a git env's token, which the daemon
// looks up; the env is kept, so an update and a check read it the same way.
func TestAPrivateRepositoryIsReadWithAGitEnvsToken(t *testing.T) {
	gh, s := newFakeGitHub(t)
	gh.token = "secret"
	gh.push("main", map[string]fakeFile{"skills/pdf/SKILL.md": skillMD("pdf", "Read PDFs.")})
	var asked []string
	s.Token = func(_ context.Context, env string) (string, error) {
		asked = append(asked, env)
		if env != "hongzio" {
			return "", proxy.Deny("there is no git env %s", env)
		}
		return "secret", nil
	}

	if _, err := s.Normalize("pdf", map[string]any{"github": "acme/skills"}); err == nil || !strings.Contains(err.Error(), "--git-env NAME") {
		t.Fatalf("unauthenticated: %v", err)
	}
	if _, err := s.Normalize("pdf", map[string]any{"github": "acme/skills", "git_env": "nobody"}); err == nil || !strings.Contains(err.Error(), "no git env nobody") {
		t.Fatalf("an unknown env: %v", err)
	}
	env := map[string]any{"github": "acme/skills", "git_env": "hongzio"}
	if _, err := s.Normalize("pdf", env); err != nil {
		t.Fatal(err)
	}
	if o, _ := originOf(env); o.GitEnv != "hongzio" || o.Path != "skills/pdf" {
		t.Fatalf("origin %+v", o)
	}
	if _, ok := env["git_env"]; ok {
		t.Fatalf("git_env stored beside the origin: %v", env)
	}

	gh.push("main", map[string]fakeFile{"skills/pdf/SKILL.md": skillMD("pdf", "Read PDFs, faster.")})
	cfg, _ := json.Marshal(env)
	if out, err := s.Check(context.Background(), "pdf", cfg, nil); err != nil || !strings.Contains(out, "update") {
		t.Fatalf("check: %s %v", out, err)
	}
	env["update"] = true
	if _, err := s.Normalize("pdf", env); err != nil || env["description"] != "Read PDFs, faster." {
		t.Fatalf("update: %v %v", err, env)
	}
	// - reads it unauthenticated again, which a private one refuses.
	env["update"], env["git_env"] = true, "-"
	if _, err := s.Normalize("pdf", env); err == nil || !strings.Contains(err.Error(), "left as it was") {
		t.Fatalf("unauthenticated update: %v", err)
	}
	if slices.Contains(asked, "") {
		t.Fatalf("a token was asked for no env: %q", asked)
	}
	// The form's list of skills reads it the same way.
	if cs, err := s.Choices(context.Background(), "github", map[string]any{"github": "acme/skills", "git_env": "hongzio"}, nil); err != nil || len(cs) != 1 || cs[0].Name != "pdf" {
		t.Fatalf("choices %v %v", cs, err)
	}
	// --path has no repository to read.
	if _, err := s.Normalize("pdf", map[string]any{"path": t.TempDir(), "git_env": "hongzio"}); err == nil || !strings.Contains(err.Error(), "--git-env") {
		t.Fatalf("--path with --git-env: %v", err)
	}
}
