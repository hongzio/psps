package customproxy

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/proxy/skillproxy"
)

// A source is where services are found: a folder of the Mac's or a GitHub
// repository (public, or private with a git env's token), holding one
// service at its top or several under it, each a folder with
// psps-service.toml. A service is copied from its source when it is
// installed, checked, and kept as it was then: its script runs with the
// operator's secrets, so nothing upstream reaches it until the operator
// updates it.

const (
	// scanDepth is how far under a source's folder services are looked for.
	scanDepth = 4
	// maxManifest bounds a manifest read while a source is scanned.
	maxManifest  = 256 << 10
	fetchTimeout = 2 * time.Minute
)

// Origin is where an installed service came from: Path for a folder of
// the Mac's, Repo and the rest for GitHub.
type Origin struct {
	Path string `json:"path,omitempty"`
	Repo string `json:"repo,omitempty"`
	// Ref is the branch, tag or commit followed, Sub the service's folder
	// in the repository, Commit and Tree what it was fetched at.
	Ref    string `json:"ref,omitempty"`
	Sub    string `json:"sub,omitempty"`
	Commit string `json:"commit,omitempty"`
	Tree   string `json:"tree,omitempty"`
	// GitEnv is the git env whose token reads the repository.
	GitEnv string `json:"git_env,omitempty"`
	// Digest is the files as installed, to tell an edit made on the Mac
	// since.
	Digest    string    `json:"digest"`
	FetchedAt time.Time `json:"fetched_at"`
}

// GitHub is whether it came from GitHub.
func (o Origin) GitHub() bool { return o.Repo != "" }

func (o Origin) String() string {
	if !o.GitHub() {
		return o.Path
	}
	s := strings.TrimSuffix("github.com/"+o.Repo+"/"+o.Sub, "/") + " @ " + o.Ref
	if len(o.Commit) >= 7 && !strings.HasPrefix(o.Commit, o.Ref) {
		s += " (" + o.Commit[:7] + ")"
	}
	return s
}

// Found is a service a source has, as its manifest says; Error is why it
// could not be installed as it is.
type Found struct {
	Name    string `json:"name,omitempty"`
	Summary string `json:"summary,omitempty"`
	// Where is its folder: a path of the Mac's, or one in the repository.
	Where string `json:"where"`
	Error string `json:"error,omitempty"`
}

// Fetcher opens sources. GitHub reads repositories (its Token reads a
// private one with a git env's); Protected are the Mac's folders a
// service is never copied from (psps's own).
type Fetcher struct {
	GitHub    skillproxy.Service
	Protected []string
}

// Source is an opened source.
type Source struct {
	dir    string
	repo   *skillproxy.Repo
	gitEnv string
}

// IsPath is whether a source as typed names a folder of the Mac's rather
// than a GitHub repository.
func IsPath(source string) bool {
	return strings.HasPrefix(source, "/") || strings.HasPrefix(source, ".") || strings.HasPrefix(source, "~")
}

// Open opens source: an absolute folder of the Mac's, or a GitHub source as
// skills take one (owner/repo, owner/repo/PATH, a github.com address).
func (f Fetcher) Open(ctx context.Context, source, ref, gitEnv string) (*Source, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, proxy.Deny("give a source: a folder of the Mac's, or a GitHub repository as owner/repo[/PATH]")
	}
	if IsPath(source) {
		if ref != "" || gitEnv != "" {
			return nil, proxy.Deny("--ref and --git-env are for a source on GitHub; a folder of the Mac's is copied as it is now")
		}
		dir, err := f.folder(source)
		if err != nil {
			return nil, err
		}
		return &Source{dir: dir}, nil
	}
	sp, err := skillproxy.ParseSpec(source)
	if err != nil {
		return nil, err
	}
	repo, err := f.GitHub.OpenRepo(ctx, sp, ref, gitEnv)
	if err != nil {
		return nil, err
	}
	return &Source{repo: repo, gitEnv: gitEnv}, nil
}

// folder is source as a real, absolute folder that is not psps's own.
func (f Fetcher) folder(source string) (string, error) {
	// ~ is the operator's home: the daemon runs as them.
	if source == "~" || strings.HasPrefix(source, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			source = filepath.Join(home, source[1:])
		}
	}
	if !filepath.IsAbs(source) {
		return "", proxy.Deny("%s is not an absolute path: the daemon does not know where it was typed", source)
	}
	dir, err := filepath.EvalSymlinks(source)
	if errors.Is(err, fs.ErrNotExist) {
		return "", proxy.Deny("%s does not exist", source)
	}
	if err != nil {
		return "", err
	}
	for _, p := range f.Protected {
		if rp, err := filepath.EvalSymlinks(p); err == nil {
			p = rp
		}
		if dir == p || strings.HasPrefix(dir, p+"/") || strings.HasPrefix(p, dir+"/") {
			return "", proxy.Deny("%s is psps's own folder or holds one: copy the service somewhere else first", source)
		}
	}
	return dir, nil
}

