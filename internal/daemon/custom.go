package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/creds"
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/proxy/customproxy"
	"github.com/hongzio/psps/internal/proxy/skillproxy"
	"github.com/hongzio/psps/internal/store"
)

// Custom services (internal/proxy/customproxy): the operator installs a
// service from a folder of the Mac's or a GitHub repository, and it joins
// the registry like one of psps's own; an agent of an isolation it is
// exposed to asks it for an action at its own address on mail's port, and
// the daemon runs the service's script on the Mac, apart from itself (a
// supervisor in a session of its own), so a run outlives a daemon restart.
// A daemon that starts finds the runs still going by their folders' locks.

const (
	// runWait is how long a request waits for its run when it does not
	// say, under the two minutes an agent's Bash tool allows by default;
	// runWaitMax is under the ten it allows at most.
	runWait    = 90 * time.Second
	runWaitMax = 540 * time.Second
	// runInputMax bounds an action's input.
	runInputMax = 1 << 20
	// runKeep is how long an ended run, and what it printed, is kept.
	runKeep = 14 * 24 * time.Hour
	// runsPerIsolation and runsAtOnce bound the runs going at once.
	runsPerIsolation = 8
	runsAtOnce       = 32
	// runPATH is what a script finds commands in: launchd's own has no
	// Homebrew.
	runPATH = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
)

// A run is looked at for its end every followFast at first, as most end
// within a second and the one who asked is waiting, then less often, up
// to every followPoll; whether its supervisor still holds it, every
// followHeld.
var (
	followFast = 10 * time.Millisecond
	followPoll = 300 * time.Millisecond
	followHeld = 1500 * time.Millisecond
)

// followEvery is how long to wait before looking at a run again, a while
// after it started being followed.
func followEvery(since time.Duration) time.Duration {
	switch {
	case since < time.Second:
		return followFast
	case since < 5*time.Second:
		return max(followFast, min(followPoll, 50*time.Millisecond))
	}
	return followPoll
}

// CustomConfig says where custom services and their runs are kept, and
// how a run's supervisor is started.
type CustomConfig struct {
	// Dir holds the installed services, Runs the runs' folders, State the
	// envs' state folders (a script's PSPS_STATE_DIR).
	Dir, Runs, State string
	// Deny are psps's own folders, which a script is kept from.
	Deny []string
	// Supervisor is the command that supervises a run (psps __svc-run),
	// with SupervisorEnv in its environment.
	Supervisor    []string
	SupervisorEnv []string
	// GitHubAPI and GitHubRaw stand in for GitHub's (tests).
	GitHubAPI, GitHubRaw string
	// NoSandbox runs scripts without sandbox-exec (tests only).
	NoSandbox bool
}

type customState struct {
	cfg     CustomConfig
	fetcher customproxy.Fetcher
	// ops runs installs, updates and removals one at a time.
	ops sync.Mutex

	mu     sync.Mutex
	svcs   map[string]*customproxy.Service
	broken map[string]string
	// ended is closed when the run it is kept for ends.
	ended map[int64]chan struct{}
}

// SetCustom turns custom services on: the installed ones join the
// registry, and the runs still going are followed.
func (m *Manager) SetCustom(cfg CustomConfig) {
	for _, d := range []*string{&cfg.Dir, &cfg.Runs, &cfg.State} {
		os.MkdirAll(*d, 0o700)
		if r, err := filepath.EvalSymlinks(*d); err == nil {
			*d = r
		}
	}
	for i, d := range cfg.Deny {
		if r, err := filepath.EvalSymlinks(d); err == nil {
			cfg.Deny[i] = r
		}
	}
	c := &customState{cfg: cfg, svcs: map[string]*customproxy.Service{}, broken: map[string]string{}, ended: map[int64]chan struct{}{}}
	c.fetcher = customproxy.Fetcher{GitHub: skillproxy.Service{Token: m.gitToken, API: cfg.GitHubAPI, Raw: cfg.GitHubRaw}, Protected: cfg.Deny}
	m.custom = c
	rows, err := m.store.CustomServices()
	if err != nil {
		m.log.Printf("custom services: %v", err)
	}
	for _, row := range rows {
		m.loadCustom(row)
	}
	m.rebuildRegistry()
	runs, err := m.store.CustomRuns(store.RunFilter{Running: true})
	if err != nil {
		m.log.Printf("custom runs: %v", err)
	}
	for _, r := range runs {
		m.follow(r.ID)
	}
}

// customServices are the installed services that load, by name, for the
// registry.
func (m *Manager) customServices() []proxy.Service {
	if m.custom == nil {
		return nil
	}
	c := m.custom
	c.mu.Lock()
	defer c.mu.Unlock()
	names := make([]string, 0, len(c.svcs))
	for n := range c.svcs {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]proxy.Service, 0, len(names))
	for _, n := range names {
		out = append(out, c.svcs[n])
	}
	return out
}

func (m *Manager) customService(name string) (*customproxy.Service, bool) {
	if m.custom == nil {
		return nil, false
	}
	m.custom.mu.Lock()
	defer m.custom.mu.Unlock()
	s, ok := m.custom.svcs[name]
	return s, ok
}

// isCustom is whether service is one the operator installed.
func (m *Manager) isCustom(service string) bool {
	_, ok := m.customService(service)
	return ok
}

// loadCustom reads an installed service's folder; one that does not load
// is kept aside, with why, and not served.
func (m *Manager) loadCustom(row store.CustomService) {
	c := m.custom
	var o customproxy.Origin
	json.Unmarshal(row.Origin, &o)
	dir := filepath.Join(c.cfg.Dir, row.Name)
	pk, err := customproxy.LoadDir(dir)
	if err == nil && pk.Manifest.Name != row.Name {
		err = fmt.Errorf("its manifest is named %s now", pk.Manifest.Name)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		m.log.Printf("custom service %s is not served: %v", row.Name, err)
		delete(c.svcs, row.Name)
		c.broken[row.Name] = err.Error()
		creds.Drop(row.Name)
		return
	}
	delete(c.broken, row.Name)
	c.svcs[row.Name] = &customproxy.Service{Pkg: pk, Dir: dir, Origin: o}
	creds.Add(row.Name, pk.Manifest.SecretNames())
}

