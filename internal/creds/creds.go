// Package creds is the one file every credential proxy reads its secrets
// from: an INI whose sections are `[<service> <env>]`, the same pair the
// env registry is keyed by, so "which secret does prod Datadog use" has one
// answer on the host. The format is isolate's, so a file can move between
// the two.
//
// It is read per request and never cached: rotating a secret takes effect on
// the next call, and no second copy lives in any process's memory longer
// than a request. A file group or other can read is refused, with the chmod
// spelled out, rather than repaired — silently fixing it would hide that the
// secret sat exposed.
package creds

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// Fields is what each service's section must hold.
var Fields = map[string][]string{
	"pg":         {"password"},
	"datadog":    {"api_key", "app_key"},
	"slack":      {"token"},
	"clickhouse": {"user", "password"},
	"grafana":    {"token"},
	"notion":     {"client_id", "refresh_token"},
	"linear":     {"client_id", "refresh_token"},
	"kis":        {"appkey", "appsecret"},
	// git's is optional: an env with a token command needs none.
	"git": {"token"},
	// Agent CLI accounts (a Claude token, an API key), by account name.
	"account": {"token"},
}

// Optional fields are kept when present and never demanded: notion's and
// linear's access tokens are minted from the refresh token whenever they
// are missing or stale, and kis's from the app key, kept because KIS
// messages the account holder for each one it issues.
var Optional = map[string][]string{
	"notion": {"access_token", "expires_at"},
	"linear": {"access_token", "expires_at"},
	"kis":    {"access_token", "expires_at"},
}

// LoginServices have sections written by a browser login rather than by
// hand, so the fix a refusal names is the login.
var LoginServices = map[string]bool{"notion": true, "linear": true}

// added holds the fields of services that come and go while the daemon
// runs (custom services, installed by the operator), beside Fields.
var added = struct {
	sync.RWMutex
	fields map[string][]string
}{fields: map[string][]string{}}

// Add says what the section of a service psps does not ship must hold; no
// fields, and it keeps none.
func Add(service string, fields []string) {
	added.Lock()
	defer added.Unlock()
	if len(fields) == 0 {
		delete(added.fields, service)
		return
	}
	added.fields[service] = append([]string(nil), fields...)
}

// Drop forgets a service Add described.
func Drop(service string) {
	added.Lock()
	defer added.Unlock()
	delete(added.fields, service)
}

// FieldsOf is what service's section must hold, and whether it keeps one:
// Fields for psps's own services, what Add said for the others.
func FieldsOf(service string) ([]string, bool) {
	if f, ok := Fields[service]; ok {
		return f, true
	}
	added.RLock()
	defer added.RUnlock()
	f, ok := added.fields[service]
	return f, ok
}

// Denied is a refusal whose Reason is fit to show the operator — and the
// agent, through a proxy's error — as the exact fix.
type Denied struct{ Reason string }

func (d *Denied) Error() string { return d.Reason }

type Store struct {
	Path string
	// KeyPath is the key the file's values are sealed with, kept outside
	// the file's directory (see seal.go).
	KeyPath string
	mu      sync.Mutex
}

func section(service, env string) string { return service + " " + env }

// Stanza is the edit that fixes a refusal, which is also what `psps env
// secret` writes.
func (s *Store) Stanza(service, env string) string {
	if LoginServices[service] {
		return fmt.Sprintf("run `psps env secret %s %s` to log in in the browser (it writes [%s] in %s)",
			service, env, section(service, env), s.Path)
	}
	var lines []string
	fields, _ := FieldsOf(service)
	for _, f := range fields {
		lines = append(lines, f+" = <"+f+">")
	}
	return fmt.Sprintf("add to %s (mode 0600):\n[%s]\n%s\nor run `psps env secret %s %s`",
		s.Path, section(service, env), strings.Join(lines, "\n"), service, env)
}

type file struct {
	order    []string
	sections map[string]map[string]string
	keys     map[string][]string // key order per section, for stable writes
}

