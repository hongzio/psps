package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/event"
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/proxy/mailproxy"
	"github.com/hongzio/psps/internal/store"
)

type fakeBackend struct {
	mu       sync.Mutex
	agents   []api.Agent
	isos     []api.Isolation
	events   map[string][]event.Event
	sent     []string
	approved []string
	answers  []map[string]string
	created  []api.CreateAgent
	options  []driver.Options

	services  []api.Service
	envs      []api.Env
	exposures []api.Exposure
	patches   []string
	secrets   []string
	redirects []string
	finished  []string
	exposed   []string

	// The agent CLIs: claude not logged in, codex logged in; every call
	// to them, in order.
	clis     []api.CLI
	cliLogin api.CLILogin
	cliCalls []string
	accounts []api.Account
	// choiceAsks are the lookups asked for, as "field token=… set=…".
	choiceAsks []string
	// updates are the isolation settings sent, as "name name=… cpus=… memory=…".
	updates []string
	// isosMade are the isolations asked for.
	isosMade []api.CreateIsolation
	// deleted are the agents deleted, as "id purge=…".
	deleted []string
	// taskOut is what TaskOutput answers, by "task file"; taskReads the
	// reads asked for, as "agent task file=… from=…".
	taskOut   map[string]api.TaskOutput
	taskReads []string
	// renamed are the agents renamed, as "id name" or "id id=handle".
	renamed []string
	// restored are the agents restored.
	restored []string
	// teams are what was done to teams, as "id team=…", "rename T name"
	// or "delete T", and to their leads, as "lead T {json}", "clear T" or
	// "eval T"; run is what TeamRun answers.
	teams []string
	run   api.TeamRun
}

func (f *fakeBackend) Agents(context.Context) ([]api.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]api.Agent(nil), f.agents...), nil
}
func (f *fakeBackend) Isolations(context.Context) ([]api.Isolation, error) { return f.isos, nil }

func (f *fakeBackend) TaskOutput(_ context.Context, id, task, file string, from int64) (api.TaskOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.taskReads = append(f.taskReads, fmt.Sprintf("%s %s file=%s from=%d", id, task, file, from))
	if out, ok := f.taskOut[task+" "+file]; ok {
		return out, nil
	}
	return api.TaskOutput{}, errors.New("no such task")
}

// Dirs is an isolation whose home holds work/ and workspace/.
func (f *fakeBackend) Dirs(_ context.Context, _, typed string) (api.Dirs, error) {
	var ds []string
	for _, d := range []string{"/home/agent/work/", "/home/agent/workspace/"} {
		if q := strings.TrimPrefix(typed, "~/"); typed == "" || strings.HasPrefix(d, "/home/agent/"+q) {
			ds = append(ds, d)
		}
	}
	return api.Dirs{Parent: "/home/agent/", Dirs: ds, Home: "/home/agent"}, nil
}

// Models are claude's two in any isolation; codex has said none.
func (f *fakeBackend) Models(_ context.Context, _ string, kind driver.Kind) (api.Models, error) {
	if kind != driver.Claude {
		return api.Models{Models: []driver.Choice{}}, nil
	}
	return api.Models{Models: []driver.Choice{
		{Value: "opus", Description: "Opus 5.5 · most capable"},
		{Value: "sonnet", Description: "Sonnet 5.5 · fast"},
	}}, nil
}

func (f *fakeBackend) CreateAgent(_ context.Context, req api.CreateAgent) (api.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, req)
	a := api.Agent{Agent: store.Agent{ID: "new1", Handle: req.Handle, Name: req.Name, Kind: req.Kind, CreatedAt: time.Now()}, Isolation: req.Isolation}
	f.agents = append(f.agents, a)
	return a, nil
}
func (f *fakeBackend) Send(_ context.Context, id, text string) (api.Sent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, id+":"+text)
	return api.Sent{}, nil
}
func (f *fakeBackend) Approve(_ context.Context, id, ap string, d driver.Decision, answers map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.approved = append(f.approved, id+":"+ap+":"+string(d))
	f.answers = append(f.answers, answers)
	return nil
}
func (f *fakeBackend) Interrupt(context.Context, string) error { return nil }
func (f *fakeBackend) SetOptions(_ context.Context, _ string, o driver.Options) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.options = append(f.options, o)
	return nil
}
func (f *fakeBackend) Archive(context.Context, string) error { return nil }
func (f *fakeBackend) Fork(_ context.Context, id string) (api.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := api.Agent{}
	a.ID, a.Handle, a.Name = "ffff", id+"-x1y2", "forked"
	f.agents = append(f.agents, a)
	return a, nil
}
func (f *fakeBackend) Restore(_ context.Context, id string) (api.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restored = append(f.restored, id)
	return api.Agent{}, nil
}
func (f *fakeBackend) UpdateAgent(_ context.Context, id string, req api.UpdateAgent) (api.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, a := range f.agents {
		if a.ID != id {
			continue
		}
		if req.Name != nil {
			f.renamed = append(f.renamed, id+" "+*req.Name)
			f.agents[i].Name = *req.Name
		}
		if req.Handle != nil {
			f.renamed = append(f.renamed, id+" id="+*req.Handle)
			f.agents[i].Handle = *req.Handle
		}
		if req.Team != nil {
			f.teams = append(f.teams, id+" team="+*req.Team)
			f.agents[i].Team, f.agents[i].TeamID = *req.Team, ""
			if *req.Team != "" {
				f.agents[i].TeamID = "t-" + *req.Team
			}
		}
		return f.agents[i], nil
	}
	return api.Agent{}, store.ErrNotFound
}
func (f *fakeBackend) DeleteAgent(_ context.Context, id string, purge bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, fmt.Sprintf("%s purge=%v", id, purge))
	var keep []api.Agent
	for _, a := range f.agents {
		if a.ID != id {
			keep = append(keep, a)
		}
	}
	f.agents = keep
	return nil
}
func (f *fakeBackend) RenameTeam(_ context.Context, team, name string) (store.Team, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.teams = append(f.teams, "rename "+team+" "+name)
	for i, a := range f.agents {
		if a.TeamID == team {
			f.agents[i].Team = name
		}
	}
	return store.Team{ID: team, Name: name}, nil
}
func (f *fakeBackend) TeamRun(context.Context, string) (api.TeamRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.run, nil
}
func (f *fakeBackend) SetLead(_ context.Context, team string, req api.PutLead) (api.TeamRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := json.Marshal(req)
	f.teams = append(f.teams, "lead "+team+" "+string(b))
	return api.TeamRun{Lead: req.Agent}, nil
}
func (f *fakeBackend) ClearLead(_ context.Context, team string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.teams = append(f.teams, "clear "+team)
	return nil
}
func (f *fakeBackend) EvalTeam(_ context.Context, team string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.teams = append(f.teams, "eval "+team)
	return nil
}
func (f *fakeBackend) DeleteTeam(_ context.Context, team string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.teams = append(f.teams, "delete "+team)
	for i, a := range f.agents {
		if a.TeamID == team {
			f.agents[i].Team, f.agents[i].TeamID = "", ""
		}
	}
	return nil
}
func (f *fakeBackend) Follow(ctx context.Context, id string, after int64, fn func(event.Event) error) error {
	f.mu.Lock()
	evs := f.events[id]
	f.mu.Unlock()
	for _, e := range evs {
		if e.ID > after {
			fn(e)
		}
	}
	<-ctx.Done()
	return ctx.Err()
}
func (f *fakeBackend) CreateIsolation(_ context.Context, req api.CreateIsolation) (api.Isolation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.isosMade = append(f.isosMade, req)
	return api.Isolation{}, nil
}
func (f *fakeBackend) UpdateIsolation(_ context.Context, name string, req api.UpdateIsolation) (api.Isolation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := name
	if req.Name != "" {
		u += " name=" + req.Name
	}
	if req.CPUs != nil {
		u += fmt.Sprintf(" cpus=%d", *req.CPUs)
	}
	if req.Memory != nil {
		u += " memory=" + *req.Memory
	}
	f.updates = append(f.updates, u)
	isos := append([]api.Isolation(nil), f.isos...)
	for i := range isos {
		if isos[i].Name == name && req.Name != "" {
			isos[i].Name = req.Name
		}
	}
	f.isos = isos
	return api.Isolation{}, nil
}
func (f *fakeBackend) UpgradeIsolation(context.Context, string) (api.Isolation, error) {
	return api.Isolation{}, nil
}
func (f *fakeBackend) DeleteIsolation(context.Context, string, bool) error { return nil }
func (f *fakeBackend) SetEnv(_ context.Context, iso string, set api.SetEnv) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k, v := range set {
		if v == nil {
			f.cliCalls = append(f.cliCalls, "env "+iso+" "+k+" removed")
		} else {
			f.cliCalls = append(f.cliCalls, "env "+iso+" "+k+"="+*v)
		}
	}
	return nil
}
func (f *fakeBackend) Verify(_ context.Context, name string) (api.Verify, error) {
	return api.Verify{Isolation: name, Checks: []api.VerifyCheck{
		{Check: "Mac unreachable at 192.168.1.5", OK: true, Severity: api.SevIsolation, Got: "blocked"},
		{Check: "slack refuses a wrong workspace token", Severity: api.SevIsolation, Got: "200", Detail: "the proxy answered with something other than its refusal"},
		{Check: "slack env work answers from the Mac", Severity: api.SevConfig, Got: "refused", Detail: "no [slack work] section"},
	}}, nil
}