// --- installing ---------------------------------------------------------------

func (m *Manager) customOn() error {
	if m.custom == nil {
		return httpError{http.StatusServiceUnavailable, errors.New("this psps has no custom services")}
	}
	return nil
}

// CustomList is every installed service.
func (m *Manager) CustomList() ([]api.CustomService, error) {
	if err := m.customOn(); err != nil {
		return nil, err
	}
	rows, err := m.store.CustomServices()
	if err != nil {
		return nil, err
	}
	out := []api.CustomService{}
	for _, row := range rows {
		out = append(out, m.customView(row))
	}
	return out, nil
}

func (m *Manager) customView(row store.CustomService) api.CustomService {
	c := m.custom
	v := api.CustomService{Name: row.Name, InstalledAt: row.InstalledAt, UpdatedAt: row.UpdatedAt, Envs: []string{}}
	json.Unmarshal(row.Origin, &v.Origin)
	c.mu.Lock()
	s, ok := c.svcs[row.Name]
	v.Error = c.broken[row.Name]
	c.mu.Unlock()
	if ok {
		man := s.Manifest()
		v.Manifest, v.Summary, v.Warnings = &man, man.Summary, s.Pkg.Warnings
		v.Changed = v.Origin.Digest != "" && s.Pkg.Digest != v.Origin.Digest
	}
	envs, _ := m.store.Envs(row.Name)
	for _, e := range envs {
		v.Envs = append(v.Envs, e.Name)
	}
	runs, _ := m.store.CustomRuns(store.RunFilter{Service: row.Name, Running: true})
	v.Running = len(runs)
	return v
}

// ScanCustom lists the services a source has.
func (m *Manager) ScanCustom(ctx context.Context, req api.CustomSource) (api.CustomScan, error) {
	if err := m.customOn(); err != nil {
		return api.CustomScan{}, err
	}
	src, err := m.custom.fetcher.Open(ctx, req.Source, req.Ref, req.GitEnv)
	if err != nil {
		return api.CustomScan{}, denied(err)
	}
	found, err := src.Scan(ctx)
	if err != nil {
		return api.CustomScan{}, denied(err)
	}
	if found == nil {
		found = []customproxy.Found{}
	}
	return api.CustomScan{Where: src.Where(), Services: found}, nil
}

// CustomSources is every source kept to install from.
func (m *Manager) CustomSources() ([]api.SavedSource, error) {
	if err := m.customOn(); err != nil {
		return nil, err
	}
	rows, err := m.store.CustomSources()
	if err != nil {
		return nil, err
	}
	out := []api.SavedSource{}
	for _, r := range rows {
		out = append(out, savedSource(r))
	}
	return out, nil
}

func savedSource(r store.CustomSource) api.SavedSource {
	return api.SavedSource{ID: r.ID, Source: r.Source, Ref: r.Ref, GitEnv: r.GitEnv, Where: customproxy.SourceWhere(r.Source, r.Ref), AddedAt: r.AddedAt}
}

// AddCustomSource keeps a source once it has been read, so a typo or a
// repository its git env cannot read is not kept; what it has comes back.
// One kept already is read with req's git env from now on.
func (m *Manager) AddCustomSource(ctx context.Context, req api.CustomSource) (api.SourceAdded, error) {
	if err := m.customOn(); err != nil {
		return api.SourceAdded{}, err
	}
	src, err := m.custom.fetcher.Open(ctx, req.Source, req.Ref, req.GitEnv)
	if err != nil {
		return api.SourceAdded{}, denied(err)
	}
	found, err := src.Scan(ctx)
	if err != nil {
		return api.SourceAdded{}, denied(err)
	}
	if found == nil {
		found = []customproxy.Found{}
	}
	row, err := m.keepSource(src, req.GitEnv)
	if err != nil {
		return api.SourceAdded{}, err
	}
	return api.SourceAdded{Source: savedSource(row), Scan: api.CustomScan{Where: src.Where(), Services: found}}, nil
}

func (m *Manager) keepSource(src *customproxy.Source, gitEnv string) (store.CustomSource, error) {
	source, ref := src.Spec()
	return m.store.PutCustomSource(store.CustomSource{Source: source, Ref: ref, GitEnv: gitEnv})
}

// ForgetCustomSource stops keeping a source; what was installed from it
// stays, and updates from where it came from.
func (m *Manager) ForgetCustomSource(id int64) error {
	if err := m.customOn(); err != nil {
		return err
	}
	if err := m.store.DeleteCustomSource(id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return httpError{http.StatusNotFound, fmt.Errorf("no source %d is kept", id)}
		}
		return err
	}
	return nil
}

// denied makes a refusal a 400, which says why.
func denied(err error) error {
	var d *proxy.Denied
	if errors.As(err, &d) {
		return badRequest(err)
	}
	return err
}

