package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/creds"
	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/event"
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/proxy/customproxy"
	"github.com/hongzio/psps/internal/proxy/mailproxy"
	"github.com/hongzio/psps/internal/store"
)

const deployToml = `
name = "deploy"
summary = "deploys to the server and reads its logs"

[[secret]]
env = "SSH_KEY"
file = true

[[setting]]
env = "HOST"

[[action]]
name = "logs"
kind = "read"

[[action]]
name = "peek"
kind = "read"

[[action]]
name = "check"
kind = "read"

[[action]]
name = "deploy"
kind = "write"
lock = "deploy"

[run]
command = ["./run"]
`

// deployScript: logs says what it was given; peek reads the file its
// input names; deploy waits for go-RUN in its state folder.
const deployScript = `#!/bin/sh
case "$1" in
logs)
	echo "logs from $HOST"
	cat
	echo "caller=$PSPS_CALLER $PSPS_CALLER_ISOLATION"
	cat "$SSH_KEY"
	;;
peek)
	p=$(tr -d '"\n')
	cat "$p" && echo READ
	;;
check)
	echo "reached $HOST"
	;;
deploy)
	echo deploying
	while [ ! -f "$PSPS_STATE_DIR/go-$PSPS_RUN" ]; do sleep 0.05; done
	echo deployed
	;;
esac
`

const deployUsage = "---\nname: deploy\ndescription: Deploys and reads logs through psps.\n---\n\nRead the logs first.\n"

type customDirs struct{ src, cfg, state, data string }

func newCustomDirs(t *testing.T) customDirs {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	d := customDirs{src: filepath.Join(root, "src", "deploy"), cfg: filepath.Join(root, "config"), state: filepath.Join(root, "state"), data: filepath.Join(root, "data")}
	os.MkdirAll(filepath.Join(d.src, customproxy.UsageDir), 0o755)
	os.WriteFile(filepath.Join(d.src, customproxy.ManifestFile), []byte(deployToml), 0o644)
	os.WriteFile(filepath.Join(d.src, customproxy.UsageDir, "SKILL.md"), []byte(deployUsage), 0o644)
	os.WriteFile(filepath.Join(d.src, "run"), []byte(deployScript), 0o755)
	for _, dir := range []string{d.cfg, d.state, d.data} {
		os.MkdirAll(dir, 0o700)
	}
	return d
}

func (d customDirs) setup(t *testing.T, m *Manager, c *creds.Store) {
	m.SetProxies(proxy.NewRegistry(mailproxy.Service{}), c)
	m.tunnelPort = func(int) int { return freePort(t) }
	m.SetCustom(d.config(t))
}

// config has runs supervised by the test binary (TestMain), sandboxed.
func (d customDirs) config(t *testing.T) CustomConfig {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return CustomConfig{Dir: filepath.Join(d.cfg, "services"), Runs: filepath.Join(d.state, "runs"), State: filepath.Join(d.data, "services"),
		Deny: []string{d.cfg, d.state, d.data}, Supervisor: []string{exe}, SupervisorEnv: []string{"PSPS_TEST_SUPERVISE=1"}}
}