func (f *fakeBackend) Services(context.Context) ([]api.Service, error) { return f.services, nil }
func (f *fakeBackend) Envs(context.Context, string) ([]api.Env, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]api.Env(nil), f.envs...), nil
}
func (f *fakeBackend) AddEnv(_ context.Context, svc, name string, p proxy.Patch) (api.Env, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patches = append(f.patches, "add "+svc+"/"+name+" "+patchString(p))
	cfg, _ := json.Marshal(p.Set)
	e := api.Env{Env: store.Env{Service: svc, Name: name, Config: cfg}, MissingSecrets: []string{"password"}}
	f.envs = append(f.envs, e)
	return e, nil
}
func (f *fakeBackend) EditEnv(_ context.Context, svc, name string, p proxy.Patch) (api.Env, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patches = append(f.patches, "edit "+svc+"/"+name+" "+patchString(p))
	return api.Env{Env: store.Env{Service: svc, Name: name}}, nil
}
func (f *fakeBackend) DeleteEnv(_ context.Context, svc, name string, force bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patches = append(f.patches, fmt.Sprintf("delete %s/%s force=%v", svc, name, force))
	return nil
}
func (f *fakeBackend) SetSecret(_ context.Context, svc, name string, v map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.secrets = append(f.secrets, fmt.Sprintf("%s/%s %v", svc, name, v))
	return nil
}
func (f *fakeBackend) CheckEnv(context.Context, string, string) (api.Check, error) {
	return api.Check{Output: "server     db:5432, PostgreSQL 16\n"}, nil
}
func (f *fakeBackend) StartLogin(_ context.Context, svc, name, redirect string) (api.Login, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.redirects = append(f.redirects, redirect)
	return api.Login{ID: "l1", URL: "https://login.example/authorize?state=s1", Redirect: redirect, Expires: time.Now().Add(time.Minute)}, nil
}
func (f *fakeBackend) FinishLogin(_ context.Context, svc, name, id, cb string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.finished = append(f.finished, svc+"/"+name+" "+id+" "+cb)
	return nil
}
func (f *fakeBackend) Exposures(context.Context, string) ([]api.Exposure, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]api.Exposure(nil), f.exposures...), nil
}
func (f *fakeBackend) Expose(_ context.Context, iso, svc string, req api.Expose) (api.Exposure, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exposed = append(f.exposed, fmt.Sprintf("%s %s envs=%v default=%q settings=%s", iso, svc, req.Envs, req.Default, patchString(req.Settings)))
	return api.Exposure{Service: svc, Enabled: true, Exposure: store.Exposure{IsolationID: iso, Service: svc, Envs: req.Envs, Default: req.Default}}, nil
}
func (f *fakeBackend) Unexpose(_ context.Context, iso, svc string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exposed = append(f.exposed, "off "+iso+" "+svc)
	return nil
}

func (f *fakeBackend) CLIs(_ context.Context, iso string) ([]api.CLI, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.clis == nil {
		f.clis = []api.CLI{{Tool: driver.Claude, Version: "2.1.311"}, {Tool: driver.Codex, Version: "0.164.0", LoggedIn: true, Method: "ChatGPT"}}
	}
	return append([]api.CLI(nil), f.clis...), nil
}
func (f *fakeBackend) StartCLILogin(_ context.Context, iso, tool string) (api.CLILogin, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cliCalls = append(f.cliCalls, "start "+iso+" "+tool)
	f.cliLogin = api.CLILogin{Tool: driver.Kind(tool), State: api.CLILoginOpen, URL: "https://claude.com/cai/oauth/authorize?state=abc",
		NeedsCode: true, Expires: time.Now().Add(15 * time.Minute)}
	if tool == "codex" {
		f.cliLogin.URL, f.cliLogin.Code, f.cliLogin.NeedsCode = "https://auth.openai.com/codex/device", "LK6M-R8WQK", false
	}
	return f.cliLogin, nil
}
func (f *fakeBackend) CLILogin(context.Context, string, string) (api.CLILogin, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cliLogin, nil
}
func (f *fakeBackend) SendCLICode(_ context.Context, iso, tool, code string) (api.CLILogin, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cliCalls = append(f.cliCalls, "code "+iso+" "+tool+" "+code)
	f.cliLogin.State, f.cliLogin.Message, f.cliLogin.URL = api.CLILoginDone, "Login successful.", ""
	f.clis[0].LoggedIn, f.clis[0].Method = true, "Claude subscription (max)"
	return f.cliLogin, nil
}
func (f *fakeBackend) CancelCLILogin(_ context.Context, iso, tool string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cliCalls = append(f.cliCalls, "cancel "+iso+" "+tool)
	return nil
}