// InstallCustom installs services from a source: the ones named, all of
// them, or the one it has.
func (m *Manager) InstallCustom(ctx context.Context, req api.CustomInstall) ([]api.CustomService, error) {
	if err := m.customOn(); err != nil {
		return nil, err
	}
	c := m.custom
	c.ops.Lock()
	defer c.ops.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	src, err := c.fetcher.Open(ctx, req.Source, req.Ref, req.GitEnv)
	if err != nil {
		return nil, denied(err)
	}
	found, err := src.Scan(ctx)
	if err != nil {
		return nil, denied(err)
	}
	var picked []customproxy.Found
	switch {
	case req.All:
		for _, f := range found {
			if f.Error == "" {
				picked = append(picked, f)
			}
		}
		if len(picked) == 0 {
			_, err := customproxy.Pick(src.Where(), found, "")
			return nil, denied(err)
		}
	case len(req.Names) > 0:
		for _, n := range req.Names {
			f, err := customproxy.Pick(src.Where(), found, n)
			if err != nil {
				return nil, denied(err)
			}
			picked = append(picked, f)
		}
	case len(found) == 1:
		picked = found
	case len(found) == 0:
		_, err := customproxy.Pick(src.Where(), found, "")
		return nil, denied(err)
	default:
		var names []string
		for _, f := range found {
			names = append(names, f.Name)
		}
		return nil, badRequest(fmt.Errorf("%s has %d services (%s): name the ones to install, or give --all", src.Where(), len(found), strings.Join(names, ", ")))
	}
	have, err := m.store.CustomServices()
	if err != nil {
		return nil, err
	}
	for _, f := range picked {
		if f.Error != "" {
			return nil, badRequest(errors.New(f.Error))
		}
		if slices.ContainsFunc(have, func(h store.CustomService) bool { return h.Name == f.Name }) {
			return nil, httpError{http.StatusConflict, fmt.Errorf("%s is installed already: `psps svc update %s` fetches it again from where it came from", f.Name, f.Name)}
		}
		if _, err := m.registry().Get(f.Name); err == nil {
			return nil, httpError{http.StatusConflict, fmt.Errorf("%s is the name of a service psps has already", f.Name)}
		}
	}
	// Every one is fetched and checked before any is kept.
	type got struct {
		pk customproxy.Package
		o  customproxy.Origin
	}
	var all []got
	for _, f := range picked {
		pk, o, err := src.Fetch(ctx, f.Where)
		if err != nil {
			return nil, denied(err)
		}
		if pk.Manifest.Name != f.Name {
			return nil, badRequest(fmt.Errorf("%s changed while it was read; try again", f.Where))
		}
		all = append(all, got{pk, o})
	}
	var out []api.CustomService
	for _, g := range all {
		if err := customproxy.Install(c.cfg.Dir, g.pk); err != nil {
			return out, err
		}
		b, _ := json.Marshal(g.o)
		row := store.CustomService{Name: g.pk.Manifest.Name, Origin: b}
		if err := m.store.PutCustomService(row); err != nil {
			return out, err
		}
		m.loadCustom(row)
		m.log.Printf("custom service %s installed from %s", row.Name, g.o)
		rows, _ := m.store.CustomServices()
		for _, r := range rows {
			if r.Name == row.Name {
				out = append(out, m.customView(r))
			}
		}
	}
	m.rebuildRegistry()
	// Installed from, it is kept, to install from again without typing it.
	if _, err := m.keepSource(src, req.GitEnv); err != nil {
		m.log.Printf("custom source %s not kept: %v", src.Where(), err)
	}
	return out, nil
}