// Scan lists the services the source has: its own folder's, or the
// folders under it, up to four down, that hold psps-service.toml.
func (s *Source) Scan(ctx context.Context) ([]Found, error) {
	if s.repo == nil {
		return s.scanDir()
	}
	dirs, err := s.repo.Find(ctx, ManifestFile, scanDepth)
	if err != nil {
		return nil, err
	}
	out := make([]Found, len(dirs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, d := range dirs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			out[i] = Found{Where: d}
			b, err := s.repo.Read(ctx, path.Join(d, ManifestFile), maxManifest)
			if err == nil {
				var m Manifest
				m, err = ParseManifest(path.Join(d, ManifestFile), b)
				out[i].Name, out[i].Summary = m.Name, m.Summary
			}
			if err != nil {
				out[i].Error = err.Error()
			}
		}()
	}
	wg.Wait()
	return out, nil
}

func (s *Source) scanDir() ([]Found, error) {
	var out []Found
	var walk func(dir string, depth int) error
	walk = func(dir string, depth int) error {
		b, err := os.ReadFile(filepath.Join(dir, ManifestFile))
		if err == nil {
			f := Found{Where: dir}
			m, err := ParseManifest(filepath.Join(dir, ManifestFile), b)
			f.Name, f.Summary = m.Name, m.Summary
			if err != nil {
				f.Error = err.Error()
			}
			out = append(out, f)
			// A service's own folders are its own, not services.
			return nil
		}
		if depth >= scanDepth {
			return nil
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			n := e.Name()
			if !e.IsDir() || strings.HasPrefix(n, ".") || n == "node_modules" {
				continue
			}
			if err := walk(filepath.Join(dir, n), depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(s.dir, 0); err != nil {
		return nil, err
	}
	return out, nil
}

// Spec is the source as it is kept: owner/repo[/PATH] at the ref it
// reads, or the folder's path.
func (s *Source) Spec() (source, ref string) {
	if s.repo == nil {
		return s.dir, ""
	}
	return strings.TrimSuffix(s.repo.Name()+"/"+s.repo.Path(), "/"), s.repo.Ref()
}

// SourceWhere is what a kept source is, as Where says it.
func SourceWhere(source, ref string) string {
	if IsPath(source) {
		return source
	}
	return "github.com/" + source + " @ " + ref
}

// Where is what the source is, for what is said.
func (s *Source) Where() string {
	if s.repo == nil {
		return s.dir
	}
	return strings.TrimSuffix("github.com/"+s.repo.Name()+"/"+s.repo.Path(), "/") + " @ " + s.repo.Ref()
}

// Fetch reads and checks the service in where, one Scan found, and says
// where it came from; nothing is kept yet.
func (s *Source) Fetch(ctx context.Context, where string) (Package, Origin, error) {
	now := time.Now().UTC().Truncate(time.Second)
	if s.repo == nil {
		pk, err := LoadDir(where)
		return pk, Origin{Path: where, Digest: pk.Digest, FetchedAt: now}, err
	}
	files, err := s.repo.Files(ctx, where, "service", maxFiles, maxFileBytes, maxBytes)
	if err != nil {
		return Package{}, Origin{}, err
	}
	label := strings.TrimSuffix(s.repo.Name()+"/"+where, "/")
	pk, err := FromFiles(label, files)
	if err != nil {
		return pk, Origin{}, err
	}
	tree, err := s.repo.Tree(ctx, where)
	if err != nil {
		return pk, Origin{}, err
	}
	return pk, Origin{Repo: s.repo.Name(), Ref: s.repo.Ref(), Sub: where, Commit: s.repo.Commit(), Tree: tree,
		GitEnv: s.gitEnv, Digest: pk.Digest, FetchedAt: now}, nil
}

// Pick is the service called name among found, or why there is none.
func Pick(where string, found []Found, name string) (Found, error) {
	var names []string
	for _, f := range found {
		if f.Name == name {
			return f, nil
		}
		if f.Name != "" {
			names = append(names, f.Name)
		}
	}
	if len(names) == 0 {
		return Found{}, proxy.Deny("%s has no service: none of its folders, up to %d down, has a %s psps can read", where, scanDepth, ManifestFile)
	}
	slices.Sort(names)
	return Found{}, proxy.Deny("%s has no service named %s; it has: %s", where, name, strings.Join(slices.Compact(names), ", "))
}

// Refetch opens o's source again, with ref and gitEnv in place of its own
// when set, for an update.
func (f Fetcher) Refetch(ctx context.Context, o Origin, ref string, gitEnv *string) (Package, Origin, error) {
	if !o.GitHub() {
		if ref != "" || gitEnv != nil {
			return Package{}, Origin{}, proxy.Deny("--ref and --git-env are for a service from GitHub; this one is copied from %s", o.Path)
		}
		src, err := f.Open(ctx, o.Path, "", "")
		if err != nil {
			return Package{}, Origin{}, err
		}
		return src.Fetch(ctx, src.dir)
	}
	ge := o.GitEnv
	if gitEnv != nil {
		ge = *gitEnv
	}
	if ref == "" {
		ref = o.Ref
	}
	g, err := f.GitHub.OpenRepo(ctx, skillproxy.Spec{Repo: o.Repo, Path: o.Sub, Exact: true}, ref, ge)
	if err != nil {
		return Package{}, Origin{}, err
	}
	return (&Source{repo: g, gitEnv: ge}).Fetch(ctx, o.Sub)
}