// Choices answers like git's: nothing without a token or a token command,
// otherwise two repositories. aws's are its profiles, and with one, two
// roles and two instances; its buckets are refused.
func (f *fakeBackend) Choices(_ context.Context, svc, field string, req api.ChoicesRequest) ([]proxy.Choice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.choiceAsks = append(f.choiceAsks, fmt.Sprintf("%s env=%s token=%s set=%v", field, req.Env, req.Secret["token"], req.Set))
	if svc == "aws" {
		switch {
		case field == "aws_profile":
			return []proxy.Choice{{Value: "dev"}, {Value: "prod"}}, nil
		case req.Set["aws_profile"] == nil && req.Env == "":
			return nil, fmt.Errorf("pick an aws_profile first: what is listed is what its login sees")
		case field == "role_arn":
			return []proxy.Choice{{Value: "arn:aws:iam::111122223333:role/ci", Note: "trusts role/deployer"},
				{Value: "arn:aws:iam::111122223333:role/workspace", Note: "trusts account 111122223333"}}, nil
		case field == "instances":
			return []proxy.Choice{{Value: "i-0aaaaaaaaaaaaaaaa", Note: "web · ap-northeast-2"},
				{Value: "i-0bbbbbbbbbbbbbbbb", Note: "bastion · us-east-1"}}, nil
		}
		return nil, fmt.Errorf("s3api list-buckets failed: AccessDenied")
	}
	if req.Secret["token"] == "" && req.Set["token_command"] == nil && req.Env == "" {
		return nil, fmt.Errorf("enter a token first: the repositories listed are the ones it opens")
	}
	return []proxy.Choice{{Value: "hongzio/psps", Note: "private"}, {Value: "hongzio/isolate"}}, nil
}
func (f *fakeBackend) Accounts(context.Context) ([]api.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]api.Account(nil), f.accounts...), nil
}
func (f *fakeBackend) AddAccount(_ context.Context, name, kind, secret string) (api.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cliCalls = append(f.cliCalls, "add "+name+" "+kind+" "+secret)
	k, _ := api.AccountKindNamed(kind)
	a := api.Account{Account: store.Account{Name: name, Kind: kind}, Tool: k.Tool}
	f.accounts = append(f.accounts, a)
	return a, nil
}
func (f *fakeBackend) SetAccountSecret(_ context.Context, name, secret string) (api.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cliCalls = append(f.cliCalls, "secret "+name+" "+secret)
	return api.Account{Account: store.Account{Name: name}}, nil
}
func (f *fakeBackend) DeleteAccount(_ context.Context, name string, force bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cliCalls = append(f.cliCalls, fmt.Sprintf("rm %s force=%v", name, force))
	return nil
}
func (f *fakeBackend) UseAccount(_ context.Context, iso, tool, account string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cliCalls = append(f.cliCalls, "use "+iso+" "+tool+" "+account)
	for i := range f.clis {
		if string(f.clis[i].Tool) == tool {
			f.clis[i].Account = account
		}
	}
	return nil
}
func (f *fakeBackend) CLILogout(_ context.Context, iso, tool string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cliCalls = append(f.cliCalls, "logout "+iso+" "+tool)
	return nil
}

func patchString(p proxy.Patch) string {
	keys := make([]string, 0, len(p.Set))
	for k := range p.Set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%v", k, p.Set[k]))
	}
	for _, k := range p.Clear {
		parts = append(parts, "clear:"+k)
	}
	return strings.Join(parts, " ")
}

func agent(id, name string, status event.Status, created int) api.Agent {
	return api.Agent{
		Agent:     store.Agent{ID: id, Name: name, Kind: driver.Codex, IsolationID: "i-dev", CreatedAt: time.Unix(int64(created), 0)},
		Isolation: "dev",
		State:     driver.State{Status: status},
	}
}

// harness runs a Model without a terminal: commands are executed inline and
// their messages fed back, the way the Bubble Tea runtime would.
type harness struct {
	t  *testing.T
	m  *Model
	be *fakeBackend
}

func newHarness(t *testing.T) *harness {
	be := &fakeBackend{
		agents: []api.Agent{agent("aaaa", "first", event.StatusIdle, 1), agent("bbbb", "second", event.StatusIdle, 2)},
		isos:   []api.Isolation{{Isolation: store.Isolation{Name: "dev", Container: "gero-dev"}, State: "running"}},
		events: map[string][]event.Event{
			"aaaa": {{ID: 1, Agent: "aaaa", Kind: event.KindUser, Text: "hi first"}},
			"bbbb": {{ID: 1, Agent: "bbbb", Kind: event.KindUser, Text: "hi second"}},
		},
	}
	h := &harness{t: t, m: New(be, defaultKeymap(), nil), be: be}
	h.send(tea.WindowSizeMsg{Width: 120, Height: 30})
	h.send(agentsMsg{agents: be.agents})
	h.send(isolationsMsg{isos: be.isos})
	return h
}

func (h *harness) send(msg tea.Msg) {
	h.t.Helper()
	_, cmd := h.m.Update(msg)
	h.run(cmd, 0)
}

// run executes cmd, skipping ticks and blocking listeners, and feeds back
// what it produces.
func (h *harness) run(cmd tea.Cmd, depth int) {
	if cmd == nil || depth > 5 {
		return
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	select {
	case msg := <-done:
		switch msg := msg.(type) {
		case tea.BatchMsg:
			for _, c := range msg {
				h.run(c, depth+1)
			}
		case tickMsg, nil:
		default:
			_, next := h.m.Update(msg)
			h.run(next, depth+1)
		}
	case <-time.After(100 * time.Millisecond):
		// A listener waiting on the feed; drain what the feed has.
	}
}

// drainFeed delivers pending stream events.
func (h *harness) drainFeed() {
	for {
		select {
		case msg := <-h.m.feed:
			h.m.Update(msg)
		case <-time.After(50 * time.Millisecond):
			return
		}
	}
}

func (h *harness) key(s string) {
	h.t.Helper()
	var msg tea.KeyMsg
	switch s {
	case "enter":
		msg = tea.KeyMsg{Type: tea.KeyEnter}
	case "tab":
		msg = tea.KeyMsg{Type: tea.KeyTab}
	case "esc":
		msg = tea.KeyMsg{Type: tea.KeyEsc}
	case "ctrl+n":
		msg = tea.KeyMsg{Type: tea.KeyCtrlN}
	case "ctrl+s":
		msg = tea.KeyMsg{Type: tea.KeyCtrlS}
	case "ctrl+a":
		msg = tea.KeyMsg{Type: tea.KeyCtrlA}
	case "ctrl+o":
		msg = tea.KeyMsg{Type: tea.KeyCtrlO}
	case "ctrl+r":
		msg = tea.KeyMsg{Type: tea.KeyCtrlR}
	case "ctrl+g":
		msg = tea.KeyMsg{Type: tea.KeyCtrlG}
	case "space":
		msg = tea.KeyMsg{Type: tea.KeySpace, Runes: []rune{' '}}
	case "down":
		msg = tea.KeyMsg{Type: tea.KeyDown}
	case "up":
		msg = tea.KeyMsg{Type: tea.KeyUp}
	case "backspace":
		msg = tea.KeyMsg{Type: tea.KeyBackspace}
	case "right":
		msg = tea.KeyMsg{Type: tea.KeyRight}
	default:
		msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
	}
	h.send(msg)
}

// typeText delivers s the way a paste arrives: one message, many runes.
func (h *harness) typeText(s string) {
	h.send(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)})
}

func TestOnlyAnArchivedAgentIsDeletedAndItsWorkspaceOnlyWhenAsked(t *testing.T) {
	h := newHarness(t)
	h.drainFeed()
	if h.m.sel != "bbbb" {
		t.Fatalf("sel %q", h.m.sel)
	}
	h.key("d")
	if h.m.confirm != nil || len(h.be.deleted) != 0 {
		t.Fatal("offered to delete a live agent")
	}
	now := time.Now()
	h.be.mu.Lock()
	h.be.agents[1].ArchivedAt = &now
	agents := append([]api.Agent(nil), h.be.agents...)
	h.be.mu.Unlock()
	h.send(agentsMsg{agents: agents})
	h.key("d")
	if h.m.confirm == nil || !strings.Contains(h.m.confirm.prompt, `delete "second"?`) {
		t.Fatalf("confirm %+v", h.m.confirm)
	}
	h.key("p")
	if len(h.be.deleted) != 1 || h.be.deleted[0] != "bbbb purge=true" {
		t.Fatalf("deleted %v", h.be.deleted)
	}
	if h.m.openID == "bbbb" {
		t.Fatal("still following a deleted agent")
	}
}