// UpdateCustom fetches an installed service again from where it came
// from, checked, in place of what is kept; the isolations it is exposed
// to get its new usage.
func (m *Manager) UpdateCustom(ctx context.Context, name string, req api.CustomUpdate) (api.CustomService, error) {
	if err := m.customOn(); err != nil {
		return api.CustomService{}, err
	}
	c := m.custom
	c.ops.Lock()
	defer c.ops.Unlock()
	row, err := m.customRow(name)
	if err != nil {
		return api.CustomService{}, err
	}
	if n, err := m.liveRuns(name); err != nil {
		return api.CustomService{}, err
	} else if n > 0 {
		return api.CustomService{}, httpError{http.StatusConflict, fmt.Errorf("%s has %d run(s) going; update it once they end (psps svc runs --service %s)", name, n, name)}
	}
	var o customproxy.Origin
	json.Unmarshal(row.Origin, &o)
	dir := filepath.Join(c.cfg.Dir, name)
	if cur, err := customproxy.LoadDir(dir); err == nil && o.Digest != "" && cur.Digest != o.Digest && !req.Force {
		return api.CustomService{}, httpError{http.StatusConflict, fmt.Errorf("%s was changed in %s since it was installed; updating replaces that change: give --force to replace it", name, dir)}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	pk, no, err := c.fetcher.Refetch(ctx, o, req.Ref, req.GitEnv)
	if err != nil {
		return api.CustomService{}, denied(fmt.Errorf("%s was left as it was: %w", name, err))
	}
	if pk.Manifest.Name != name {
		return api.CustomService{}, badRequest(fmt.Errorf("%s was left as it was: its manifest is named %s there now", name, pk.Manifest.Name))
	}
	unchanged := pk.Digest == o.Digest && !req.Force
	if !unchanged || req.Force {
		if err := customproxy.Install(c.cfg.Dir, pk); err != nil {
			return api.CustomService{}, err
		}
	}
	b, _ := json.Marshal(no)
	row.Origin = b
	if err := m.store.PutCustomService(row); err != nil {
		return api.CustomService{}, err
	}
	m.loadCustom(row)
	m.rebuildRegistry()
	if !unchanged {
		m.log.Printf("custom service %s updated from %s", name, no)
		m.servicesChanged(ctx, m.exposingCustom(name)...)
	}
	row, _ = m.customRow(name)
	v := m.customView(row)
	v.Unchanged = unchanged
	return v, nil
}

// RemoveCustom uninstalls a service. One with envs is removed with them
// (their secrets and state too) only when forced.
func (m *Manager) RemoveCustom(ctx context.Context, name string, force bool) error {
	if err := m.customOn(); err != nil {
		return err
	}
	c := m.custom
	c.ops.Lock()
	defer c.ops.Unlock()
	if _, err := m.customRow(name); err != nil {
		return err
	}
	if n, err := m.liveRuns(name); err != nil {
		return err
	} else if n > 0 {
		return httpError{http.StatusConflict, fmt.Errorf("%s has %d run(s) going; remove it once they end (psps svc runs --service %s)", name, n, name)}
	}
	envs, err := m.store.Envs(name)
	if err != nil {
		return err
	}
	if len(envs) > 0 && !force {
		var names []string
		for _, e := range envs {
			names = append(names, e.Name)
		}
		return httpError{http.StatusConflict, fmt.Errorf("%s has envs %s; give --force to remove them with it, their secrets and state too", name, strings.Join(names, ", "))}
	}
	holders := m.exposingCustom(name)
	if err := m.store.DeleteCustomService(name); err != nil {
		return err
	}
	var problems []string
	for _, e := range envs {
		if m.creds != nil {
			if err := m.creds.Write(name, e.Name, nil); err != nil && !errors.Is(err, os.ErrNotExist) {
				problems = append(problems, fmt.Sprintf("the secret of %s: %v", e.Name, err))
			}
		}
	}
	os.RemoveAll(filepath.Join(c.cfg.State, name))
	if err := os.RemoveAll(filepath.Join(c.cfg.Dir, name)); err != nil {
		problems = append(problems, err.Error())
	}
	c.mu.Lock()
	delete(c.svcs, name)
	delete(c.broken, name)
	c.mu.Unlock()
	creds.Drop(name)
	m.rebuildRegistry()
	m.servicesChanged(ctx, holders...)
	m.log.Printf("custom service %s removed", name)
	if len(problems) > 0 {
		return fmt.Errorf("%s is removed, but %s", name, strings.Join(problems, "; "))
	}
	return nil
}

func (m *Manager) customRow(name string) (store.CustomService, error) {
	rows, err := m.store.CustomServices()
	if err != nil {
		return store.CustomService{}, err
	}
	for _, r := range rows {
		if r.Name == name {
			return r, nil
		}
	}
	return store.CustomService{}, httpError{http.StatusNotFound, fmt.Errorf("no custom service named %s (psps svc ls)", name)}
}

func (m *Manager) liveRuns(service string) (int, error) {
	runs, err := m.store.CustomRuns(store.RunFilter{Service: service, Running: true})
	return len(runs), err
}

// exposingCustom is the isolations service is turned on for, by ID.
func (m *Manager) exposingCustom(service string) []string {
	isos, err := m.store.Isolations()
	if err != nil {
		return nil
	}
	var out []string
	for _, iso := range isos {
		if _, err := m.store.Exposure(iso.ID, service); err == nil {
			out = append(out, iso.ID)
		}
	}
	return out
}

func (m *Manager) customStateDir(service, env string) string {
	return filepath.Join(m.custom.cfg.State, service, env)
}

// customEnvGone and customEnvRenamed keep an env's state folder with it.
func (m *Manager) customEnvGone(service, env string) {
	if m.isCustom(service) {
		os.RemoveAll(m.customStateDir(service, env))
	}
}

func (m *Manager) customEnvRenamed(service, env, to string) {
	if m.isCustom(service) {
		if _, err := os.Stat(m.customStateDir(service, env)); err == nil {
			os.Rename(m.customStateDir(service, env), m.customStateDir(service, to))
		}
	}
}

// --- running ------------------------------------------------------------------

// runCaller is who asks for a run: an agent, or the operator (no agent).
type runCaller struct {
	agent store.Agent
}

func (rc runCaller) iso() string { return rc.agent.IsolationID }

// StartCustomRun starts an action of service's for env, for caller, with
// input; a refusal says why and what would allow it.
func (m *Manager) startCustomRun(service, env, action string, caller runCaller, input []byte) (store.CustomRun, error) {
	if err := m.customOn(); err != nil {
		return store.CustomRun{}, err
	}
	c := m.custom
	svc, ok := m.customService(service)
	if !ok {
		return store.CustomRun{}, httpError{http.StatusNotFound, fmt.Errorf("svc: there is no service %s", service)}
	}
	man := svc.Manifest()
	a, ok := man.Action(action)
	if !ok {
		var names []string
		for _, x := range man.Actions {
			names = append(names, x.Name)
		}
		return store.CustomRun{}, httpError{http.StatusNotFound, fmt.Errorf("svc: %s has no action %s (it has: %s)", service, action, strings.Join(names, ", "))}
	}
	e, err := m.store.Env(service, env)
	if errors.Is(err, store.ErrNotFound) {
		return store.CustomRun{}, httpError{http.StatusNotFound, fmt.Errorf("svc: %s has no env %s", service, env)}
	}
	if err != nil {
		return store.CustomRun{}, err
	}
	if iso := caller.iso(); iso != "" {
		name := m.isoName(iso)
		v, err := m.viewFor(iso, svc)
		if err != nil {
			return store.CustomRun{}, err
		}
		switch {
		case !v.Enabled:
			return store.CustomRun{}, httpError{http.StatusForbidden, fmt.Errorf("svc: %s is not on for isolation %s; the operator turns it on with `psps iso expose %s %s ENV`", service, name, name, service)}
		case !slices.Contains(v.Exposure.Envs, env):
			return store.CustomRun{}, httpError{http.StatusForbidden, fmt.Errorf("svc: env %s of %s is not exposed to isolation %s (exposed: %s)", env, service, name, orNone(strings.Join(v.Exposure.Envs, ", ")))}
		case !slices.Contains(svc.Allowed(v), action):
			return store.CustomRun{}, httpError{http.StatusForbidden, fmt.Errorf("svc: action %s of %s is not allowed in isolation %s; only the operator allows it (`psps iso expose %s %s --actions ...`): ask them, and do not work around it", action, service, name, name, service)}
		}
	}
	secrets := map[string]string{}
	if names := man.SecretNames(); len(names) > 0 {
		if m.creds == nil {
			return store.CustomRun{}, errors.New("svc: no credentials store")
		}
		raw, err := m.creds.Read(service, env)
		if err != nil {
			var d *creds.Denied
			if errors.As(err, &d) {
				return store.CustomRun{}, httpError{http.StatusConflict, fmt.Errorf("svc: env %s of %s has no secret stored yet; the operator stores it with `psps env secret %s %s`", env, service, service, env)}
			}
			return store.CustomRun{}, err
		}
		for _, v := range man.Secrets {
			secrets[v.Env] = customproxy.Decode(raw[customproxy.SecretField(v.Env)])
		}
	}
	var cfg map[string]any
	json.Unmarshal(e.Config, &cfg)

	c.mu.Lock()
	live, err := m.store.CustomRuns(store.RunFilter{Running: true})
	if err != nil {
		c.mu.Unlock()
		return store.CustomRun{}, err
	}
	mine := 0
	for _, r := range live {
		if a.Lock != "" && r.Service == service && r.Env == env && r.Lock == a.Lock {
			c.mu.Unlock()
			wait := fmt.Sprintf("GET $PSPS_SVC_URL/runs/%d?wait=100", r.ID)
			if caller.iso() == "" {
				wait = fmt.Sprintf("psps svc log %d --wait 100", r.ID)
			}
			return store.CustomRun{}, httpError{http.StatusConflict, fmt.Errorf("svc: run %d (%s %s, %s, started %s ago) holds lock %s, which %s needs; wait for it with %s rather than asking again",
				r.ID, r.Action, r.Env, m.runWho(r), time.Since(r.StartedAt).Round(time.Second), a.Lock, action, wait)}
		}
		if r.Isolation == caller.iso() {
			mine++
		}
	}
	if len(live) >= runsAtOnce || (caller.iso() != "" && mine >= runsPerIsolation) {
		c.mu.Unlock()
		return store.CustomRun{}, httpError{http.StatusTooManyRequests, fmt.Errorf("svc: %d runs are going already; wait for one to end", len(live))}
	}
	run, err := m.store.AddCustomRun(store.CustomRun{Service: service, Env: env, Action: action, Lock: a.Lock, Isolation: caller.iso(),
		Agent: caller.agent.ID, Digest: svc.Pkg.Digest, Limit: a.Limit()})
	if err != nil {
		c.mu.Unlock()
		return run, err
	}
	c.ended[run.ID] = make(chan struct{})
	c.mu.Unlock()

	dir := m.runDir(run.ID)
	if err := m.spawnRun(svc, a, run, dir, cfg, secrets, caller, input); err != nil {
		m.log.Printf("custom run %d (%s %s %s): not started: %v", run.ID, service, env, action, err)
		m.endRun(run.ID, store.RunFailed, nil, "psps could not start it: "+err.Error())
		run, _ = m.store.CustomRun(run.ID)
		return run, nil
	}
	m.log.Printf("custom run %d: %s %s %s for %s", run.ID, service, env, action, m.runWho(run))
	go m.followRun(run.ID)
	return run, nil
}

func (m *Manager) runDir(id int64) string {
	return filepath.Join(m.custom.cfg.Runs, strconv.FormatInt(id, 10))
}

// runWho says who asked for a run.
func (m *Manager) runWho(r store.CustomRun) string {
	if r.Agent == "" {
		return "the operator"
	}
	who := r.Agent
	if a, err := m.store.Agent(r.Agent); err == nil {
		who = shownID(a)
	}
	return "agent " + who + " of " + m.isoName(r.Isolation)
}

// spawnRun readies the run's folder and starts its supervisor, in a
// session of its own, holding the folder's lock from before it starts.
func (m *Manager) spawnRun(svc *customproxy.Service, a customproxy.Action, run store.CustomRun, dir string, cfg map[string]any, secrets map[string]string, caller runCaller, input []byte) error {
	c := m.custom
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, customproxy.InputFile), input, 0o600); err != nil {
		return err
	}
	state := m.customStateDir(run.Service, run.Env)
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	who := os.Getenv("USER")
	if u, err := user.Current(); err == nil {
		who = u.Username
	}
	callerKind, callerIso, callerAgent := "operator", "", ""
	if caller.agent.ID != "" {
		callerKind, callerIso, callerAgent = "agent", m.isoName(caller.iso()), shownID(caller.agent)
	}
	secretDir := filepath.Join(dir, customproxy.SecretsDir)
	env := []string{"PATH=" + runPATH, "HOME=" + home, "USER=" + who, "LOGNAME=" + who, "LANG=en_US.UTF-8",
		"TMPDIR=" + filepath.Join(dir, customproxy.TmpDir) + "/",
		"PSPS_SERVICE=" + run.Service, "PSPS_ENV=" + run.Env, "PSPS_ACTION=" + run.Action, "PSPS_RUN=" + strconv.FormatInt(run.ID, 10),
		"PSPS_STATE_DIR=" + state, "PSPS_CALLER=" + callerKind, "PSPS_CALLER_ISOLATION=" + callerIso, "PSPS_CALLER_AGENT=" + callerAgent}
	files := map[string]string{}
	add := func(v customproxy.Var, val string) {
		if v.File {
			files[v.Env] = val
			env = append(env, v.Env+"="+filepath.Join(secretDir, v.Env))
			return
		}
		env = append(env, v.Env+"="+val)
	}
	man := svc.Manifest()
	for _, v := range man.Settings {
		s, _ := cfg[v.Env].(string)
		add(v, s)
	}
	var values []string
	for _, v := range man.Secrets {
		add(v, secrets[v.Env])
		values = append(values, secrets[v.Env])
	}
	argv := slices.Clone(man.Run.Command)
	if strings.Contains(argv[0], "/") && !filepath.IsAbs(argv[0]) {
		argv[0] = filepath.Join(svc.Dir, filepath.FromSlash(strings.TrimPrefix(argv[0], "./")))
	}
	argv = append(argv, run.Action)
	spec := customproxy.Spec{ID: run.ID, Dir: dir, Pkg: svc.Dir, Argv: argv, Env: env, Files: files, Timeout: a.Limit(),
		MaxOutput: a.OutputLimit(), Redact: customproxy.RedactValues(values)}
	if !c.cfg.NoSandbox {
		if _, err := os.Stat(customproxy.SandboxExec); err != nil {
			return fmt.Errorf("%s is not there, and a script is not run without it", customproxy.SandboxExec)
		}
		spec.Profile = customproxy.Profile(c.cfg.Deny, []string{svc.Dir, secretDir}, []string{state, filepath.Join(dir, customproxy.TmpDir)})
	}
	b, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, customproxy.LockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("its folder is locked: %w", err)
	}
	logf, err := os.OpenFile(filepath.Join(dir, "supervisor.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd := exec.Command(c.cfg.Supervisor[0], c.cfg.Supervisor[1:]...)
	cmd.Env = append([]string{"PATH=" + runPATH, "HOME=" + home}, c.cfg.SupervisorEnv...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(b), logf, logf
	cmd.ExtraFiles = []*os.File{lock}
	// A session of its own: launchd ends the daemon's process group with
	// the daemon, and this is not in it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// follow follows a run a daemon from before started.
func (m *Manager) follow(id int64) {
	c := m.custom
	c.mu.Lock()
	if _, ok := c.ended[id]; !ok {
		c.ended[id] = make(chan struct{})
	}
	c.mu.Unlock()
	go m.followRun(id)
}

// followRun waits for a run to end: its result, or its supervisor found
// gone without one.
func (m *Manager) followRun(id int64) {
	dir := m.runDir(id)
	start := time.Now()
	held := start
	for {
		if res, ok := customproxy.ReadResult(dir); ok {
			m.finishRun(id, res)
			return
		}
		if time.Since(held) >= followHeld {
			held = time.Now()
			if !customproxy.Held(dir) {
				if res, ok := customproxy.ReadResult(dir); ok {
					m.finishRun(id, res)
					return
				}
				m.endRun(id, store.RunLost, nil, "its supervisor ended without saying how it ended (did the Mac restart?), so what it did is not known")
				return
			}
		}
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(followEvery(time.Since(start))):
		}
	}
}

func (m *Manager) finishRun(id int64, res customproxy.Result) {
	status, why := store.RunDone, res.Error
	exit := &res.Exit
	switch {
	case res.Error != "":
		status, exit = store.RunFailed, nil
	case res.Cancelled:
		status = store.RunCancelled
	case res.TimedOut:
		status = store.RunTimeout
		if r, err := m.store.CustomRun(id); err == nil {
			why = fmt.Sprintf("it ran past its timeout of %s and was stopped", r.Limit)
		}
	case res.Exit != 0:
		status = store.RunFailed
	}
	m.endRun(id, status, exit, why)
}

func (m *Manager) endRun(id int64, status string, exit *int, why string) {
	dir := m.runDir(id)
	// A supervisor that was killed leaves them; they go now.
	os.RemoveAll(filepath.Join(dir, customproxy.SecretsDir))
	os.RemoveAll(filepath.Join(dir, customproxy.TmpDir))
	if err := m.store.EndCustomRun(id, status, exit, why, time.Now().UTC()); err != nil && !errors.Is(err, store.ErrConflict) {
		m.log.Printf("custom run %d: %v", id, err)
	}
	m.log.Printf("custom run %d: %s", id, status)
	c := m.custom
	c.mu.Lock()
	if ch, ok := c.ended[id]; ok {
		close(ch)
		delete(c.ended, id)
	}
	c.mu.Unlock()
	m.pokeChanges()
}

// waitRun waits up to wait for run id to end, and says how it is.
func (m *Manager) waitRun(ctx context.Context, id int64, wait time.Duration) (store.CustomRun, error) {
	c := m.custom
	c.mu.Lock()
	ch := c.ended[id]
	c.mu.Unlock()
	if ch != nil && wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-ch:
		case <-t.C:
		case <-ctx.Done():
		case <-m.ctx.Done():
		}
	}
	return m.store.CustomRun(id)
}

