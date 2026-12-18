package skillproxy

import (
	"slices"
	"strings"
	"testing"
)

// A repository is opened for others to search and read as skills are:
// the folders holding a file of a name, one file, and a folder's files.
func TestARepositoryIsReadForOtherFolders(t *testing.T) {
	gh, s := newFakeGitHub(t)
	commit := gh.push("main", map[string]fakeFile{
		"services/deploy/psps-service.toml": {body: "name = \"deploy\"\n"},
		"services/deploy/run":               {body: "#!/bin/sh\n", exec: true},
		"services/deploy/usage/SKILL.md":    {body: "---\nname: deploy\n---\n"},
		"node_modules/x/psps-service.toml":  {body: "name = \"x\"\n"},
		"a/b/c/d/e/f/psps-service.toml":     {body: "too deep\n"},
		"README.md":                         {body: "hi\n"},
	})
	sp, err := ParseSpec("acme/skills")
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.OpenRepo(t.Context(), sp, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if r.Name() != "acme/skills" || r.Ref() != "main" || r.Commit() != commit {
		t.Fatalf("repo %s @ %s %s", r.Name(), r.Ref(), r.Commit())
	}
	dirs, err := r.Find(t.Context(), "psps-service.toml", 4)
	if err != nil || !slices.Equal(dirs, []string{"services/deploy"}) {
		t.Fatalf("find: %v %v", dirs, err)
	}
	b, err := r.Read(t.Context(), "services/deploy/psps-service.toml", 1<<10)
	if err != nil || !strings.Contains(string(b), "deploy") {
		t.Fatalf("read: %q %v", b, err)
	}
	files, err := r.Files(t.Context(), "services/deploy", "service", 10, 1<<10, 1<<20)
	if err != nil || len(files) != 3 {
		t.Fatalf("files: %+v %v", files, err)
	}
	for _, f := range files {
		if f.Path == "run" && !f.Exec {
			t.Error("run lost its exec bit")
		}
	}
	if _, err := r.Files(t.Context(), "services/deploy", "service", 2, 1<<10, 1<<20); err == nil || !strings.Contains(err.Error(), "more than 2 files") {
		t.Fatalf("limits: %v", err)
	}
	if tree, err := r.Tree(t.Context(), "services/deploy"); err != nil || tree == "" {
		t.Fatalf("tree: %q %v", tree, err)
	}
}
