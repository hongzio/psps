package skillproxy

import (
	"context"
	"errors"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/hongzio/psps/internal/proxy"
)

// Repo is a GitHub repository at one commit, read as skills are (public,
// or private with a git env's token), for what else psps keeps from GitHub
// as folders: custom services.
type Repo struct {
	g github
	r resolved
}

// OpenRepo settles sp's ref (ref, when given, in its place) and the commit
// it names now.
func (s Service) OpenRepo(ctx context.Context, sp Spec, ref, gitEnv string) (*Repo, error) {
	g, err := s.github(ctx, gitEnv)
	if err != nil {
		return nil, err
	}
	r, err := g.resolve(ctx, sp, ref)
	if err != nil {
		return nil, err
	}
	return &Repo{g: g, r: r}, nil
}

// Name is owner/repo.
func (r *Repo) Name() string { return r.r.Repo }

// Ref is the branch, tag or commit followed.
func (r *Repo) Ref() string { return r.r.Ref }

// Commit is the commit the ref names now.
func (r *Repo) Commit() string { return r.r.commit }

// Path is the folder the source named; empty, the top.
func (r *Repo) Path() string { return r.r.Path }

// Tree is the git tree of p at the commit: what changes when, and only
// when, the files under p do.
func (r *Repo) Tree(ctx context.Context, p string) (string, error) {
	return r.g.tree(ctx, r.r.Repo, r.r.commit, r.r.top, p)
}

// Find is every folder at or under Path, up to depth folders down, that
// holds a file called base; node_modules and .git are not looked in.
func (r *Repo) Find(ctx context.Context, base string, depth int) ([]string, error) {
	tree := r.r.commit
	if r.r.Path != "" {
		t, err := r.Tree(ctx, r.r.Path)
		if err != nil {
			return nil, err
		}
		tree = t
	}
	var t struct {
		Tree []struct {
			Path, Type string
		} `json:"tree"`
		Truncated bool `json:"truncated"`
	}
	if err := r.g.getJSON(ctx, "/repos/"+r.r.Repo+"/git/trees/"+tree+"?recursive=1", &t); err != nil {
		if errors.Is(err, errMissing) {
			return nil, r.g.missingRepo(r.r.Repo)
		}
		return nil, err
	}
	var out []string
	for _, e := range t.Tree {
		if e.Type != "blob" || path.Base(e.Path) != base {
			continue
		}
		dir := path.Dir(e.Path)
		if dir == "." {
			dir = ""
		}
		segs := strings.Split(dir, "/")
		if dir != "" && (len(segs) > depth || slices.Contains(segs, "node_modules") || slices.Contains(segs, ".git")) {
			continue
		}
		out = append(out, path.Join(r.r.Path, dir))
	}
	if len(out) == 0 && t.Truncated {
		return nil, proxy.Deny("github.com/%s is too large to search: give the folder, owner/repo/PATH", strings.TrimSuffix(r.r.Repo+"/"+r.r.Path, "/"))
	}
	slices.Sort(out)
	return out, nil
}

// Read is the file p at the commit, up to max bytes.
func (r *Repo) Read(ctx context.Context, p string, max int64) ([]byte, error) {
	res, err := r.g.open(ctx, r.g.raw+"/"+r.r.Repo+"/"+r.r.commit+"/"+escPath(p))
	if err != nil {
		if errors.Is(err, errMissing) {
			return nil, proxy.Deny("%s has no file %s at %s", r.r.Repo, p, short(r.r.commit))
		}
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, max+1))
	if err != nil {
		return nil, proxy.Deny("GitHub's copy of %s/%s could not be read: %v", r.r.Repo, p, err)
	}
	if int64(len(b)) > max {
		return nil, proxy.Deny("%s/%s is larger than %d KiB", r.r.Repo, p, max>>10)
	}
	return b, nil
}

// Files are the files under p at the commit, as what (a "service") with
// up to files of them, file bytes each and total in all; a link is
// refused.
func (r *Repo) Files(ctx context.Context, p, what string, files, file, total int) ([]File, error) {
	return r.g.filesWithin(ctx, r.r, p, limits{what: what, files: files, file: file, total: total})
}