// runAnswer is a run as its caller sees it, with what it printed: its
// secrets are taken out already once it has ended, and now while it runs.
func (m *Manager) runAnswer(r store.CustomRun, forAgent bool) api.CustomRun {
	v := m.runHead(r, forAgent)
	dir := m.runDir(r.ID)
	var redact []string
	if r.Status == store.RunRunning {
		redact = m.runSecrets(r.Service, r.Env)
	}
	for _, f := range []struct {
		name string
		to   *string
	}{{customproxy.StdoutFile, &v.Stdout}, {customproxy.StderrFile, &v.Stderr}} {
		b, err := os.ReadFile(filepath.Join(dir, f.name))
		if err == nil {
			*f.to = strings.ToValidUTF8(string(customproxy.Redact(b, redact)), "\uFFFD")
		}
	}
	if res, ok := customproxy.ReadResult(dir); ok {
		v.StdoutCut, v.StderrCut = res.OutCut, res.ErrCut
	}
	where := `"$PSPS_SVC_URL/runs/` + strconv.FormatInt(r.ID, 10)
	switch r.Status {
	case store.RunRunning:
		if forAgent {
			v.Note = fmt.Sprintf(`still running; wait for it with curl -sS %s?wait=100", again as often as it takes, and do not ask for it again`, where)
		} else {
			v.Note = fmt.Sprintf("still running; psps svc log %d --wait 100 waits for it", r.ID)
		}
	case store.RunLost:
		v.Note = "what this run did is not known: check before running it again"
	}
	if v.StdoutCut+v.StderrCut > 0 {
		v.Note = strings.TrimSpace(v.Note + fmt.Sprintf(" (the output was cut at the action's max_output: %d bytes of stdout and %d of stderr were left out)", v.StdoutCut, v.StderrCut))
	}
	return v
}