func TestAnAgentIsRenamedInTheStatusBar(t *testing.T) {
	h := newHarness(t)
	h.drainFeed()
	h.key("r")
	if h.m.prompt == nil || h.m.prompt.in.Value() != "second" || !strings.Contains(h.m.View(), "rename bbbb:") {
		t.Fatalf("prompt %+v\n%s", h.m.prompt, h.m.View())
	}
	// While it is open, keys are text: x does not archive.
	h.typeText(" x")
	h.key("esc")
	if h.m.prompt != nil || h.m.confirm != nil || len(h.be.renamed) != 0 {
		t.Fatalf("after esc: prompt %v, confirm %v, renamed %v", h.m.prompt, h.m.confirm, h.be.renamed)
	}

	h.key("r")
	h.typeText(" try ")
	h.key("enter")
	if len(h.be.renamed) != 1 || h.be.renamed[0] != "bbbb second try" {
		t.Fatalf("renamed %v", h.be.renamed)
	}
	if a, _ := h.m.agent("bbbb"); a.Name != "second try" {
		t.Fatalf("list shows %q", a.Name)
	}

	// Nothing typed or nothing changed sends nothing.
	h.key("r")
	h.key("enter")
	if len(h.be.renamed) != 1 {
		t.Fatalf("renamed %v", h.be.renamed)
	}
}

func TestAnAgentGetsAnIDOfItsOwnAndGivesItBack(t *testing.T) {
	h := newHarness(t)
	h.drainFeed()
	h.key("i")
	if h.m.prompt == nil || h.m.prompt.in.Value() != "" || !strings.Contains(h.m.View(), `ID for "second" (empty: bbbb`) {
		t.Fatalf("prompt %+v\n%s", h.m.prompt, h.m.View())
	}
	h.typeText("login")
	h.key("enter")
	if len(h.be.renamed) != 1 || h.be.renamed[0] != "bbbb id=login" {
		t.Fatalf("renamed %v", h.be.renamed)
	}
	if !strings.Contains(h.m.View(), "codex · dev · login") {
		t.Fatalf("header:\n%s", h.m.View())
	}

	// Emptied, it goes by its key again.
	h.key("i")
	if h.m.prompt.in.Value() != "login" {
		t.Fatalf("prompt starts from %q", h.m.prompt.in.Value())
	}
	h.m.prompt.in.SetValue("")
	h.key("enter")
	if len(h.be.renamed) != 2 || h.be.renamed[1] != "bbbb id=" {
		t.Fatalf("renamed %v", h.be.renamed)
	}
	if !strings.Contains(h.m.View(), "codex · dev · bbbb") {
		t.Fatalf("header:\n%s", h.m.View())
	}
}

func TestNewIsolationFormSendsItsSwap(t *testing.T) {
	h := newHarness(t)
	h.key("ctrl+g")
	h.key("n")
	if v := h.m.View(); !strings.Contains(v, "New isolation") || !strings.Contains(v, "Swap") {
		t.Fatalf("new isolation form:\n%s", v)
	}
	h.typeText("scratch")
	h.key("enter") // to memory, 4G kept
	h.key("enter") // to swap
	h.typeText(" 8G ")
	h.key("ctrl+s")
	want := api.CreateIsolation{Name: "scratch", Memory: "4G", Swap: "8G", Runtime: "krun"}
	if len(h.be.isosMade) != 1 || h.be.isosMade[0] != want {
		t.Fatalf("created %+v, want %+v", h.be.isosMade, want)
	}
}

func TestIsolationSettingsRenameAtOnceAndAskBeforeAResize(t *testing.T) {
	h := newHarness(t)
	h.key("ctrl+g")
	h.key("s")
	if !strings.Contains(h.m.View(), "Settings for dev") {
		t.Fatalf("settings form:\n%s", h.m.View())
	}
	h.typeText("-2")
	h.key("ctrl+s")
	if len(h.be.updates) != 1 || h.be.updates[0] != "dev name=dev-2" {
		t.Fatalf("updates %v", h.be.updates)
	}
	if iso, _ := h.m.isoPage.current(h.m.isolations); iso.Name != "dev-2" {
		t.Fatalf("selection on %q after the rename", iso.Name)
	}

	// A new size replaces the container: nothing is sent until the
	// operator says yes.
	h.key("s")
	h.key("enter") // to CPUs
	h.typeText("2")
	h.key("enter") // to memory
	h.typeText("8G")
	h.key("ctrl+s")
	if len(h.be.updates) != 1 || h.m.confirm == nil || !strings.Contains(h.m.confirm.prompt, "resize dev-2 to 2 CPUs, 8G") {
		t.Fatalf("updates %v, confirm %+v", h.be.updates, h.m.confirm)
	}
	h.key("y")
	if len(h.be.updates) != 2 || h.be.updates[1] != "dev-2 cpus=2 memory=8G" {
		t.Fatalf("updates %v", h.be.updates)
	}
}

func TestLandsOnNewestAgentAndMovesWithKeys(t *testing.T) {
	h := newHarness(t)
	h.drainFeed()
	if h.m.openID != "bbbb" {
		t.Fatalf("landed on %q, want the newest agent", h.m.openID)
	}
	if !strings.Contains(h.m.View(), "hi second") {
		t.Fatal("conversation of the open agent not shown")
	}
	h.key("k")
	h.drainFeed()
	if h.m.sel != "aaaa" || h.m.openID != "bbbb" {
		t.Fatalf("after k: sel=%q open=%q; the cursor alone should move", h.m.sel, h.m.openID)
	}
	h.key("enter")
	h.drainFeed()
	if h.m.openID != "aaaa" || h.m.focus != focusInput {
		t.Fatalf("after enter: open=%q focus=%v", h.m.openID, h.m.focus)
	}
	if !strings.Contains(h.m.View(), "hi first") {
		t.Fatal("enter did not show the agent under the cursor")
	}
}

// Leaving the sidebar with the cursor on an agent not shown puts it back
// on the one that is, so the sidebar's keys act on what is in view.
func TestCursorReturnsToTheOpenAgent(t *testing.T) {
	h := newHarness(t)
	h.drainFeed()
	h.key("k")
	h.key("tab")
	if h.m.sel != "bbbb" || h.m.openID != "bbbb" {
		t.Fatalf("after tab: sel=%q open=%q", h.m.sel, h.m.openID)
	}
}

func TestSendGoesToTheOpenAgent(t *testing.T) {
	h := newHarness(t)
	h.key("k")
	h.key("enter") // focus the input
	h.typeText("hello")
	h.key("enter")
	if len(h.be.sent) != 1 || h.be.sent[0] != "aaaa:hello" {
		t.Fatalf("sent = %v", h.be.sent)
	}
	if h.m.input.Value() != "" {
		t.Fatal("input not cleared after send")
	}
}

