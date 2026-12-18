package customproxy

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BurntSushi/toml"

	"github.com/hongzio/psps/internal/proxy"
)

// ManifestFile is what makes a folder a service: it sits at the folder's
// top, beside usage/ (what the isolation is given) and the script.
const ManifestFile = "psps-service.toml"

// UsageDir is the folder whose files, and only those, go into the
// isolation: a skill, SKILL.md at its top, named as the service is.
const UsageDir = "usage"

// Bounds on what a manifest may ask for.
const (
	DefaultTimeout   = time.Minute
	MaxTimeout       = 6 * time.Hour
	DefaultMaxOutput = 1 << 20
	MinMaxOutput     = 1 << 10
	MaxMaxOutput     = 16 << 20
	maxSummary       = 300
	maxHelp          = 500
)

// Manifest is psps-service.toml: the service's name and what it is for,
// the variables its script is given (secrets kept in the credentials
// file, settings in the env's definition), the actions an agent may ask
// for, and the command that runs one.
type Manifest struct {
	Name     string   `toml:"name" json:"name"`
	Summary  string   `toml:"summary" json:"summary"`
	Secrets  []Var    `toml:"secret" json:"secrets,omitempty"`
	Settings []Var    `toml:"setting" json:"settings,omitempty"`
	Actions  []Action `toml:"action" json:"actions"`
	Run      Run      `toml:"run" json:"run"`
}

// Var is one variable the script is given. File: the value is written to
// a file only the run can read, for as long as it runs, and the variable
// holds the file's path (an SSH key, a known_hosts).
type Var struct {
	Env  string `toml:"env" json:"env"`
	Help string `toml:"help" json:"help,omitempty"`
	File bool   `toml:"file" json:"file,omitempty"`
	// A setting's Default is what an env left without it has; Optional
	// lets it be empty. A secret is always required.
	Default  string `toml:"default" json:"default,omitempty"`
	Optional bool   `toml:"optional" json:"optional,omitempty"`
}

// Action is one thing an agent may ask the service to do. Kind says
// whether it changes anything: an isolation is allowed its read actions
// when the service is turned on for it, and a write action only when the
// operator allows that one. Actions with the same Lock never run at the
// same time for one env.
type Action struct {
	Name      string `toml:"name" json:"name"`
	Help      string `toml:"help" json:"help,omitempty"`
	Kind      string `toml:"kind" json:"kind"`
	Timeout   string `toml:"timeout" json:"timeout,omitempty"`
	Lock      string `toml:"lock" json:"lock,omitempty"`
	MaxOutput string `toml:"max_output" json:"max_output,omitempty"`

	timeout   time.Duration
	maxOutput int64
}

const (
	Read  = "read"
	Write = "write"
)

// Limit is how long a run of the action may take.
func (a Action) Limit() time.Duration {
	if a.timeout > 0 {
		return a.timeout
	}
	// A manifest that came as JSON (the daemon's answer) was checked
	// where it was read, and keeps only what it says.
	if d, err := time.ParseDuration(a.Timeout); err == nil && d > 0 {
		return d
	}
	return DefaultTimeout
}

// OutputLimit is how much of each of stdout and stderr is kept.
func (a Action) OutputLimit() int64 {
	if a.maxOutput > 0 {
		return a.maxOutput
	}
	if n, ok := parseSize(a.MaxOutput); ok && n > 0 {
		return n
	}
	return DefaultMaxOutput
}

// Run is how an action runs: Command, with the action's name after it,
// in the service's folder.
type Run struct {
	Command []string `toml:"command" json:"command"`
}

var (
	envRE    = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	actionRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	lockRE   = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)
	sizeRE   = regexp.MustCompile(`^(\d+)\s*([KkMm]i?[Bb]?|[Bb]?)$`)
)

// reserved are variables a run is given by psps or the system, which a
// manifest cannot take over.
var reserved = []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "PWD", "LANG", "TERM", "IFS"}