// runHead is a run without what it printed, as a list shows it.
func (m *Manager) runHead(r store.CustomRun, forAgent bool) api.CustomRun {
	v := api.CustomRun{Run: r.ID, Service: r.Service, Env: r.Env, Action: r.Action, State: r.Status, ExitCode: r.Exit, Error: r.Error,
		StartedAt: r.StartedAt, EndedAt: r.EndedAt}
	if !forAgent && r.Isolation != "" {
		v.Isolation = m.isoName(r.Isolation)
		v.Agent = r.Agent
		if a, err := m.store.Agent(r.Agent); err == nil {
			v.Agent = shownID(a)
		}
	}
	return v
}

// runSecrets are an env's secrets, to take out of what a run prints.
func (m *Manager) runSecrets(service, env string) []string {
	svc, ok := m.customService(service)
	if !ok || m.creds == nil || len(svc.Manifest().Secrets) == 0 {
		return nil
	}
	raw, err := m.creds.Read(service, env)
	if err != nil {
		return nil
	}
	var values []string
	for _, n := range svc.Manifest().SecretNames() {
		values = append(values, customproxy.Decode(raw[n]))
	}
	return customproxy.RedactValues(values)
}

// RunCustomAs runs an action for the operator.
func (m *Manager) RunCustomAs(ctx context.Context, service string, req api.CustomRunRequest) (api.CustomRun, error) {
	input, err := runInput(req.Input)
	if err != nil {
		return api.CustomRun{}, err
	}
	run, err := m.startCustomRun(service, req.Env, req.Action, runCaller{}, input)
	if err != nil {
		return api.CustomRun{}, err
	}
	run, err = m.waitRun(ctx, run.ID, waitFor(req.Wait))
	return m.runAnswer(run, false), err
}