// load reads the file with its sealed values opened.
func (s *Store) load() (*file, error) {
	f, err := s.loadRaw()
	if err != nil {
		return nil, err
	}
	if err := s.unseal(f); err != nil {
		return nil, err
	}
	return f, nil
}

// loadRaw reads the file as written, sealed values still sealed.
func (s *Store) loadRaw() (*file, error) {
	st, err := os.Stat(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err != nil {
		return nil, &Denied{fmt.Sprintf("cannot read %s: %v", s.Path, err)}
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, &Denied{fmt.Sprintf("%s is readable by group or other; it holds live credentials — run `chmod 600 %s`", s.Path, s.Path)}
	}
	f, err := os.Open(s.Path)
	if err != nil {
		return nil, &Denied{fmt.Sprintf("cannot read %s: %v", s.Path, err)}
	}
	defer f.Close()
	out, err := parse(bufio.NewScanner(f))
	if err != nil {
		return nil, &Denied{fmt.Sprintf("%s is not parseable: %v", s.Path, err)}
	}
	return out, nil
}

// parse reads the INI subset Python's configparser writes and accepts:
// `[section]`, `key = value` or `key: value`, # and ; comments, keys
// case-folded, indented continuation lines. Values are opaque — no
// interpolation, so a % in a password is just a %.
func parse(sc *bufio.Scanner) (*file, error) {
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	f := &file{sections: map[string]map[string]string{}, keys: map[string][]string{}}
	cur, lastKey := "", ""
	for n := 1; sc.Scan(); n++ {
		raw := sc.Text()
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			lastKey = ""
			continue
		}
		if raw[0] == ' ' || raw[0] == '\t' {
			if cur == "" || lastKey == "" {
				return nil, fmt.Errorf("line %d: continuation without a key", n)
			}
			f.sections[cur][lastKey] += "\n" + line
			continue
		}
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") {
				return nil, fmt.Errorf("line %d: unterminated section header", n)
			}
			cur = line[1 : len(line)-1]
			if _, dup := f.sections[cur]; dup {
				return nil, fmt.Errorf("line %d: section [%s] appears twice", n, cur)
			}
			f.sections[cur] = map[string]string{}
			f.order = append(f.order, cur)
			lastKey = ""
			continue
		}
		if cur == "" {
			return nil, fmt.Errorf("line %d: a value outside any section", n)
		}
		i := strings.IndexAny(line, "=:")
		if i <= 0 {
			return nil, fmt.Errorf("line %d: expected key = value", n)
		}
		key := strings.ToLower(strings.TrimSpace(line[:i]))
		if _, dup := f.sections[cur][key]; dup {
			return nil, fmt.Errorf("line %d: %s appears twice in [%s]", n, key, cur)
		}
		f.sections[cur][key] = strings.TrimSpace(line[i+1:])
		f.keys[cur] = append(f.keys[cur], key)
		lastKey = key
	}
	return f, sc.Err()
}