func TestNewAgentForm(t *testing.T) {
	h := newHarness(t)
	h.key("ctrl+n")
	if h.m.view != viewNewAgent || h.m.newForm == nil {
		t.Fatal("new agent form not open")
	}
	// It asks for no repository: the first message clones what it asks for.
	if v := h.m.View(); strings.Contains(v, "Repository") {
		t.Fatalf("form:\n%s", v)
	}
	h.key("enter") // Isolation -> Agent
	h.key("right") // claude -> codex
	h.key("enter") // ID
	h.typeText("fix-tests")
	h.key("enter") // Directory, left empty
	h.key("enter") // Effort
	h.key("enter") // Model
	h.key("enter") // Approvals
	h.key("enter") // Message, left empty
	if len(h.be.created) != 0 {
		t.Fatalf("created before the last field: %v", h.be.created)
	}
	h.key("enter") // the last field creates it
	if len(h.be.created) != 1 {
		t.Fatalf("created = %v", h.be.created)
	}
	req := h.be.created[0]
	if req.Isolation != "dev" || req.Kind != driver.Codex || req.Handle != "fix-tests" || req.Prompt != "" || req.Repo != "" {
		t.Fatalf("request = %+v", req)
	}
	// Untouched, the form leaves approvals to the CLI's own settings.
	if req.Options.Approvals != driver.ApprovalsDefault {
		t.Fatalf("approvals = %q", req.Options.Approvals)
	}
	if h.m.openID != "new1" || h.m.focus != focusInput {
		t.Fatalf("after create: open=%q focus=%v", h.m.openID, h.m.focus)
	}
	if !strings.Contains(h.m.View(), "codex · dev · fix-tests") {
		t.Fatalf("header without its own ID:\n%s", h.m.View())
	}
	// "+ New agent" is always there; the agent's row and header too.
	if strings.Count(h.m.View(), "New agent") < 3 {
		t.Fatalf("an agent with no name yet:\n%s", h.m.View())
	}
}

// A message typed in the form is the agent's first: it goes with the
// request, and the agent does not wait for one.
func TestNewAgentFormSendsItsMessage(t *testing.T) {
	h := newHarness(t)
	h.key("ctrl+n")
	for range nfPrompt {
		h.key("enter")
	}
	h.typeText("  fix the flaky test  ")
	h.key("enter")
	if len(h.be.created) != 1 || h.be.created[0].Prompt != "fix the flaky test" {
		t.Fatalf("created = %+v", h.be.created)
	}
	if !strings.Contains(h.m.View(), "it has your first message") {
		t.Fatalf("after create:\n%s", h.m.View())
	}
}

func TestApprovalFlow(t *testing.T) {
	h := newHarness(t)
	h.be.mu.Lock()
	h.be.events["bbbb"] = append(h.be.events["bbbb"],
		event.Event{ID: 2, Agent: "bbbb", Kind: event.KindApproval,
			Approval: &event.Approval{ID: "1.7", Kind: "command", Summary: "rm -rf build"}},
		event.Event{ID: 3, Agent: "bbbb", Kind: event.KindStatus, Status: event.StatusBlocked})
	h.be.mu.Unlock()
	h.m.openID = ""
	h.m.selectItem("bbbb")
	h.drainFeed()
	if !strings.Contains(h.m.View(), "rm -rf build") {
		t.Fatal("pending approval not shown")
	}
	h.key("ctrl+a")
	h.key("y")
	h.be.mu.Lock()
	defer h.be.mu.Unlock()
	if len(h.be.approved) != 1 || h.be.approved[0] != "bbbb:1.7:accept" {
		t.Fatalf("approved = %v", h.be.approved)
	}
}

// A question is answered one question at a time: a number picks, or
// toggles where several may be picked and enter goes on; y does not
// accept it unanswered.
func TestQuestionIsAnswered(t *testing.T) {
	h := newHarness(t)
	h.be.mu.Lock()
	h.be.events["bbbb"] = append(h.be.events["bbbb"],
		event.Event{ID: 2, Agent: "bbbb", Kind: event.KindApproval, Approval: &event.Approval{ID: "1.8", Kind: "question",
			Summary: "Which fruit? / Which colors?", Questions: []event.Question{
				{Question: "Which fruit?", Header: "Fruit", Options: []event.Option{{Label: "Apple"}, {Label: "Banana"}}},
				{Question: "Which colors?", MultiSelect: true, Options: []event.Option{{Label: "Red"}, {Label: "Green"}, {Label: "Blue"}}},
			}}},
		event.Event{ID: 3, Agent: "bbbb", Kind: event.KindStatus, Status: event.StatusBlocked})
	h.be.mu.Unlock()
	h.m.openID = ""
	h.m.selectItem("bbbb")
	h.drainFeed()
	h.key("ctrl+a")
	if v := h.m.View(); !strings.Contains(v, "(1/2) Fruit: Which fruit?") || !strings.Contains(v, "2 Banana") {
		t.Fatalf("first question not shown:\n%s", v)
	}
	h.key("y")
	h.key("2")
	if v := h.m.View(); !strings.Contains(v, "(2/2) Which colors?") || !strings.Contains(v, "1 [ ] Red") {
		t.Fatalf("second question not shown:\n%s", v)
	}
	h.key("1")
	h.key("3")
	h.key("2")
	h.key("2")
	if !strings.Contains(h.m.View(), "3 [x] Blue") {
		t.Fatalf("picks not shown:\n%s", h.m.View())
	}
	h.key("enter")
	h.be.mu.Lock()
	defer h.be.mu.Unlock()
	want := map[string]string{"Which fruit?": "Banana", "Which colors?": "Red, Blue"}
	if len(h.be.approved) != 1 || h.be.approved[0] != "bbbb:1.8:accept" || !reflect.DeepEqual(h.be.answers[0], want) {
		t.Fatalf("approved = %v %v", h.be.approved, h.be.answers)
	}
}

func TestApprovalsVoidWhenTheProcessDies(t *testing.T) {
	c := newConvo()
	c.apply(event.Event{ID: 1, Kind: event.KindApproval, Approval: &event.Approval{ID: "1.1", Summary: "x"}})
	c.apply(event.Event{ID: 2, Kind: event.KindStatus, Status: event.StatusBlocked})
	if len(c.pending()) != 1 {
		t.Fatal("approval not pending")
	}
	c.apply(event.Event{ID: 3, Kind: event.KindStatus, Status: event.StatusInterrupted})
	if len(c.pending()) != 0 {
		t.Fatal("approval of a dead process still pending")
	}
}

func TestDeltasGrowAndFinalReplaces(t *testing.T) {
	c := newConvo()
	c.apply(event.Event{Kind: event.KindDelta, Item: "m1", Text: "Hel", Ephemeral: true})
	c.apply(event.Event{Kind: event.KindDelta, Item: "m1", Text: "lo", Ephemeral: true})
	if out := c.render(60, "Codex", newTheme()); !strings.Contains(out, "Hello▍") {
		t.Fatalf("live text not shown: %q", out)
	}
	c.apply(event.Event{ID: 1, Kind: event.KindAssistant, Item: "m1", Text: "Hello there"})
	out := c.render(60, "Codex", newTheme())
	if !strings.Contains(out, "Hello there") || strings.Contains(out, "▍") || strings.Count(out, "Codex") != 1 {
		t.Fatalf("final did not replace the live entry: %q", out)
	}
}