// CustomRunOf is a run, waited for up to wait seconds.
func (m *Manager) CustomRunOf(ctx context.Context, id int64, wait int) (api.CustomRun, error) {
	if err := m.customOn(); err != nil {
		return api.CustomRun{}, err
	}
	run, err := m.store.CustomRun(id)
	if err != nil {
		return api.CustomRun{}, err
	}
	if wait > 0 {
		if run, err = m.waitRun(ctx, id, waitFor(wait)); err != nil {
			return api.CustomRun{}, err
		}
	}
	return m.runAnswer(run, false), nil
}

// CustomRuns lists runs, newest first, without their output.
func (m *Manager) CustomRuns(service, isoName string, limit int) ([]api.CustomRun, error) {
	if err := m.customOn(); err != nil {
		return nil, err
	}
	f := store.RunFilter{Service: service, Limit: limit}
	if isoName != "" {
		iso, err := m.isolationNamed(isoName)
		if err != nil {
			return nil, err
		}
		f.Isolation = iso.ID
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 50
	}
	runs, err := m.store.CustomRuns(f)
	if err != nil {
		return nil, err
	}
	out := []api.CustomRun{}
	for _, r := range runs {
		out = append(out, m.runHead(r, false))
	}
	return out, nil
}

// CancelCustomRun asks a run's supervisor to stop it: TERM, then KILL
// after customproxy.Grace.
func (m *Manager) CancelCustomRun(id int64) (api.CustomRun, error) {
	if err := m.customOn(); err != nil {
		return api.CustomRun{}, err
	}
	run, err := m.store.CustomRun(id)
	if err != nil {
		return api.CustomRun{}, err
	}
	if run.Status != store.RunRunning {
		return m.runAnswer(run, false), httpError{http.StatusConflict, fmt.Errorf("run %d has ended (%s)", id, run.Status)}
	}
	if err := os.WriteFile(filepath.Join(m.runDir(id), customproxy.CancelFile), nil, 0o600); err != nil {
		return api.CustomRun{}, err
	}
	m.log.Printf("custom run %d: cancel asked", id)
	return m.runAnswer(run, false), nil
}

// CheckCustom runs a service's check action as the operator, for `psps
// env check`.
func (m *Manager) checkCustom(ctx context.Context, svc *customproxy.Service, env string) (api.Check, error) {
	if _, ok := svc.Manifest().Action("check"); !ok {
		return api.Check{Error: fmt.Sprintf("%s has no action named check, which is what psps env check runs", svc.Name())}, nil
	}
	v, err := m.RunCustomAs(ctx, svc.Name(), api.CustomRunRequest{Env: env, Action: "check", Wait: int(runWait / time.Second)})
	if err != nil {
		return api.Check{}, err
	}
	c := api.Check{Output: strings.TrimSpace(v.Stdout + "\n" + v.Stderr)}
	switch v.State {
	case store.RunDone:
	case store.RunRunning:
		c.Error = fmt.Sprintf("check is still running (run %d)", v.Run)
	default:
		c.Error = fmt.Sprintf("check ended %s", v.State)
		if v.ExitCode != nil {
			c.Error += fmt.Sprintf(" (exit %d)", *v.ExitCode)
		}
		if v.Error != "" {
			c.Error += ": " + v.Error
		}
	}
	return c, nil
}

func runInput(raw json.RawMessage) ([]byte, error) {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 {
		return []byte("{}"), nil
	}
	if len(b) > runInputMax {
		return nil, httpError{http.StatusRequestEntityTooLarge, fmt.Errorf("svc: an action's input is at most %d KiB of JSON", runInputMax>>10)}
	}
	if !json.Valid(b) {
		return nil, badRequest(errors.New(`svc: an action's input is JSON, as {"lines": 200}`))
	}
	return append(b, '\n'), nil
}

func waitFor(seconds int) time.Duration {
	switch {
	case seconds <= 0:
		return runWait
	case time.Duration(seconds)*time.Second > runWaitMax:
		return runWaitMax
	}
	return time.Duration(seconds) * time.Second
}

// RunCustom prunes old runs, hourly.
func (m *Manager) RunCustom() {
	if m.custom == nil {
		return
	}
	for {
		ids, err := m.store.PruneCustomRuns(time.Now().Add(-runKeep))
		if err != nil {
			m.log.Printf("custom runs: %v", err)
		}
		for _, id := range ids {
			os.RemoveAll(m.runDir(id))
		}
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(time.Hour):
		}
	}
}

// --- what agents ask, through their isolation's tunnel ------------------------

// customAgent is the live agent of isolation iso whose address carries tok.
func (m *Manager) customAgent(iso, tok string) (store.Agent, error) {
	if m.custom == nil {
		return store.Agent{}, httpError{http.StatusServiceUnavailable, errors.New("svc: this psps has no custom services")}
	}
	a, err := m.store.AgentByMailToken(tok)
	if err != nil || a.IsolationID != iso || a.ArchivedAt != nil {
		name := m.isoName(iso)
		return store.Agent{}, httpError{http.StatusForbidden, fmt.Errorf("svc: this is not the address of an agent in isolation %s; use $PSPS_SVC_URL as your process was started with it", name)}
	}
	return a, nil
}

// svcListing is a service as an agent's listing shows it.
type svcListing struct {
	Name    string      `json:"name"`
	Summary string      `json:"summary"`
	Envs    []string    `json:"envs"`
	Default string      `json:"default_env,omitempty"`
	Actions []svcAction `json:"actions"`
}