// ParseManifest reads and checks psps-service.toml; where names it in what
// is said.
func ParseManifest(where string, b []byte) (Manifest, error) {
	var m Manifest
	if !utf8.Valid(b) {
		return m, proxy.Deny("%s is not UTF-8 text", where)
	}
	md, err := toml.Decode(string(b), &m)
	if err != nil {
		return m, proxy.Deny("%s is not TOML psps can read: %v", where, err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		var keys []string
		for _, k := range und {
			keys = append(keys, k.String())
		}
		return m, proxy.Deny("%s has %s, which psps does not know (a typo?)", where, strings.Join(keys, ", "))
	}
	return m, m.check(where)
}

func (m *Manifest) check(where string) error {
	bad := func(format string, a ...any) error {
		return proxy.Deny("%s: %s", where, fmt.Sprintf(format, a...))
	}
	if err := CheckName(m.Name); err != nil {
		return bad("%v", err)
	}
	m.Summary = strings.Join(strings.Fields(m.Summary), " ")
	switch {
	case m.Summary == "":
		return bad("summary says in one line what the service is for, and it is empty")
	case utf8.RuneCountInString(m.Summary) > maxSummary:
		return bad("summary is %d characters; up to %d", utf8.RuneCountInString(m.Summary), maxSummary)
	}
	seen := map[string]string{}
	for i := range m.Secrets {
		if err := m.Secrets[i].check("secret", seen); err != nil {
			return bad("%v", err)
		}
		if m.Secrets[i].Default != "" || m.Secrets[i].Optional {
			return bad("secret %s: a secret has no default and is never optional; make it a setting if it may be left out", m.Secrets[i].Env)
		}
	}
	for i := range m.Settings {
		if err := m.Settings[i].check("setting", seen); err != nil {
			return bad("%v", err)
		}
	}
	if len(m.Actions) == 0 {
		return bad("it has no [[action]]: an agent asks for an action by name, and the script is run with it")
	}
	names := map[string]bool{}
	for i := range m.Actions {
		a := &m.Actions[i]
		if !actionRE.MatchString(a.Name) {
			return bad("action %q: a name is lowercase letters, digits, - and _, starting with a letter, up to 32", a.Name)
		}
		if names[a.Name] {
			return bad("action %s is there twice", a.Name)
		}
		names[a.Name] = true
		a.Help = strings.Join(strings.Fields(a.Help), " ")
		if utf8.RuneCountInString(a.Help) > maxHelp {
			return bad("action %s: help is up to %d characters", a.Name, maxHelp)
		}
		switch a.Kind {
		case "":
			// Unsaid, it may change things: no isolation has it until the
			// operator allows it.
			a.Kind = Write
		case Read, Write:
		default:
			return bad("action %s: kind is read (changes nothing, allowed with the service) or write (allowed one by one), not %q", a.Name, a.Kind)
		}
		a.timeout = DefaultTimeout
		if a.Timeout != "" {
			d, err := time.ParseDuration(a.Timeout)
			if err != nil || d < time.Second || d > MaxTimeout {
				return bad("action %s: timeout is a duration from 1s to %s, as 90s or 20m, not %q", a.Name, MaxTimeout, a.Timeout)
			}
			a.timeout = d
		}
		a.maxOutput = DefaultMaxOutput
		if a.MaxOutput != "" {
			n, ok := parseSize(a.MaxOutput)
			if !ok || n < MinMaxOutput || n > MaxMaxOutput {
				return bad("action %s: max_output is a size from 1KiB to 16MiB, as 256KiB or 4MiB, not %q", a.Name, a.MaxOutput)
			}
			a.maxOutput = n
		}
		if a.Lock != "" && !lockRE.MatchString(a.Lock) {
			return bad("action %s: lock is a name of lowercase letters, digits, - and _, up to 32", a.Name)
		}
	}
	if len(m.Run.Command) == 0 || strings.TrimSpace(m.Run.Command[0]) == "" {
		return bad(`[run] command is what runs an action, as ["./run"]: the action's name is put after it`)
	}
	if c := m.Run.Command[0]; strings.Contains(c, "/") && !path.IsAbs(c) {
		if _, err := relPath(c); err != nil {
			return bad("[run] command: %v", err)
		}
	}
	return nil
}

func (v *Var) check(kind string, seen map[string]string) error {
	switch {
	case !envRE.MatchString(v.Env):
		return fmt.Errorf("%s %q: env is a variable's name, capitals, digits and _, starting with a capital, up to 64", kind, v.Env)
	case strings.HasPrefix(v.Env, "PSPS_"), strings.HasPrefix(v.Env, "DYLD_"), strings.HasPrefix(v.Env, "LC_"), slices.Contains(reserved, v.Env):
		return fmt.Errorf("%s %s: psps or the system sets that variable itself", kind, v.Env)
	case seen[v.Env] != "":
		return fmt.Errorf("%s %s: there is already a %s by that name", kind, v.Env, seen[v.Env])
	}
	seen[v.Env] = kind
	v.Help = strings.Join(strings.Fields(v.Help), " ")
	if utf8.RuneCountInString(v.Help) > maxHelp {
		return fmt.Errorf("%s %s: help is up to %d characters", kind, v.Env, maxHelp)
	}
	return nil
}

// relPath is p as a clean path inside the service's folder.
func relPath(p string) (string, error) {
	c := path.Clean(strings.TrimPrefix(p, "./"))
	if c == "." || c == ".." || strings.HasPrefix(c, "../") || path.IsAbs(c) {
		return "", fmt.Errorf("%q is not a path inside the service's folder", p)
	}
	return c, nil
}

func parseSize(s string) (int64, bool) {
	m := sizeRE.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, false
	}
	switch strings.ToLower(m[2][:min(1, len(m[2]))]) {
	case "k":
		n <<= 10
	case "m":
		n <<= 20
	}
	return n, true
}

// Action is the manifest's action called name.
func (m Manifest) Action(name string) (Action, bool) {
	for _, a := range m.Actions {
		if a.Name == name {
			return a, true
		}
	}
	return Action{}, false
}

// Reads are the actions that change nothing: what an isolation is
// allowed when the service is turned on for it without saying.
func (m Manifest) Reads() []string {
	var out []string
	for _, a := range m.Actions {
		if a.Kind == Read {
			out = append(out, a.Name)
		}
	}
	return out
}

// SecretField is the credentials file's field for a secret's variable:
// the file keeps its field names in lowercase.
func SecretField(env string) string { return strings.ToLower(env) }

// SecretNames are the fields of the service's credentials section.
func (m Manifest) SecretNames() []string {
	var out []string
	for _, s := range m.Secrets {
		out = append(out, SecretField(s.Env))
	}
	return out
}

// FileSecrets are the fields of the secrets handed over as files.
func (m Manifest) FileSecrets() []string {
	var out []string
	for _, s := range m.Secrets {
		if s.File {
			out = append(out, SecretField(s.Env))
		}
	}
	return out
}

// SettingFlag is a setting's CLI flag: HOST -> host, KNOWN_HOSTS ->
// known-hosts.
func SettingFlag(env string) string {
	return strings.ReplaceAll(strings.ToLower(env), "_", "-")
}