// Mail from another agent reads as mail, not as the operator's message, and
// what waits is counted where the agent is listed.
func TestMailShowsAsMailAndWhatWaitsIsCounted(t *testing.T) {
	c := newConvo()
	c.apply(event.Event{ID: 1, Kind: event.KindUser, Text: mailproxy.Letter(7, "brave-otter", "dev", "the build is green")})
	c.apply(event.Event{ID: 2, Kind: event.KindUser, Text: "thanks"})
	out := c.render(80, "Codex", newTheme())
	if !strings.Contains(out, "✉ Mail #7 from brave-otter · dev") || !strings.Contains(out, "the build is green") ||
		strings.Contains(out, "psps mail #") || strings.Count(out, "You") != 1 {
		t.Fatalf("%s", out)
	}

	h := newHarness(t)
	h.be.agents[1].Inbox = 2
	h.send(agentsMsg{agents: h.be.agents})
	if v := h.m.View(); strings.Count(v, "✉ 2") != 2 || !strings.Contains(v, "✉ 2 waiting") {
		t.Fatalf("not counted:\n%s", v)
	}
}

// What an agent went back over shows as one line where it was, and what
// came after the rewind reads on as usual.
func TestARewindFoldsTheEarlierVersion(t *testing.T) {
	c := newConvo()
	c.apply(event.Event{ID: 1, Src: 2, Kind: event.KindUser, Text: "one"})
	c.apply(event.Event{ID: 2, Src: 5, Kind: event.KindAssistant, Item: "m1", Text: "echo one"})
	c.apply(event.Event{ID: 3, Src: 8, Kind: event.KindUser, Text: "two"})
	c.apply(event.Event{ID: 4, Src: 11, Kind: event.KindAssistant, Item: "m2", Text: "echo two"})
	c.apply(event.Event{ID: 5, Src: 14, Kind: event.KindRewind, Rewind: &event.Rewind{From: 8, To: 14}})
	c.apply(event.Event{ID: 6, Src: 16, Kind: event.KindUser, Text: "deux"})
	out := c.render(80, "Codex", newTheme())
	if strings.Contains(out, "two") || !strings.Contains(out, "earlier version (2 messages)") ||
		strings.Index(out, "echo one") > strings.Index(out, "earlier version") || strings.Index(out, "earlier version") > strings.Index(out, "deux") {
		t.Fatalf("%s", out)
	}
}

func TestKeymapOverrides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.toml")
	os.WriteFile(path, []byte("[keys]\nnew_agent = \"ctrl+t\"\nsend = [\"ctrl+enter\", \"enter\"]\nbogus = \"x\"\n"), 0o600)
	k, warnings := LoadKeymap(path)
	if k.Label("new_agent") != "ctrl+t" || len(k.keys["send"]) != 2 {
		t.Fatalf("overrides not applied: %v", k.keys)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "bogus") {
		t.Fatalf("warnings = %v", warnings)
	}
	if !strings.Contains(DefaultKeysTOML(), `new_agent        = ["ctrl+n"]`) {
		t.Fatal("default keys.toml does not list new_agent")
	}
}

// An agent stored without a mode has always run as never; its settings say
// so rather than showing the new-agent default.
func TestSettingsShowAnUnsetModeAsNever(t *testing.T) {
	h := newHarness(t)
	h.key("ctrl+o")
	if h.m.settings == nil {
		t.Fatal("settings not open")
	}
	if got := h.m.settings.fields[2].value(); got != string(driver.ApprovalsNever) {
		t.Fatalf("approvals shown as %q", got)
	}
}

// The directory field offers the isolation's directories under what is
// typed, keeping its ~, and ↑/↓ fill one in; the agent is made there.
func TestNewAgentDirectoryIsCompleted(t *testing.T) {
	h := newHarness(t)
	h.key("ctrl+n")
	for range nfWorkdir {
		h.key("enter")
	}
	if v := h.m.View(); !strings.Contains(v, "~/work/") || !strings.Contains(v, "~/workspace/") {
		t.Fatalf("the home's directories not offered:\n%s", v)
	}
	h.typeText("~/works")
	if v := h.m.View(); strings.Contains(v, "~/work/\n") || !strings.Contains(v, "~/workspace/") {
		t.Fatalf("not narrowed to what is typed:\n%s", v)
	}
	h.key("down")
	if got := h.m.newForm.fields[nfWorkdir].value(); got != "~/workspace/" {
		t.Fatalf("picked %q", got)
	}
	h.key("ctrl+s")
	if len(h.be.created) != 1 || h.be.created[0].Workdir != "~/workspace/" {
		t.Fatalf("created = %+v", h.be.created)
	}
}

// /new archives the open agent as a new session takes its place: the TUI
// goes on in the new one, and an agent's archived sessions fold into one
// entry under the ID it goes by now.
func TestANewSessionIsFollowedAndItsArchivedOnesFold(t *testing.T) {
	h := newHarness(t)
	h.drainFeed()
	if h.m.openID != "bbbb" {
		t.Fatalf("open %q", h.m.openID)
	}
	now := time.Now()
	agents := append([]api.Agent(nil), h.m.agents...)
	for i := range agents {
		agents[i].Line = agents[i].ID
	}
	h.send(agentsMsg{agents: append([]api.Agent(nil), agents...)})
	prev := agents[1]
	prev.ArchivedAt, prev.Was, prev.Handle = &now, "id1", ""
	older := prev
	older.ID, older.Was = "b000", "id0"
	next := agents[1]
	next.ID, next.Handle, next.Name = "cccc", "id1", ""
	h.send(agentsMsg{agents: []api.Agent{agents[0], older, prev, next}})
	if h.m.openID != "cccc" || h.m.sel != "cccc" {
		t.Fatalf("after /new: open %q, sel %q", h.m.openID, h.m.sel)
	}

	h.key("z")
	items := strings.Join(h.m.items(), " ")
	if !strings.Contains(items, "archived line:bbbb isolations") {
		t.Fatalf("items %s", items)
	}
	if v := h.m.View(); !strings.Contains(v, "▸ id1 · 2 sessions") {
		t.Fatalf("no folded line in\n%s", v)
	}
	h.m.sel = "line:bbbb"
	h.key("enter")
	if items := strings.Join(h.m.items(), " "); !strings.Contains(items, "line:bbbb b000 bbbb isolations") {
		t.Fatalf("unfolded items %s", items)
	}
	if v := h.m.View(); !strings.Contains(v, "· id0") {
		t.Fatalf("a session does not show the ID it went by\n%s", v)
	}
}

func TestAnArchivedAgentIsRestoredSayingWhichSessionItArchives(t *testing.T) {
	h := newHarness(t)
	h.drainFeed()
	h.key("u")
	if h.m.confirm != nil {
		t.Fatal("offered to restore a live agent")
	}
	now := time.Now()
	h.be.mu.Lock()
	h.be.agents[0].Line, h.be.agents[1].Line = "bbbb", "bbbb"
	h.be.agents[1].ArchivedAt = &now
	agents := append([]api.Agent(nil), h.be.agents...)
	h.be.mu.Unlock()
	h.send(agentsMsg{agents: agents})
	h.m.sel = "bbbb"
	h.key("u")
	if h.m.confirm == nil || !strings.Contains(h.m.confirm.prompt, `restore "second" as`) || !strings.Contains(h.m.confirm.prompt, "is archived") {
		t.Fatalf("confirm %+v", h.m.confirm)
	}
	h.key("y")
	h.drainFeed()
	h.be.mu.Lock()
	defer h.be.mu.Unlock()
	if len(h.be.restored) != 1 || h.be.restored[0] != "bbbb" {
		t.Fatalf("restored %v", h.be.restored)
	}
}