type svcAction struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Help    string `json:"help,omitempty"`
	Allowed bool   `json:"allowed"`
	Timeout string `json:"timeout"`
}

// customRoutes adds the custom services to isolation iso's mail port.
// Nothing it logs carries a path: the path carries the agent's token.
func (m *Manager) customRoutes(mux *http.ServeMux, iso string) {
	mux.HandleFunc("GET /a/{token}/svc", func(w http.ResponseWriter, r *http.Request) {
		if _, err := m.customAgent(iso, r.PathValue("token")); err != nil {
			reply(w, nil, err)
			return
		}
		out := []svcListing{}
		for _, s := range m.customServices() {
			svc := s.(*customproxy.Service)
			v, err := m.viewFor(iso, svc)
			if err != nil || !v.Enabled {
				continue
			}
			l := svcListing{Name: svc.Name(), Summary: svc.Summary(), Envs: []string{}, Default: v.Exposure.Default}
			for _, n := range v.Exposure.Envs {
				if _, ok := v.Envs[n]; ok {
					l.Envs = append(l.Envs, n)
				}
			}
			allowed := svc.Allowed(v)
			for _, a := range svc.Manifest().Actions {
				l.Actions = append(l.Actions, svcAction{Name: a.Name, Kind: a.Kind, Help: a.Help, Allowed: slices.Contains(allowed, a.Name), Timeout: a.Limit().String()})
			}
			out = append(out, l)
		}
		reply(w, out, nil)
	})
	mux.HandleFunc("POST /a/{token}/svc/{service}/{env}/{action}", func(w http.ResponseWriter, r *http.Request) {
		a, err := m.customAgent(iso, r.PathValue("token"))
		if err != nil {
			reply(w, nil, err)
			return
		}
		body, err := readLimited(r, runInputMax)
		if err != nil {
			reply(w, nil, err)
			return
		}
		input, err := runInput(body)
		if err != nil {
			reply(w, nil, err)
			return
		}
		run, err := m.startCustomRun(r.PathValue("service"), r.PathValue("env"), r.PathValue("action"), runCaller{agent: a}, input)
		if err != nil {
			reply(w, nil, err)
			return
		}
		wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
		run, err = m.waitRun(r.Context(), run.ID, waitFor(wait))
		m.replyRun(w, run, err)
	})
	// An action is run by POST, even one that takes no input: a GET is
	// told so, rather than that nothing is there.
	mux.HandleFunc("GET /a/{token}/svc/{service}/{env}/{action}", func(w http.ResponseWriter, r *http.Request) {
		if _, err := m.customAgent(iso, r.PathValue("token")); err != nil {
			reply(w, nil, err)
			return
		}
		w.Header().Set("Allow", "POST")
		reply(w, nil, httpError{http.StatusMethodNotAllowed, fmt.Errorf(`an action is run by POST, with its input as JSON ({} for none): curl -sS "$PSPS_SVC_URL/%s/%s/%s" --json '{}'`,
			r.PathValue("service"), r.PathValue("env"), r.PathValue("action"))})
	})
	mux.HandleFunc("GET /a/{token}/svc/runs", func(w http.ResponseWriter, r *http.Request) {
		if _, err := m.customAgent(iso, r.PathValue("token")); err != nil {
			reply(w, nil, err)
			return
		}
		runs, err := m.store.CustomRuns(store.RunFilter{Isolation: iso, Limit: 20})
		out := []api.CustomRun{}
		for _, run := range runs {
			out = append(out, m.runHead(run, true))
		}
		reply(w, out, err)
	})
	mux.HandleFunc("GET /a/{token}/svc/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		run, err := m.agentRun(iso, r)
		if err != nil {
			reply(w, nil, err)
			return
		}
		wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
		if wait > 0 {
			run, err = m.waitRun(r.Context(), run.ID, waitFor(wait))
		}
		m.replyRun(w, run, err)
	})
	mux.HandleFunc("DELETE /a/{token}/svc/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		run, err := m.agentRun(iso, r)
		if err != nil {
			reply(w, nil, err)
			return
		}
		v, err := m.CancelCustomRun(run.ID)
		if err == nil {
			v.Note = "asked to stop: its script is sent TERM, and KILL 10s later"
		}
		reply(w, v, err)
	})
}

// agentRun is the run a request names, if it is one of the asking
// isolation's.
func (m *Manager) agentRun(iso string, r *http.Request) (store.CustomRun, error) {
	if _, err := m.customAgent(iso, r.PathValue("token")); err != nil {
		return store.CustomRun{}, err
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return store.CustomRun{}, badRequest(fmt.Errorf("svc: %q is not a run number", r.PathValue("id")))
	}
	run, err := m.store.CustomRun(id)
	if err != nil || run.Isolation != iso {
		return store.CustomRun{}, httpError{http.StatusNotFound, fmt.Errorf("svc: no run %d of this isolation's", id)}
	}
	return run, nil
}

// replyRun answers with a run: 200 once it has ended, whatever its script
// said, 202 while it runs.
func (m *Manager) replyRun(w http.ResponseWriter, run store.CustomRun, err error) {
	if err != nil {
		reply(w, nil, err)
		return
	}
	v := m.runAnswer(run, true)
	w.Header().Set("Content-Type", "application/json")
	if run.Status == store.RunRunning {
		w.WriteHeader(http.StatusAccepted)
	}
	json.NewEncoder(w).Encode(v)
}

func readLimited(r *http.Request, max int64) ([]byte, error) {
	var buf bytes.Buffer
	n, err := buf.ReadFrom(http.MaxBytesReader(nil, r.Body, max+1))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) || n > max {
			return nil, httpError{http.StatusRequestEntityTooLarge, fmt.Errorf("svc: an action's input is at most %d KiB of JSON", max>>10)}
		}
		return nil, badRequest(errors.New("svc: the body could not be read"))
	}
	return buf.Bytes(), nil
}

// SupervisorCommand is the psps command that supervises a run
// (customproxy.Supervise), the run folder's lock its fd 3.
const SupervisorCommand = "__svc-run"
