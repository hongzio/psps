package customproxy

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/store"
)

const deployManifest = `
name = "deploy"
summary = "deploys to a server over SSH and reads its logs"

[[secret]]
env = "SSH_KEY"
file = true
help = "the deploy account's private key"

[[setting]]
env = "HOST"
help = "user@host"

[[setting]]
env = "PORT"
default = "22"

[[action]]
name = "logs"
kind = "read"
timeout = "2m"

[[action]]
name = "deploy"
kind = "write"
timeout = "20m"
lock = "deploy"
max_output = "256KiB"

[run]
command = ["./run"]
`

const usage = "---\nname: deploy\ndescription: Deploys and reads logs through psps.\n---\n\nAsk for logs first.\n"

// writeService makes a service folder: the manifest, usage/SKILL.md and an
// executable run script.
func writeService(t *testing.T, dir, manifest, skill, script string) {
	t.Helper()
	os.MkdirAll(filepath.Join(dir, UsageDir), 0o755)
	if err := os.WriteFile(filepath.Join(dir, ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, UsageDir, "SKILL.md"), []byte(skill), 0o644)
	os.WriteFile(filepath.Join(dir, "run"), []byte(script), 0o755)
}

func TestAManifestIsCheckedAsItIsRead(t *testing.T) {
	m, err := ParseManifest("m", []byte(deployManifest))
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := m.Action("deploy"); a.Limit() != 20*time.Minute || a.OutputLimit() != 256<<10 || a.Lock != "deploy" {
		t.Fatalf("deploy = %+v", a)
	}
	if a, _ := m.Action("logs"); a.OutputLimit() != DefaultMaxOutput {
		t.Fatalf("logs = %+v", a)
	}
	if !slices.Equal(m.Reads(), []string{"logs"}) || !slices.Equal(m.FileSecrets(), []string{"ssh_key"}) {
		t.Fatalf("reads %v, files %v", m.Reads(), m.FileSecrets())
	}
	for why, bad := range map[string]string{
		"a typo":                 strings.Replace(deployManifest, "timeout = \"2m\"", "timout = \"2m\"", 1),
		"no action":              "name = \"x\"\nsummary = \"s\"\n[run]\ncommand = [\"./run\"]\n",
		"no command":             "name = \"x\"\nsummary = \"s\"\n[[action]]\nname = \"a\"\n",
		"a psps variable":        strings.Replace(deployManifest, `env = "HOST"`, `env = "PSPS_HOST"`, 1),
		"PATH":                   strings.Replace(deployManifest, `env = "HOST"`, `env = "PATH"`, 1),
		"a lowercase variable":   strings.Replace(deployManifest, `env = "HOST"`, `env = "host"`, 1),
		"one name twice":         strings.Replace(deployManifest, `env = "HOST"`, `env = "SSH_KEY"`, 1),
		"an unknown kind":        strings.Replace(deployManifest, `kind = "read"`, `kind = "safe"`, 1),
		"a day-long timeout":     strings.Replace(deployManifest, `timeout = "2m"`, `timeout = "24h"`, 1),
		"a huge output":          strings.Replace(deployManifest, `"256KiB"`, `"1GiB"`, 1),
		"a command outside":      strings.Replace(deployManifest, `"./run"`, `"../run"`, 1),
		"psps's own name":        strings.Replace(deployManifest, `name = "deploy"`, `name = "runs"`, 1),
		"an optional secret":     strings.Replace(deployManifest, "file = true\nhelp", "optional = true\nhelp", 1),
		"an action with a slash": strings.Replace(deployManifest, `name = "logs"`, `name = "logs/x"`, 1),
	} {
		if _, err := ParseManifest("m", []byte(bad)); err == nil {
			t.Errorf("%s was taken", why)
		}
	}
	// Unsaid, an action may change things.
	m, err = ParseManifest("m", []byte(strings.Replace(deployManifest, "kind = \"read\"\n", "", 1)))
	if err != nil || len(m.Reads()) != 0 {
		t.Fatalf("reads %v, %v", m.Reads(), err)
	}
}