func TestAForkIsOpenedOnceMade(t *testing.T) {
	h := newHarness(t)
	h.drainFeed()
	h.key("f")
	if h.m.confirm == nil || !strings.Contains(h.m.confirm.prompt, `fork "second"?`) {
		t.Fatalf("confirm %+v", h.m.confirm)
	}
	h.key("y")
	h.drainFeed()
	if h.m.sel != "ffff" || !strings.Contains(h.m.flash, "forked as bbbb-x1y2") {
		t.Fatalf("sel %q, flash %q", h.m.sel, h.m.flash)
	}
}

// A team's agents are one group under its head, which folds them to their
// icons; t puts an agent in a team, and r and d on a head rename and
// delete the team.
func TestATeamIsAFoldableGroupOfTheSidebar(t *testing.T) {
	h := newHarness(t)
	h.drainFeed()
	h.m.sel = "aaaa"
	h.key("t")
	if h.m.prompt == nil || !strings.Contains(h.m.View(), `team for "first"`) {
		t.Fatalf("prompt %+v\n%s", h.m.prompt, h.m.View())
	}
	h.typeText("backend")
	h.key("enter")
	if len(h.be.teams) != 1 || h.be.teams[0] != "aaaa team=backend" {
		t.Fatalf("teams %v", h.be.teams)
	}
	h.m.sel = "bbbb"
	h.key("t")
	h.typeText("backend")
	h.key("enter")
	items := strings.Join(h.m.items(), " ")
	if !strings.HasPrefix(items, "new team:t-backend aaaa bbbb archived") {
		t.Fatalf("items %s", items)
	}
	if v := h.m.View(); !strings.Contains(v, "▾ backend · 2") || !strings.Contains(v, "codex · dev · bbbb · team backend") {
		t.Fatalf("no team in\n%s", v)
	}

	h.m.sel = "team:t-backend"
	h.key("enter")
	if items := strings.Join(h.m.items(), " "); !strings.HasPrefix(items, "new team:t-backend archived") {
		t.Fatalf("folded items %s", items)
	}
	if v := h.m.View(); !strings.Contains(v, "▸ backend · 2 ○○") {
		t.Fatalf("no folded team in\n%s", v)
	}

	h.key("r")
	h.m.prompt.in.SetValue("api")
	h.key("enter")
	h.key("d")
	h.key("y")
	if got := strings.Join(h.be.teams[2:], ", "); got != "rename t-backend api, delete t-backend" {
		t.Fatalf("teams %s", got)
	}
	if items := strings.Join(h.m.items(), " "); !strings.HasPrefix(items, "new aaaa bbbb archived") {
		t.Fatalf("after the team is deleted: %s", items)
	}
}

func TestALeadsRunShowsUnderItsTeam(t *testing.T) {
	h := newHarness(t)
	h.drainFeed()
	best := 1.5
	as := h.be.agents
	for i := range as {
		as[i].Team, as[i].TeamID = "lab", "t-lab"
	}
	as[0].Leads = &api.TeamBrief{Lead: "aaaa", Status: "1 of the lead's agents at work", Spent: 1234, Budget: 5_000_000, Best: &best}
	as[1].MadeBy = "aaaa"
	h.send(agentsMsg{agents: as})
	v := h.m.View()
	for _, want := range []string{"▾ lab · 2", "1.2k/5.0M · best 1.5 · ", "♛ first", "↳ second"} {
		if !strings.Contains(v, want) {
			t.Fatalf("no %q in\n%s", want, v)
		}
	}
}

func TestATeamsLeadAndTermsAreSetOnItsPage(t *testing.T) {
	h := newHarness(t)
	h.drainFeed()
	as := h.be.agents
	for i := range as {
		as[i].Team, as[i].TeamID = "lab", "t-lab"
	}
	h.send(agentsMsg{agents: as})
	h.m.sel = "team:t-lab"
	h.key("l")
	if h.m.view != viewTeam || h.m.teamPage.form == nil {
		t.Fatalf("no team page: view %v %+v", h.m.view, h.m.teamPage)
	}
	if v := h.m.View(); !strings.Contains(v, "Team lab") || !strings.Contains(v, "Lead") || !strings.Contains(v, "none") {
		t.Fatalf("page\n%s", v)
	}
	// Saved without a lead, it says to choose one.
	h.key("ctrl+s")
	if !strings.Contains(h.m.teamPage.err, "choose a lead") {
		t.Fatalf("err %q", h.m.teamPage.err)
	}
	h.key("right") // the first agent
	h.key("tab")
	h.typeText("5M")
	for range 4 {
		h.key("tab")
	}
	h.typeText("make bench")
	h.key("ctrl+s")
	if h.m.view != viewAgent {
		t.Fatalf("still on the page: %+v", h.m.teamPage)
	}
	got := strings.Join(h.be.teams, " | ")
	if !strings.Contains(got, `lead t-lab {"agent":"aaaa","budget":5000000,"eval":"make bench","eval_isolation":"","no_target":true,"compact_first":false,"approver":"","approve_mode":"gate"}`) {
		t.Fatalf("teams %s", got)
	}
	// Its isolation had no teams: they were turned on.
	if len(h.be.exposed) != 1 || !strings.HasPrefix(h.be.exposed[0], "dev team ") {
		t.Fatalf("exposed %v", h.be.exposed)
	}

	// With a lead, the page shows its run and the form its terms.
	best := 1.5
	h.be.run = api.TeamRun{Lead: "aaaa", LeadLine: "aaaa", Status: "the lead is idle, and nothing of its runs", Stopped: "3 evals in a row came without a new best",
		Settings: store.LeadSettings{Budget: 5_000_000, MaxLive: 3, TurnMinutes: 60, PlanCeiling: 90, Eval: "make bench", EvalDir: "/home/agent/work/a", EvalMinutes: 20, Patience: 3},
		Evals:    []store.Eval{{ID: 1, Score: &best, Why: "you asked"}}, Best: &store.Eval{ID: 1, Score: &best}}
	as[0].Leads = &api.TeamBrief{Lead: "aaaa", Status: "stopped"}
	h.send(agentsMsg{agents: as})
	h.m.sel = "team:t-lab"
	h.key("l")
	v := h.m.View()
	for _, want := range []string{"aaaa leads it", "eval #1", "best 1.5 at #1", "saving resumes the stopped run", "make bench", "5M"} {
		if !strings.Contains(v, want) {
			t.Fatalf("no %q in\n%s", want, v)
		}
	}
	h.key("esc")
	h.m.sel = "team:t-lab"
	h.key("e")
	if got := strings.Join(h.be.teams, " | "); !strings.HasSuffix(got, "eval t-lab") {
		t.Fatalf("teams %s", got)
	}

	// Without a budget the field is empty, and saved so: none. The eval's
	// isolation is chosen as it was, another than the lead's.
	h.be.run.Settings.Budget = 0
	h.be.run.EvalIsolation = "evaluator"
	h.m.isolations = append(h.m.isolations, api.Isolation{Isolation: store.Isolation{Name: "evaluator", Container: "gero-evaluator"}})
	h.m.sel = "team:t-lab"
	h.key("l")
	if v := h.m.View(); !strings.Contains(v, "spent 0 tokens, no budget") {
		t.Fatalf("page\n%s", v)
	}
	if got := strings.Join(h.m.teamPage.evalIsos, ","); got != ",evaluator" {
		t.Fatalf("eval isolations offered: %q", got)
	}
	h.key("ctrl+s")
	if got := strings.Join(h.be.teams, " | "); !strings.Contains(got, `lead t-lab {"agent":"aaaa","budget":0,`) || !strings.Contains(got, `"eval_isolation":"evaluator"`) {
		t.Fatalf("teams %s", got)
	}
}

