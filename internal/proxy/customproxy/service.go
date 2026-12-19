// Package customproxy is the operator's own services: a folder with
// psps-service.toml, usage/SKILL.md and a script, installed from a folder
// of the Mac's or a GitHub repository (source.go). Each installed one is a
// service like psps's own: envs hold its settings, the credentials file its
// secrets, and an isolation it is exposed to gets its usage as a skill and
// may ask it for the actions the operator allows there.
//
//	isolation  curl "$PSPS_SVC_URL/deploy/prod/logs" --json '{"lines":200}'
//	             |  (the isolation's tunnel, mail's port, the agent's own address)
//	daemon     deploy is exposed here with env prod, and logs is allowed
//	Mac        ./run logs, in the service's folder, under sandbox-exec, the
//	           input on stdin, prod's settings and secrets in its
//	           environment; what it prints is the answer
//
// The script runs on the Mac, so it is trusted as anything the operator
// installs on the Mac is; what it is given is not: the input is the
// agent's, and reaches it on stdin, never through a shell. Secrets stay on
// the Mac, and are taken out of what the script prints before an agent
// sees it.
package customproxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/hongzio/psps/internal/creds"
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/proxy/mailproxy"
	"github.com/hongzio/psps/internal/shimproto"
	"github.com/hongzio/psps/internal/store"
)

// roots are the agent CLIs' user skill folders in the isolation, and
// skillPrefix what each service's usage folder there starts with.
var roots = []string{"/home/agent/.claude/skills", "/home/agent/.codex/skills"}

const skillPrefix = "psps-svc-"

// ActionsKey is the exposure setting listing the actions an isolation's
// agents may ask for.
const ActionsKey = "actions"

// URL is an agent's address for every custom service, on mail's port.
func URL(token string) string { return mailproxy.URL(token) + "/svc" }

// Service is one installed service, as kept in Dir.
type Service struct {
	Pkg    Package
	Dir    string
	Origin Origin
}

func (s *Service) Manifest() Manifest { return s.Pkg.Manifest }

func (s *Service) Name() string    { return s.Pkg.Manifest.Name }
func (s *Service) Ports() []int    { return nil }
func (s *Service) Summary() string { return s.Pkg.Manifest.Summary }

// Fields are its settings, by variable name.
func (s *Service) Fields() []proxy.Field {
	var out []proxy.Field
	for _, v := range s.Pkg.Manifest.Settings {
		help := v.Help
		if help == "" {
			help = "the script's " + v.Env
		}
		switch {
		case v.Default != "":
			help += fmt.Sprintf(" (default: %s)", v.Default)
		case v.Optional:
			help += " (may be left empty)"
		}
		f := proxy.Field{Key: v.Env, Kind: proxy.String, Flag: SettingFlag(v.Env), Metavar: "VALUE", Help: help}
		if v.File {
			f.Multiline, f.Metavar = true, "TEXT|@FILE"
			f.Help += "; the script gets it as a file, whose path is $" + v.Env
		}
		out = append(out, f)
	}
	return out
}

// Settings: which actions an isolation's agents may ask for.
func (s *Service) Settings() []proxy.Field {
	var names, reads []string
	for _, a := range s.Pkg.Manifest.Actions {
		names = append(names, a.Name)
	}
	reads = s.Pkg.Manifest.Reads()
	def := "none"
	if len(reads) > 0 {
		def = strings.Join(reads, ",")
	}
	return []proxy.Field{{Key: ActionsKey, Kind: proxy.List, Flag: "actions", Clear: "no-actions", Metavar: "ACTION",
		Choices: names, Help: "the actions this isolation's agents may run, replacing the list (default when first exposed: the read ones, " + def + ")"}}
}

// Normalize fills in the settings' defaults and refuses an env missing one
// it needs.
func (s *Service) Normalize(name string, env map[string]any) ([]string, error) {
	var missing []string
	for _, v := range s.Pkg.Manifest.Settings {
		val, _ := env[v.Env].(string)
		if strings.TrimSpace(val) == "" {
			switch {
			case v.Default != "":
				env[v.Env] = v.Default
			case v.Optional:
				env[v.Env] = ""
			default:
				missing = append(missing, "--"+SettingFlag(v.Env))
			}
		}
	}
	if len(missing) > 0 {
		return nil, proxy.Deny("%s needs %s (psps env help %s)", s.Name(), strings.Join(missing, ", "), s.Name())
	}
	return nil, nil
}

// NormalizeSettings keeps the actions allowed as they are said, and first
// the read ones: what the operator sees ticked is what is allowed, and an
// action a later version adds is not allowed until the operator says.
func (s *Service) NormalizeSettings(settings map[string]any) error {
	if _, ok := settings[ActionsKey]; !ok {
		reads := s.Pkg.Manifest.Reads()
		if reads == nil {
			reads = []string{}
		}
		settings[ActionsKey] = reads
	}
	return nil
}