func TestAServiceFolderIsCheckedWhole(t *testing.T) {
	dir := t.TempDir()
	writeService(t, dir, deployManifest, usage, "#!/bin/sh\n")
	pk, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if pk.Manifest.Name != "deploy" || len(pk.Usage.Files) != 1 || pk.Digest == "" {
		t.Fatalf("pk = %+v", pk)
	}

	os.Chmod(filepath.Join(dir, "run"), 0o644)
	if _, err := LoadDir(dir); err == nil || !strings.Contains(err.Error(), "not executable") {
		t.Fatalf("a script that cannot run: %v", err)
	}
	os.Chmod(filepath.Join(dir, "run"), 0o755)

	os.WriteFile(filepath.Join(dir, UsageDir, "SKILL.md"), []byte(strings.Replace(usage, "name: deploy", "name: other", 1)), 0o644)
	if _, err := LoadDir(dir); err == nil {
		t.Fatal("a usage named otherwise was taken")
	}
	os.WriteFile(filepath.Join(dir, UsageDir, "SKILL.md"), []byte(usage), 0o644)

	os.Symlink("/etc/passwd", filepath.Join(dir, "passwd"))
	if _, err := LoadDir(dir); err == nil || !strings.Contains(err.Error(), "is a link") {
		t.Fatalf("a link: %v", err)
	}
	os.Remove(filepath.Join(dir, "passwd"))

	os.RemoveAll(filepath.Join(dir, UsageDir))
	if _, err := LoadDir(dir); err == nil || !strings.Contains(err.Error(), "usage/SKILL.md") {
		t.Fatalf("no usage: %v", err)
	}
}