func TestWhatAnAgentRunsBesideItsTurnIsShownOverTheBoxAndMarkedInTheSidebar(t *testing.T) {
	h := newHarness(t)
	h.drainFeed()
	as := slices.Clone(h.be.agents)
	as[1].State.Tasks = []driver.Task{{Kind: driver.TaskShell, Description: "Run 24h switchback sim"},
		{Kind: driver.TaskAgent, Description: "Adversarial audit", Subagent: "general-purpose"}}
	h.send(agentsMsg{agents: as})
	view := ansi.Strip(h.m.View())
	if !strings.Contains(view, "◆1 $1 running: Adversarial audit · Run 24h switchback sim") {
		t.Fatalf("no tasks line over the box:\n%s", view)
	}
	var row string
	for _, l := range strings.Split(view, "\n") {
		if strings.Contains(l, "bbbb · dev") {
			row = l
		}
	}
	if !strings.Contains(row, "◆ $") {
		t.Fatalf("no marks on the sidebar row: %q", row)
	}
	if got := lipgloss.Height(h.m.View()); got != 30 {
		t.Fatalf("the view is %d lines, not the window's 30", got)
	}
	h.send(agentsMsg{agents: h.be.agents})
	if strings.Contains(ansi.Strip(h.m.View()), "running:") {
		t.Fatal("the line stays once nothing runs")
	}
}

// The model field offers what the agent's CLI last said it runs in the
// isolation, ↑/↓ fill one in, and one it has not said can be typed.
func TestNewAgentModelIsOffered(t *testing.T) {
	h := newHarness(t)
	h.key("ctrl+n")
	for range nfModel {
		h.key("enter")
	}
	if v := h.m.View(); !strings.Contains(v, "opus") || !strings.Contains(v, "Sonnet 5.5 · fast") {
		t.Fatalf("claude's models not offered:\n%s", v)
	}
	h.key("down")
	h.key("down")
	if got := h.m.newForm.fields[nfModel].value(); got != "sonnet" {
		t.Fatalf("picked %q", got)
	}
	h.key("ctrl+s")
	if len(h.be.created) != 1 || h.be.created[0].Options.Model != "sonnet" {
		t.Fatalf("created = %+v", h.be.created)
	}
}

// Codex, which has said none, is typed instead.
func TestNewAgentModelUnsaidIsTyped(t *testing.T) {
	h := newHarness(t)
	h.key("ctrl+n")
	h.key("enter")
	h.key(" ") // codex
	for range nfModel - nfKind {
		h.key("enter")
	}
	if v := h.m.View(); !strings.Contains(v, "has not said what it runs yet") {
		t.Fatalf("no word of it:\n%s", v)
	}
	h.typeText("gpt-x")
	h.key("ctrl+s")
	if len(h.be.created) != 1 || h.be.created[0].Kind != driver.Codex || h.be.created[0].Options.Model != "gpt-x" {
		t.Fatalf("created = %+v", h.be.created)
	}
}

func TestSidebarSelectionWrapsAround(t *testing.T) {
	h := newHarness(t)
	h.drainFeed()
	items := h.m.items()
	h.m.selectItem(items[0])
	h.key("k")
	if h.m.sel != items[len(items)-1] {
		t.Fatalf("k at the top: sel %q, want the last item %q", h.m.sel, items[len(items)-1])
	}
	h.key("j")
	if h.m.sel != items[0] {
		t.Fatalf("j at the bottom: sel %q, want the first item %q", h.m.sel, items[0])
	}
}

// ctrl+t lists what the open agent runs in the background and shows the
// first's output, read on from where it ended; a shell whose own output is
// empty, its command writing to a file, shows that file; ↓ picks the next.
func TestTasksPageShowsATasksOutput(t *testing.T) {
	h := newHarness(t)
	h.drainFeed()
	as := slices.Clone(h.be.agents)
	as[1].State.Tasks = []driver.Task{{Kind: driver.TaskShell, ID: "b1", Description: "Run the sim", Output: "/tmp/t/b1.output"},
		{Kind: driver.TaskShell, ID: "c2", Description: "npm run dev", Output: "/tmp/t/c2.output"}}
	as[1].State.Ended = []driver.Task{{Kind: driver.TaskShell, ID: "a3", Description: "go vet", Status: "failed", Output: "/tmp/t/a3.output"}}
	h.send(agentsMsg{agents: as})
	h.be.taskOut = map[string]api.TaskOutput{
		"b1 ":             {Path: "/tmp/t/b1.output", Size: 20, From: 0, To: 20, Text: "\x1b[32mstep 1\x1b[0m\nstep 2\n", Running: true},
		"c2 ":             {Path: "/tmp/t/c2.output", Running: true, Writes: []string{"/tmp/dev.log"}},
		"c2 /tmp/dev.log": {Path: "/tmp/dev.log", Size: 6, To: 6, Text: "ready\n"},
	}
	h.key("ctrl+t")
	view := ansi.Strip(h.m.View())
	for _, want := range []string{"Running in the background", "Run the sim", "npm run dev", "go vet", "failed", "step 1", "step 2", "/tmp/t/b1.output"} {
		if !strings.Contains(view, want) {
			t.Fatalf("no %q:\n%s", want, view)
		}
	}
	if got := lipgloss.Height(h.m.View()); got != 30 {
		t.Fatalf("the view is %d lines, not the window's 30", got)
	}
	// Read again, it asks from where it ended.
	h.run(h.m.tasksTick(), 0)
	if got := h.be.taskReads[len(h.be.taskReads)-1]; got != "bbbb b1 file= from=20" {
		t.Fatalf("read again: %s", got)
	}
	h.key("down")
	view = ansi.Strip(h.m.View())
	if !strings.Contains(view, "ready") || !strings.Contains(view, "sends its output to /tmp/dev.log") {
		t.Fatalf("the file it writes to:\n%s", view)
	}
	h.key("esc")
	if strings.Contains(ansi.Strip(h.m.View()), "Running in the background") {
		t.Fatal("esc leaves the page open")
	}
}

// With more agents than the sidebar has lines, it scrolls to keep the
// cursor, and on landing the open agent, in sight.
func TestSidebarScrollsToTheCursor(t *testing.T) {
	h := newHarness(t)
	var as []api.Agent
	for i := range 40 {
		as = append(as, agent(fmt.Sprintf("id%02d", i), fmt.Sprintf("agent-%02d", i), event.StatusIdle, i+10))
	}
	h.send(tea.WindowSizeMsg{Width: 120, Height: 20})
	h.send(agentsMsg{agents: as})
	h.drainFeed()
	inSight := func(what string) {
		t.Helper()
		var side strings.Builder
		for _, l := range strings.Split(h.m.View(), "\n") {
			left, _, _ := strings.Cut(l, "│")
			side.WriteString(left + "\n")
		}
		a, ok := h.m.agent(h.m.sel)
		if !ok || !strings.Contains(side.String(), title(a)) {
			t.Fatalf("%s: %q not in the sidebar:\n%s", what, h.m.sel, side.String())
		}
	}
	h.key("esc")
	h.m.setFocus(focusSidebar)
	inSight("landing")
	for i := range 45 {
		h.key("j")
		if _, ok := h.m.agent(h.m.sel); ok {
			inSight(fmt.Sprintf("j %d", i))
		}
	}
	for i := range 45 {
		h.key("k")
		if _, ok := h.m.agent(h.m.sel); ok {
			inSight(fmt.Sprintf("k %d", i))
		}
	}
}