// Read returns every field the service needs, plus any optional ones
// present, or a Denied carrying the exact edit.
func (s *Store) Read(service, env string) (map[string]string, error) {
	f, err := s.load()
	if errors.Is(err, os.ErrNotExist) {
		return nil, &Denied{fmt.Sprintf("no credentials file at %s; %s", s.Path, s.Stanza(service, env))}
	}
	if err != nil {
		return nil, err
	}
	sec, ok := f.sections[section(service, env)]
	if !ok {
		return nil, &Denied{fmt.Sprintf("%s has no [%s] section; %s", s.Path, section(service, env), s.Stanza(service, env))}
	}
	values := map[string]string{}
	var missing []string
	fields, _ := FieldsOf(service)
	for _, k := range fields {
		if v := strings.TrimSpace(sec[k]); v != "" {
			values[k] = v
		} else {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return nil, &Denied{fmt.Sprintf("[%s] in %s is missing %s; %s", section(service, env), s.Path,
			strings.Join(missing, " and "), s.Stanza(service, env))}
	}
	for _, k := range Optional[service] {
		if v := strings.TrimSpace(sec[k]); v != "" {
			values[k] = v
		}
	}
	return values, nil
}

// Status says which of the service's required fields are set, without
// returning any value: what a settings screen may show.
func (s *Store) Status(service, env string) (missing []string, err error) {
	fields, _ := FieldsOf(service)
	f, err := s.load()
	if errors.Is(err, os.ErrNotExist) {
		return fields, nil
	}
	if err != nil {
		return nil, err
	}
	sec := f.sections[section(service, env)]
	for _, k := range fields {
		if strings.TrimSpace(sec[k]) == "" {
			missing = append(missing, k)
		}
	}
	return missing, nil
}

// Write replaces one section (nil values removes it), creating the file
// 0600 from its first byte. It is written beside and renamed over, so a
// proxy reading per request never sees half a file.
func (s *Store) Write(service, env string, values map[string]string) error {
	for k, v := range values {
		if strings.ContainsAny(k, "=:[]\n\r") || strings.TrimSpace(k) != k || k == "" {
			return &Denied{fmt.Sprintf("%q is not a usable credential field name", k)}
		}
		if strings.ContainsAny(v, "\n\r") || strings.TrimSpace(v) != v {
			return &Denied{fmt.Sprintf("the value for %s has a line break or surrounding spaces; the credentials file cannot hold that", k)}
		}
	}
	return s.update(true, func(f *file) error {
		name := section(service, env)
		if _, ok := f.sections[name]; !ok && values != nil {
			f.order = append(f.order, name)
		}
		if values == nil {
			delete(f.sections, name)
			return nil
		}
		f.sections[name] = values
		keys := make([]string, 0, len(values))
		for k := range values {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		f.keys[name] = keys
		return nil
	})
}

// Rename moves the section of env to the name to, where it stood in the
// file. One for to already there (a secret left by a removed env) is
// refused, not taken over or replaced. Without a file, or a section, there
// is nothing to move.
func (s *Store) Rename(service, env, to string) error {
	err := s.update(false, func(f *file) error {
		from, name := section(service, env), section(service, to)
		if _, ok := f.sections[name]; ok {
			return &Denied{fmt.Sprintf("%s already has a [%s] section, a secret left by an env that was removed; `psps env secret %s %s --clear` deletes it", s.Path, name, service, to)}
		}
		vals, ok := f.sections[from]
		if !ok {
			return nil
		}
		f.sections[name], f.keys[name] = vals, f.keys[from]
		delete(f.sections, from)
		delete(f.keys, from)
		// The order may still name a section deleted before; the section
		// is written once, where the moved one stood.
		order := f.order[:0]
		for _, n := range f.order {
			switch n {
			case name:
				continue
			case from:
				n = name
			}
			order = append(order, n)
		}
		f.order = order
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// update applies change to the file under its lock and writes it back with
// every value sealed, so any write also seals what was left in plain text.
// Without create, a missing file stays missing (os.ErrNotExist).
func (s *Store) update(create bool, change func(*file) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(s.Path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}

	f, err := s.load()
	if errors.Is(err, os.ErrNotExist) && create {
		f, err = &file{sections: map[string]map[string]string{}, keys: map[string][]string{}}, nil
	}
	if err != nil {
		return err
	}
	if err := change(f); err != nil {
		return err
	}
	key, err := s.key(true)
	if err != nil {
		return err
	}

	var b strings.Builder
	for _, sec := range f.order {
		vals, ok := f.sections[sec]
		if !ok {
			continue
		}
		fmt.Fprintf(&b, "[%s]\n", sec)
		for _, k := range f.keys[sec] {
			v, ok := vals[k]
			if !ok {
				continue
			}
			sealed, err := seal(key, sec, k, v)
			if err != nil {
				return err
			}
			fmt.Fprintf(&b, "%s = %s\n", k, sealed)
		}
		b.WriteString("\n")
	}
	tmp := filepath.Join(filepath.Dir(s.Path), "."+filepath.Base(s.Path)+"."+strconv.Itoa(os.Getpid())+".tmp")
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, s.Path)
}