func TestAFolderIsScannedForServices(t *testing.T) {
	root := t.TempDir()
	writeService(t, filepath.Join(root, "services", "deploy"), deployManifest, usage, "#!/bin/sh\n")
	writeService(t, filepath.Join(root, "services", "broken"), "name = \"broken\"\n", "", "")
	writeService(t, filepath.Join(root, "node_modules", "x"), deployManifest, usage, "#!/bin/sh\n")
	f := Fetcher{Protected: []string{filepath.Join(root, "psps")}}
	src, err := f.Open(t.Context(), root, "", "")
	if err != nil {
		t.Fatal(err)
	}
	found, err := src.Scan(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 2 {
		t.Fatalf("found %+v", found)
	}
	got, err := Pick(src.Where(), found, "deploy")
	if err != nil || got.Error != "" {
		t.Fatalf("pick: %+v %v", got, err)
	}
	if _, err := Pick(src.Where(), found, "nope"); err == nil || !strings.Contains(err.Error(), "it has: broken, deploy") {
		t.Fatalf("pick nope: %v", err)
	}
	pk, o, err := src.Fetch(t.Context(), got.Where)
	if err != nil || o.Path != got.Where || o.Digest != pk.Digest {
		t.Fatalf("fetch: %+v %v", o, err)
	}
	keep := t.TempDir()
	if err := Install(keep, pk); err != nil {
		t.Fatal(err)
	}
	again, err := LoadDir(filepath.Join(keep, "deploy"))
	if err != nil || again.Digest != pk.Digest {
		t.Fatalf("kept copy: %v (digest %s, was %s)", err, again.Digest, pk.Digest)
	}

	os.MkdirAll(filepath.Join(root, "psps"), 0o700)
	if _, err := f.Open(t.Context(), filepath.Join(root, "psps"), "", ""); err == nil {
		t.Fatal("psps's own folder was a source")
	}
	if _, err := f.Open(t.Context(), "relative/dir", "", ""); err == nil {
		t.Fatal("a relative folder was a source")
	}
}

func TestAnIsolationIsToldWhatItMayAsk(t *testing.T) {
	dir := t.TempDir()
	writeService(t, dir, deployManifest, usage, "#!/bin/sh\n")
	pk, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{Pkg: pk, Dir: dir}
	settings := map[string]any{}
	s.NormalizeSettings(settings)
	if !slices.Equal(settings[ActionsKey].([]string), []string{"logs"}) {
		t.Fatalf("default actions %v", settings[ActionsKey])
	}
	b, _ := json.Marshal(settings)
	v := proxy.View{Enabled: true, Exposure: store.Exposure{Envs: []string{"prod", "gone"}, Default: "prod", Settings: b},
		Envs: map[string]json.RawMessage{"prod": json.RawMessage(`{}`)}}
	ws, err := s.Workspace(v)
	if err != nil {
		t.Fatal(err)
	}
	if len(ws.Files) != 2 || ws.Files[0].Path != "/home/agent/.claude/skills/psps-svc-deploy/SKILL.md" {
		t.Fatalf("files %+v", ws.Files)
	}
	body := ws.Files[0].Content
	for _, want := range []string{"Envs here: prod (default).", "`logs` (read, up to 2m0s)", "`deploy` (write, not allowed here", `"$PSPS_SVC_URL/deploy/prod/ACTION"`} {
		if !strings.Contains(body, want) {
			t.Errorf("SKILL.md lacks %q:\n%s", want, body)
		}
	}
	env := map[string]any{"HOST": "u@h"}
	if _, err := s.Normalize("prod", env); err != nil || env["PORT"] != "22" {
		t.Fatalf("normalize: %v %v", env, err)
	}
	if _, err := s.Normalize("prod", map[string]any{}); err == nil || !strings.Contains(err.Error(), "--host") {
		t.Fatalf("missing host: %v", err)
	}
}

// superviseIn runs spec as the daemon has it run, in this process, with the
// lock held as the daemon hands it over.
func superviseIn(t *testing.T, spec Spec, input string) Result {
	t.Helper()
	os.MkdirAll(spec.Dir, 0o700)
	os.WriteFile(filepath.Join(spec.Dir, InputFile), []byte(input), 0o600)
	lock, err := os.OpenFile(filepath.Join(spec.Dir, LockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
	b, _ := json.Marshal(spec)
	if err := Supervise(bytes.NewReader(b), lock); err != nil {
		t.Fatal(err)
	}
	res, ok := ReadResult(spec.Dir)
	if !ok {
		t.Fatal("no result")
	}
	return res
}

func read(t *testing.T, dir, name string) string {
	b, _ := os.ReadFile(filepath.Join(dir, name))
	return string(b)
}

func TestARunGetsItsInputAndSecretsAndLeavesNoneBehind(t *testing.T) {
	pkg := t.TempDir()
	run := filepath.Join(t.TempDir(), "1")
	key := "-----BEGIN KEY-----\nAAAAB3NzaC1yc2EAAAADAQABAAABAQC0secretline\n-----END KEY-----"
	script := `#!/bin/sh
echo "action=$1 host=$HOST"
cat
echo "token=$TOKEN"
cat "$SSH_KEY"
ls "$(dirname "$SSH_KEY")" >&2
exit 3
`
	os.WriteFile(filepath.Join(pkg, "run"), []byte(script), 0o755)
	res := superviseIn(t, Spec{ID: 1, Dir: run, Pkg: pkg, Argv: []string{"./run", "deploy"}, Timeout: time.Minute, MaxOutput: 1 << 20,
		Env:    []string{"PATH=/usr/bin:/bin", "HOST=u@h", "TOKEN=tok-123456", "SSH_KEY=" + filepath.Join(run, SecretsDir, "SSH_KEY")},
		Files:  map[string]string{"SSH_KEY": key},
		Redact: RedactValues([]string{"tok-123456", key}),
	}, `{"ref":"v1"}`)
	if res.Exit != 3 || res.Error != "" {
		t.Fatalf("result %+v", res)
	}
	out := read(t, run, StdoutFile)
	for _, want := range []string{"action=deploy host=u@h", `{"ref":"v1"}`, "token=" + Redacted + "\n" + Redacted} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "secretline") || strings.Contains(out, "tok-123456") {
		t.Errorf("a secret was left in:\n%s", out)
	}
	if !strings.Contains(read(t, run, StderrFile), "SSH_KEY") {
		t.Errorf("stderr: %s", read(t, run, StderrFile))
	}
	for _, d := range []string{SecretsDir, TmpDir} {
		if _, err := os.Stat(filepath.Join(run, d)); err == nil {
			t.Errorf("%s was left behind", d)
		}
	}
	if Held(run) {
		t.Error("the lock is held after the run")
	}
}

func TestARunIsHeldToItsLimits(t *testing.T) {
	pkg := t.TempDir()
	os.WriteFile(filepath.Join(pkg, "run"), []byte("#!/bin/sh\nhead -c 5000 /dev/zero | tr '\\0' x\ntrap 'echo bye; exit 9' TERM\nsleep 30 & wait\n"), 0o755)
	run := filepath.Join(t.TempDir(), "2")
	began := time.Now()
	res := superviseIn(t, Spec{ID: 2, Dir: run, Pkg: pkg, Argv: []string{"./run", "x"}, Timeout: time.Second, MaxOutput: 1024, Env: []string{"PATH=/usr/bin:/bin"}}, "")
	// Its TERM trap still prints, past the limit.
	if !res.TimedOut || res.Exit != 9 || res.OutCut != int64(5000+len("bye\n")-1024) || time.Since(began) > 8*time.Second {
		t.Fatalf("result %+v after %s", res, time.Since(began))
	}
	if n := len(read(t, run, StdoutFile)); n != 1024 {
		t.Fatalf("kept %d bytes", n)
	}

	// Cancelled: the daemon leaves a file.
	run = filepath.Join(t.TempDir(), "3")
	go func() {
		time.Sleep(500 * time.Millisecond)
		os.WriteFile(filepath.Join(run, CancelFile), nil, 0o600)
	}()
	res = superviseIn(t, Spec{ID: 3, Dir: run, Pkg: pkg, Argv: []string{"./run", "x"}, Timeout: time.Minute, MaxOutput: 1 << 20, Env: []string{"PATH=/usr/bin:/bin"}}, "")
	if !res.Cancelled || res.TimedOut {
		t.Fatalf("cancelled: %+v", res)
	}

	// Something left running in the background does not hold the run.
	os.WriteFile(filepath.Join(pkg, "bg"), []byte("#!/bin/sh\n(sleep 30; echo late) &\necho now\n"), 0o755)
	run = filepath.Join(t.TempDir(), "4")
	began = time.Now()
	res = superviseIn(t, Spec{ID: 4, Dir: run, Pkg: pkg, Argv: []string{"./bg"}, Timeout: time.Minute, MaxOutput: 1 << 20, Env: []string{"PATH=/usr/bin:/bin"}}, "")
	if res.Exit != 0 || time.Since(began) > 8*time.Second || strings.TrimSpace(read(t, run, StdoutFile)) != "now" {
		t.Fatalf("background: %+v after %s: %q", res, time.Since(began), read(t, run, StdoutFile))
	}
}

func TestTheSandboxKeepsPspsFoldersFromTheScript(t *testing.T) {
	if _, err := exec.LookPath(SandboxExec); err != nil {
		t.Skip("no sandbox-exec")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	psps := filepath.Join(root, "psps")
	pkg := filepath.Join(psps, "services", "deploy")
	state := filepath.Join(psps, "state", "deploy", "prod")
	run := filepath.Join(psps, "runs", "5")
	for _, d := range []string{pkg, state} {
		os.MkdirAll(d, 0o700)
	}
	os.WriteFile(filepath.Join(psps, "credentials"), []byte("secret"), 0o600)
	script := `#!/bin/sh
cat "$1" && echo "READ CREDENTIALS"
echo x > run.new && echo "WROTE PACKAGE"
echo kept > "$PSPS_STATE_DIR/f" && cat "$PSPS_STATE_DIR/f"
echo t > "$TMPDIR/t" && echo tmp ok
cat "$SSH_KEY"
`
	os.WriteFile(filepath.Join(pkg, "run"), []byte(script), 0o755)
	prof := Profile([]string{psps}, []string{pkg, filepath.Join(run, SecretsDir)}, []string{state, filepath.Join(run, TmpDir)})
	res := superviseIn(t, Spec{ID: 5, Dir: run, Pkg: pkg, Argv: []string{"./run", filepath.Join(psps, "credentials")}, Timeout: time.Minute, MaxOutput: 1 << 20, Profile: prof,
		Env:   []string{"PATH=/usr/bin:/bin", "PSPS_STATE_DIR=" + state, "TMPDIR=" + filepath.Join(run, TmpDir), "SSH_KEY=" + filepath.Join(run, SecretsDir, "SSH_KEY")},
		Files: map[string]string{"SSH_KEY": "the-key"}}, "")
	out, errOut := read(t, run, StdoutFile), read(t, run, StderrFile)
	if strings.Contains(out, "READ CREDENTIALS") || strings.Contains(out, "WROTE PACKAGE") {
		t.Fatalf("the sandbox let it through: %+v\n%s\n%s", res, out, errOut)
	}
	for _, want := range []string{"kept", "tmp ok", "the-key"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q: %s\n%s", want, out, errOut)
		}
	}
}

// A manifest that came as JSON, as the CLI gets it from the daemon, says
// the same limits.
func TestAManifestsLimitsSurviveJSON(t *testing.T) {
	m, err := ParseManifest("x", []byte("name = \"x\"\nsummary = \"x\"\n[[action]]\nname = \"a\"\ntimeout = \"20m\"\nmax_output = \"4MiB\"\n[[action]]\nname = \"b\"\n[run]\ncommand = [\"/bin/echo\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	var back Manifest
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	for i, want := range []struct {
		limit time.Duration
		out   int64
	}{{20 * time.Minute, 4 << 20}, {DefaultTimeout, DefaultMaxOutput}} {
		for _, a := range []Action{m.Actions[i], back.Actions[i]} {
			if a.Limit() != want.limit || a.OutputLimit() != want.out {
				t.Errorf("%s: %s %d, want %s %d", a.Name, a.Limit(), a.OutputLimit(), want.limit, want.out)
			}
		}
	}
}