// iso verify measures an installed service as it does psps's own: a wrong
// address refused, and each env answering from the Mac by the check action.
func TestVerifyChecksAnInstalledServiceByItsCheckAction(t *testing.T) {
	_, m, _ := verifyEnv(t, proxy.NewRegistry(mailproxy.Service{}))
	ctx := context.Background()
	d := newCustomDirs(t)
	m.SetCustom(d.config(t))
	if _, err := m.InstallCustom(ctx, api.CustomInstall{CustomSource: api.CustomSource{Source: d.src}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.PutEnv(ctx, "deploy", "prod", proxy.Patch{Set: map[string]any{"HOST": "u@h"}}, true); err != nil {
		t.Fatal(err)
	}
	if err := m.SetSecret("deploy", "prod", map[string]string{"ssh_key": "a key\n"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Expose(ctx, "dev", "deploy", api.Expose{Envs: []string{"prod"}}); err != nil {
		t.Fatal(err)
	}
	v, err := m.Verify(ctx, "dev")
	if err != nil {
		t.Fatal(err)
	}
	refused := checkNamed(v, "deploy refuses ")
	if len(refused) == 0 {
		t.Error("no refusal measured")
	}
	for _, r := range refused {
		if !r.OK {
			t.Errorf("refusal: %+v", r)
		}
	}
	if c := checkNamed(v, "deploy env prod answers"); len(c) != 1 || !c[0].OK || c[0].Got != "reached u@h" {
		t.Errorf("answers: %+v", c)
	}
}

func svcCall(t *testing.T, m *Manager, agent, method, path, body string) (int, api.CustomRun, string) {
	t.Helper()
	code, out := mailAs(t, m, testIsoID, agent, method, "/svc"+path, body)
	var r api.CustomRun
	json.Unmarshal([]byte(out), &r)
	return code, r, out
}

// An installed service is one like psps's own: its envs hold its settings
// and the credentials file its secret; an agent of an isolation it is on
// for runs the actions allowed there, and gets what the script printed,
// its secret taken out; a write action is the operator's to allow; one
// lock is held by one run at a time; and a run outlives the daemon.
func TestACustomServiceRunsForAnAgent(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	m, stop := e.daemon()
	d := newCustomDirs(t)
	cs := creds.TestStore(filepath.Join(t.TempDir(), "credentials"))
	d.setup(t, m, cs)

	got, err := m.InstallCustom(ctx, api.CustomInstall{CustomSource: api.CustomSource{Source: filepath.Dir(d.src)}})
	if err != nil || len(got) != 1 || got[0].Name != "deploy" {
		t.Fatalf("install: %+v %v", got, err)
	}
	if _, err := m.InstallCustom(ctx, api.CustomInstall{CustomSource: api.CustomSource{Source: d.src}}); err == nil {
		t.Fatal("installed twice")
	}
	var svc api.Service
	for _, s := range m.Services() {
		if s.Name == "deploy" {
			svc = s
		}
	}
	if !svc.Custom || !slices.Equal(svc.Secrets, []string{"ssh_key"}) || !slices.Equal(svc.SecretFiles, []string{"ssh_key"}) {
		t.Fatalf("service %+v", svc)
	}
	if _, err := m.PutEnv(ctx, "deploy", "prod", proxy.Patch{}, true); err == nil {
		t.Fatal("an env without its HOST was taken")
	}
	if _, err := m.PutEnv(ctx, "deploy", "prod", proxy.Patch{Set: map[string]any{"HOST": "u@h"}}, true); err != nil {
		t.Fatal(err)
	}
	key := "-----BEGIN KEY-----\nkeyline-abcdefghijklmnopqrstuvwxyz\n-----END KEY-----\n"
	if err := m.SetSecret("deploy", "prod", map[string]string{"ssh_key": key}); err != nil {
		t.Fatal(err)
	}
	if v, _ := m.Envs("deploy"); len(v) != 1 || len(v[0].MissingSecrets) != 0 {
		t.Fatalf("env %+v", v)
	}

	a, _ := m.CreateAgent(ctx, api.CreateAgent{Isolation: "dev", Kind: driver.Codex, Handle: "alice"})
	e.waitFor("the agent", func() bool { return status(m, a.ID) == event.StatusIdle })
	stored, _ := m.store.Agent(a.ID)
	tok, _ := m.store.MailToken(a.ID)
	if envVar(m.agentEnv(stored), "PSPS_SVC_URL") != customproxy.URL(tok) {
		t.Fatal("no service address")
	}
	if code, _, out := svcCall(t, m, a.ID, "POST", "/deploy/prod/logs", ""); code != http.StatusForbidden || !strings.Contains(out, "psps iso expose dev deploy") {
		t.Fatalf("off: %d %s", code, out)
	}
	if code, out := mailAt(m, testIsoID, "GET", "/a/"+proxy.WrongToken+"/svc", ""); code != http.StatusForbidden || !strings.Contains(out, "not the address of an agent") {
		t.Fatalf("a wrong token: %d %s", code, out)
	}

	x, err := m.Expose(ctx, "dev", "deploy", api.Expose{Envs: []string{"prod"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(x.Settings), `"actions":["logs","peek","check"]`) {
		t.Fatalf("settings %s", x.Settings)
	}
	w, err := m.workspace(testIsoID)
	if err != nil {
		t.Fatal(err)
	}
	skill := ""
	for _, f := range w.req.Files {
		if f.Path == "/home/agent/.claude/skills/psps-svc-deploy/SKILL.md" {
			skill = f.Content
		}
	}
	if !strings.Contains(skill, "Envs here: prod (default).") || !strings.Contains(skill, "`deploy` (write, not allowed here") {
		t.Fatalf("SKILL.md:\n%s", skill)
	}
	if n := len(slices.DeleteFunc(slices.Clone(w.req.Prune), func(p string) bool { return !strings.Contains(p, "psps-svc-") })); n != 2 {
		t.Fatalf("prune %v", w.req.Prune)
	}

	code, run, out := svcCall(t, m, a.ID, "POST", "/deploy/prod/logs", `{"n": 1}`)
	if code != http.StatusOK || run.State != store.RunDone || run.ExitCode == nil || *run.ExitCode != 0 {
		t.Fatalf("logs: %d %s", code, out)
	}
	for _, want := range []string{"logs from u@h", `{"n": 1}`, "caller=agent dev", customproxy.Redacted} {
		if !strings.Contains(run.Stdout, want) {
			t.Errorf("stdout lacks %q: %q", want, run.Stdout)
		}
	}
	if strings.Contains(run.Stdout, "keyline") {
		t.Errorf("the key was handed back: %q", run.Stdout)
	}
	if code, _, out := svcCall(t, m, a.ID, "POST", "/deploy/prod/logs", `not json`); code != http.StatusBadRequest {
		t.Fatalf("not JSON: %d %s", code, out)
	}
	// An action asked for by GET is not run, and says how it is.
	if code, _, out := svcCall(t, m, a.ID, "GET", "/deploy/prod/logs", ""); code != http.StatusMethodNotAllowed ||
		!strings.Contains(out, `curl -sS \"$PSPS_SVC_URL/deploy/prod/logs\" --json '{}'`) {
		t.Fatalf("GET: %d %s", code, out)
	}
	if code, _ := mailAt(m, testIsoID, "GET", "/a/nobody/svc/deploy/prod/logs", ""); code == http.StatusMethodNotAllowed || code == http.StatusOK {
		t.Fatalf("a GET with no agent's token was answered %d", code)
	}

	// The sandbox: psps's own folders are not the script's.
	os.WriteFile(filepath.Join(d.cfg, "credentials"), []byte("the operator's secrets"), 0o600)
	_, run, _ = svcCall(t, m, a.ID, "POST", "/deploy/prod/peek", strconv.Quote(filepath.Join(d.cfg, "credentials")))
	if strings.Contains(run.Stdout, "READ") || strings.Contains(run.Stdout, "operator's secrets") {
		t.Fatalf("the script read psps's folder: %+v", run)
	}

	// A write action is not allowed until the operator allows it.
	if code, _, out := svcCall(t, m, a.ID, "POST", "/deploy/prod/deploy", ""); code != http.StatusForbidden || !strings.Contains(out, "only the operator allows it") {
		t.Fatalf("deploy unallowed: %d %s", code, out)
	}
	if _, err := m.Expose(ctx, "dev", "deploy", api.Expose{Settings: proxy.Patch{Set: map[string]any{"actions": []string{"logs", "deploy"}}}}); err != nil {
		t.Fatal(err)
	}
	code, first, out := svcCall(t, m, a.ID, "POST", "/deploy/prod/deploy?wait=1", "")
	if code != http.StatusAccepted || first.State != store.RunRunning || !strings.Contains(first.Note, "/runs/") {
		t.Fatalf("deploy: %d %s", code, out)
	}
	if code, _, out := svcCall(t, m, a.ID, "POST", "/deploy/prod/deploy?wait=1", ""); code != http.StatusConflict || !strings.Contains(out, "holds lock deploy") {
		t.Fatalf("a second deploy: %d %s", code, out)
	}
	goFile := func(id int64) string {
		return filepath.Join(d.data, "services", "deploy", "prod", "go-"+strconv.FormatInt(id, 10))
	}
	os.WriteFile(goFile(first.Run), nil, 0o600)
	code, done, out := svcCall(t, m, a.ID, "GET", "/runs/"+strconv.FormatInt(first.Run, 10)+"?wait=20", "")
	if code != http.StatusOK || done.State != store.RunDone || !strings.Contains(done.Stdout, "deployed") {
		t.Fatalf("deploy done: %d %s", code, out)
	}

	// A run outlives the daemon: a new one follows it to its end.
	_, second, _ := svcCall(t, m, a.ID, "POST", "/deploy/prod/deploy?wait=1", "")
	if second.State != store.RunRunning {
		t.Fatalf("second deploy %+v", second)
	}
	stop()
	m, stop = e.daemon()
	defer stop()
	d.setup(t, m, cs)
	os.WriteFile(goFile(second.Run), nil, 0o600)
	r, err := m.CustomRunOf(ctx, second.Run, 20)
	if err != nil || r.State != store.RunDone || !strings.Contains(r.Stdout, "deployed") {
		t.Fatalf("after a restart: %+v %v", r, err)
	}

	// Cancelled, it ends; a run whose supervisor is gone is lost.
	_, third, _ := svcCall(t, m, a.ID, "POST", "/deploy/prod/deploy?wait=1", "")
	if code, _, out := svcCall(t, m, a.ID, "DELETE", "/runs/"+strconv.FormatInt(third.Run, 10), ""); code != http.StatusOK {
		t.Fatalf("cancel: %d %s", code, out)
	}
	if r, _ := m.CustomRunOf(ctx, third.Run, 20); r.State != store.RunCancelled {
		t.Fatalf("cancelled: %+v", r)
	}
	ghost, _ := m.store.AddCustomRun(store.CustomRun{Service: "deploy", Env: "prod", Action: "logs"})
	m.follow(ghost.ID)
	if r, _ := m.CustomRunOf(ctx, ghost.ID, 10); r.State != store.RunLost {
		t.Fatalf("ghost: %+v", r)
	}

	// The operator checks an env with its check action.
	if c, err := m.CheckEnv(ctx, "deploy", "prod"); err != nil || c.Error != "" || c.Output != "reached u@h" {
		t.Fatalf("check: %+v %v", c, err)
	}

	// Updated from its folder, it runs as it is there now; edited where it
	// is kept, it is not replaced unless forced.
	os.WriteFile(filepath.Join(d.src, "run"), []byte(strings.Replace(deployScript, `echo "reached $HOST"`, `echo "v2 reached $HOST"`, 1)), 0o755)
	if v, err := m.UpdateCustom(ctx, "deploy", api.CustomUpdate{}); err != nil || v.Unchanged {
		t.Fatalf("update: %+v %v", v, err)
	}
	if c, _ := m.CheckEnv(ctx, "deploy", "prod"); c.Output != "v2 reached u@h" {
		t.Fatalf("after the update: %+v", c)
	}
	if v, err := m.UpdateCustom(ctx, "deploy", api.CustomUpdate{}); err != nil || !v.Unchanged {
		t.Fatalf("update again: %+v %v", v, err)
	}
	os.WriteFile(filepath.Join(d.cfg, "services", "deploy", "notes"), []byte("mine"), 0o600)
	if _, err := m.UpdateCustom(ctx, "deploy", api.CustomUpdate{}); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("an edit was replaced: %v", err)
	}

	// Removed, it goes with its envs and secret only when forced.
	if err := m.RemoveCustom(ctx, "deploy", false); err == nil {
		t.Fatal("removed with its envs")
	}
	if err := m.RemoveCustom(ctx, "deploy", true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.registry().Get("deploy"); err == nil {
		t.Fatal("still served")
	}
	if _, err := m.store.Env("deploy", "prod"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("env: %v", err)
	}
	if _, err := cs.Read("deploy", "prod"); err == nil {
		t.Fatal("its secret is still there")
	}
	if _, err := os.Stat(filepath.Join(d.cfg, "services", "deploy")); err == nil {
		t.Fatal("its folder is still there")
	}
}

// A source is kept to install from again: once it has been read, and when
// a service is installed from it; the web is told of it, and forgetting it
// leaves what was installed from it.
func TestASourceIsKeptToInstallFromAgain(t *testing.T) {
	_, m, _ := verifyEnv(t, proxy.NewRegistry(mailproxy.Service{}))
	ctx := context.Background()
	d := newCustomDirs(t)
	m.SetCustom(d.config(t))
	root := filepath.Dir(d.src)

	if _, err := m.AddCustomSource(ctx, api.CustomSource{Source: filepath.Join(root, "nope")}); err == nil {
		t.Fatal("kept a folder that is not there")
	}
	if _, err := m.AddCustomSource(ctx, api.CustomSource{Source: root, GitEnv: "work"}); err == nil {
		t.Fatal("kept a folder with a git env")
	}
	got, err := m.AddCustomSource(ctx, api.CustomSource{Source: root})
	if err != nil || got.Source.Source != root || got.Source.Where != root || got.Source.Ref != "" ||
		len(got.Scan.Services) != 1 || got.Scan.Services[0].Name != "deploy" {
		t.Fatalf("added %+v, %v", got, err)
	}
	again, err := m.AddCustomSource(ctx, api.CustomSource{Source: root + "/"})
	if err != nil || again.Source.ID != got.Source.ID {
		t.Fatalf("kept twice: %+v, %v", again, err)
	}
	if _, err := m.InstallCustom(ctx, api.CustomInstall{CustomSource: api.CustomSource{Source: d.src}}); err != nil {
		t.Fatal(err)
	}
	srcs, err := m.CustomSources()
	if err != nil || len(srcs) != 2 || srcs[0].Source != root || srcs[1].Source != d.src {
		t.Fatalf("sources %+v, %v", srcs, err)
	}
	look, err := m.changeLooks(false)["custom"]()
	if parts, _ := look.([]any); err != nil || len(parts) != 3 {
		t.Fatalf("the web is not told of sources: %#v, %v", look, err)
	}

	if err := m.ForgetCustomSource(srcs[1].ID); err != nil {
		t.Fatal(err)
	}
	var he httpError
	if err := m.ForgetCustomSource(srcs[1].ID); !errors.As(err, &he) || he.code != http.StatusNotFound {
		t.Fatalf("forgot twice: %v", err)
	}
	if srcs, _ := m.CustomSources(); len(srcs) != 1 || srcs[0].ID != got.Source.ID {
		t.Fatalf("after forgetting: %+v", srcs)
	}
	if svcs, _ := m.CustomList(); len(svcs) != 1 || svcs[0].Name != "deploy" {
		t.Fatalf("forgetting its source took the service: %+v", svcs)
	}
}