// Allowed is the actions isolation v may run, of those the service has now.
func (s *Service) Allowed(v proxy.View) []string {
	var st struct {
		Actions *[]string `json:"actions"`
	}
	v.Settings(&st)
	if st.Actions == nil {
		return s.Pkg.Manifest.Reads()
	}
	var out []string
	for _, a := range *st.Actions {
		if _, ok := s.Pkg.Manifest.Action(a); ok && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

func (s *Service) TokenKeys(store.Exposure) []string { return nil }

// Workspace is the service's usage, in both CLIs' skill folders, its
// SKILL.md ending with what psps says of this isolation: its envs, the
// actions allowed here and how to ask.
func (s *Service) Workspace(v proxy.View) (proxy.Workspace, error) {
	var ws proxy.Workspace
	name := s.Name()
	for _, root := range roots {
		for _, f := range s.Pkg.Usage.Files {
			content := f.Content
			if f.Path == "SKILL.md" {
				content = append(append([]byte(nil), content...), []byte(s.here(v))...)
			}
			mode := uint32(0o644)
			if f.Exec {
				mode = 0o755
			}
			sf := shimproto.SyncFile{Path: path.Join(root, skillPrefix+name, f.Path), Mode: mode, Agent: true}
			if f.Text() {
				sf.Content = string(content)
			} else {
				sf.Content, sf.Base64 = base64.StdEncoding.EncodeToString(content), true
			}
			ws.Files = append(ws.Files, sf)
		}
	}
	return ws, nil
}

// here is the part of SKILL.md psps writes for isolation v.
func (s *Service) here(v proxy.View) string {
	name := s.Name()
	var b strings.Builder
	fmt.Fprintf(&b, "\n\n## In this isolation (written by psps)\n\n")
	fmt.Fprintf(&b, "psps runs %s's script on the operator's Mac, with credentials you never see. Ask it for an action with the action's input as JSON:\n\n", name)
	env := v.Exposure.Default
	if env == "" {
		env = "ENV"
	}
	fmt.Fprintf(&b, "    curl -sS \"$PSPS_SVC_URL/%s/%s/ACTION\" --json '{...}'\n\n", name, env)
	b.WriteString("The answer is JSON: `state` (done, failed, timeout, cancelled, or running), `exit_code`, `stdout`, `stderr`. ")
	b.WriteString("psps waits up to 90 seconds (`?wait=SECONDS`, up to 540); an action still running then answers with its `run` number: wait for it again, as often as it takes, with `curl -sS \"$PSPS_SVC_URL/runs/N?wait=100\"`. ")
	b.WriteString("It keeps running whether or not you wait, so do not ask for a write action again because an answer is slow: wait for the run instead.\n\n")
	var envs []string
	for _, n := range v.Exposure.Envs {
		if _, ok := v.Envs[n]; !ok {
			continue
		}
		if n == v.Exposure.Default {
			n += " (default)"
		}
		envs = append(envs, n)
	}
	if len(envs) == 0 {
		b.WriteString("Envs here: none yet; the operator has not given this isolation one.\n")
	} else {
		fmt.Fprintf(&b, "Envs here: %s.\n", strings.Join(envs, ", "))
	}
	allowed := s.Allowed(v)
	b.WriteString("\nActions:\n")
	for _, a := range s.Pkg.Manifest.Actions {
		state := a.Kind
		if !slices.Contains(allowed, a.Name) {
			state += ", not allowed here: the operator allows it with `psps iso expose ISOLATION " + name + " --actions ...`"
		}
		fmt.Fprintf(&b, "- `%s` (%s, up to %s)", a.Name, state, a.Limit())
		if a.Help != "" {
			fmt.Fprintf(&b, ": %s", a.Help)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// Managed is its usage folders, for a shim too old to prune.
func (s *Service) Managed() []string {
	var out []string
	for _, r := range roots {
		out = append(out, r+"/"+skillPrefix+s.Name())
	}
	return out
}

// Prune: whatever of these folders the workspace does not write goes, so
// a service removed takes its usage with it.
func (s *Service) Prune() []string { return Prune() }

// Prune is every installed service's usage folders.
func Prune() []string {
	out := make([]string, len(roots))
	for i, r := range roots {
		out[i] = r + "/" + skillPrefix
	}
	return out
}

func (s *Service) New(proxy.Host) proxy.Instance { return noInstance{} }

type noInstance struct{}

func (noInstance) Serve(port int, l net.Listener) error {
	l.Close()
	return fmt.Errorf("custom services have no port of their own (%d)", port)
}

// Check is the daemon's: it runs the service's check action.
func (s *Service) Check(context.Context, string, json.RawMessage, *creds.Store) (string, error) {
	return "", fmt.Errorf("%s is checked by the daemon", s.Name())
}

// Refusals: an address that is no agent's.
func (s *Service) Refusals(proxy.View) []proxy.Refusal {
	return []proxy.Refusal{{What: "a wrong service token", Port: mailproxy.Port, Method: "GET", Path: "/a/" + proxy.WrongToken + "/svc",
		Status: http.StatusForbidden, Want: "not the address of an agent"}}
}

// Encode and Decode are how a secret is kept in the credentials file,
// which holds one line per value: a key spans lines.
func Encode(v string) string { return "b64:" + base64.StdEncoding.EncodeToString([]byte(v)) }

func Decode(v string) string {
	if rest, ok := strings.CutPrefix(v, "b64:"); ok {
		if b, err := base64.StdEncoding.DecodeString(rest); err == nil {
			return string(b)
		}
	}
	return v
}
