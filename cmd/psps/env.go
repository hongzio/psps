package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"

	"golang.org/x/term"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/creds"
	"github.com/hongzio/psps/internal/paths"
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/services"
)

// Environments are defined once and exposed per isolation. Defining one
// (`psps env`) is a host-level act; exposing it (`psps iso expose`) is where
// an isolation's view changes.

func envCmd(p paths.Paths, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: psps env ls|add|edit|rename|rm|secret|encrypt|choices|check ...  (psps env help SERVICE for its flags)")
	}
	reg := services.Registry()
	if args[0] == "help" {
		if len(args) > 1 {
			if _, err := reg.Get(args[1]); err != nil {
				// One the operator installed: the daemon knows it.
				c, cerr := connect(p)
				if cerr != nil {
					return err
				}
				ctx, cancel := signalContext()
				defer cancel()
				svc, err := serviceNamed(ctx, c, args[1])
				if err != nil {
					return err
				}
				fields, files, _ := secretFields(ctx, c, args[1])
				return envHelpFor(svc, fields, files)
			}
		}
		return envHelp(reg, args[1:])
	}
	if args[0] == "encrypt" {
		// The file and its lock are the Mac's; no daemon needed.
		s := p.CredStore()
		n, err := s.Encrypt()
		if err != nil {
			return err
		}
		if _, err := os.Stat(s.Path); errors.Is(err, os.ErrNotExist) {
			fmt.Printf("no credentials file at %s yet; `psps env secret` writes it encrypted\n", s.Path)
		} else if n == 0 {
			fmt.Printf("every value in %s is already encrypted\n", s.Path)
		} else {
			fmt.Printf("encrypted the plain values of %d section(s) in %s with %s\n", n, s.Path, s.KeyPath)
		}
		return nil
	}
	c, err := connect(p)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()

	switch args[0] {
	case "ls", "list":
		service := ""
		if len(args) > 1 {
			service = args[1]
		}
		envs, err := c.Envs(ctx, service)
		if err != nil {
			return err
		}
		keeping := map[string]bool{}
		if svcs, err := c.Services(ctx); err == nil {
			for _, s := range svcs {
				keeping[s.Name] = len(s.Secrets) > 0
			}
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "SERVICE\tNAME\tSECRET\tEXPOSED TO\tDEFINITION")
		for _, e := range envs {
			secret := "-"
			if keeping[e.Service] {
				secret = "set"
				switch {
				case e.SecretError != "":
					secret = "unreadable"
				case e.CredentialElsewhere:
					secret = "via command"
				case len(e.MissingSecrets) > 0:
					secret = "missing " + strings.Join(e.MissingSecrets, ",")
				}
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", e.Service, e.Name, secret, orDash(strings.Join(e.ExposedTo, ",")), compact(e.Config))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		if plain, _ := p.CredStore().Plain(); len(plain) > 0 {
			fmt.Fprintf(os.Stderr, "warning: %s holds plain-text values in [%s]; `psps env encrypt` encrypts them\n",
				p.Credentials(), strings.Join(plain, "], ["))
		}
		return nil

	case "add", "edit":
		if len(args) < 3 {
			return fmt.Errorf("usage: psps env %s SERVICE NAME [flags]  (psps env help SERVICE)", args[0])
		}
		svc, err := serviceNamed(ctx, c, args[1])
		if err != nil {
			return err
		}
		patch, pos, err := parsePatch("env "+args[0]+" "+svc.Name(), svc.Fields(), args[2:])
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return fmt.Errorf("usage: psps env %s %s NAME [flags]", args[0], svc.Name())
		}
		var e api.Env
		if args[0] == "add" {
			e, err = c.AddEnv(ctx, svc.Name(), pos[0], patch)
		} else {
			e, err = c.EditEnv(ctx, svc.Name(), pos[0], patch)
		}
		if err != nil {
			return err
		}
		for _, w := range e.Warnings {
			fmt.Fprintln(os.Stderr, "warning:", w)
		}
		fmt.Printf("%s env %s: %s\n", e.Service, e.Name, compact(e.Config))
		if args[0] == "add" && len(e.MissingSecrets) > 0 {
			fmt.Printf("store its secret with: psps env secret %s %s\n", e.Service, e.Name)
		}
		_, forwards := svc.(proxy.Forwarder)
		if _, ok := svc.(proxy.Mounter); ok && len(e.ExposedTo) > 0 {
			fmt.Printf("exposed to %s; their containers were replaced if the folder changed, so running agents ended and start again on their next message\n", strings.Join(e.ExposedTo, ", "))
		} else if forwards && len(e.ExposedTo) > 0 {
			fmt.Printf("exposed to %s; the Mac listens for it as defined now\n", strings.Join(e.ExposedTo, ", "))
		} else if len(e.ExposedTo) > 0 {
			fmt.Printf("exposed to %s; their proxies use the new definition now\n", strings.Join(e.ExposedTo, ", "))
		}
		return nil

	case "rename":
		if len(args) != 4 {
			return errors.New("usage: psps env rename SERVICE NAME NEW-NAME")
		}
		e, err := c.RenameEnv(ctx, args[1], args[2], args[3])
		if err != nil {
			return err
		}
		for _, w := range e.Warnings {
			fmt.Fprintln(os.Stderr, "warning:", w)
		}
		fmt.Printf("renamed %s/%s to %s/%s\n", args[1], args[2], e.Service, e.Name)
		if len(e.ExposedTo) > 0 {
			fmt.Printf("exposed to %s under the new name; their proxies use it now, and their agents pick it up once their turn ends\n", strings.Join(e.ExposedTo, ", "))
		}
		return nil

	case "rm":
		fs := flag.NewFlagSet("env rm", flag.ExitOnError)
		force := fs.Bool("force", false, "also unexpose it from every isolation that serves it")
		pos := parse(fs, args[1:])
		if len(pos) != 2 {
			return errors.New("usage: psps env rm SERVICE NAME [--force]")
		}
		if err := c.DeleteEnv(ctx, pos[0], pos[1], *force); err != nil {
			return err
		}
		fmt.Printf("removed %s/%s\n", pos[0], pos[1])
		if _, _, keeps := secretFields(ctx, c, pos[0]); keeps {
			fmt.Printf("its secret, if any, is still in %s; `psps env secret %s %s --clear` deletes it\n",
				p.Credentials(), pos[0], pos[1])
		}
		return nil

	case "secret":
		fs := flag.NewFlagSet("env secret", flag.ExitOnError)
		clear := fs.Bool("clear", false, "remove the stored secret")
		var fromFiles multiFlag
		fs.Var(&fromFiles, "file", "FIELD=PATH: the field's value is the file's content (a key); the other fields are asked for")
		pos := parse(fs, args[1:])
		if len(pos) != 2 {
			return errors.New("usage: psps env secret SERVICE NAME [--file FIELD=PATH ...] [--clear]")
		}
		service, name := pos[0], pos[1]
		if *clear {
			if err := c.SetSecret(ctx, service, name, nil); err != nil {
				return err
			}
			fmt.Printf("removed the secret for %s/%s\n", service, name)
			return nil
		}
		fields, files, keeps := secretFields(ctx, c, service)
		if !keeps {
			return fmt.Errorf("%s keeps no secret in the credentials file", service)
		}
		if creds.LoginServices[service] {
			return browserLogin(ctx, c, service, name, os.Stdin, os.Stderr)
		}
		given := map[string]string{}
		for _, kv := range fromFiles {
			k, path, ok := strings.Cut(kv, "=")
			if !slices.Contains(fields, k) {
				// A custom service's field is its variable's name, in
				// lowercase.
				k = strings.ToLower(k)
			}
			if !ok || !slices.Contains(fields, k) {
				return fmt.Errorf("--file %s: give FIELD=PATH, FIELD one of %s", kv, strings.Join(fields, ", "))
			}
			v, err := readFileArg("@" + path)
			if err != nil {
				return err
			}
			if strings.TrimSpace(v) == "" {
				return fmt.Errorf("%s is empty; nothing stored", path)
			}
			given[k] = v
		}
		var ask []string
		for _, f := range fields {
			if _, ok := given[f]; ok {
				continue
			}
			if slices.Contains(files, f) {
				return fmt.Errorf("%s spans lines (a key): give it as --file %s=PATH", f, f)
			}
			ask = append(ask, f)
		}
		values, err := promptSecret(service, name, ask)
		if err != nil {
			return err
		}
		for k, v := range given {
			values[k] = v
		}
		if err := c.SetSecret(ctx, service, name, values); err != nil {
			return err
		}
		fmt.Printf("stored [%s %s] in %s; proxies read it on their next request\n", service, name, p.Credentials())
		return nil

	case "choices":
		const usage = "usage: psps env choices SERVICE NAME FIELD [flags]  (e.g. psps env choices git work repos; flags stand in for the env's own: psps env choices aws dev role_arn --aws-profile admin)"
		if len(args) < 2 {
			return errors.New(usage)
		}
		svc, err := serviceNamed(ctx, c, args[1])
		if err != nil {
			return err
		}
		patch, pos, err := parsePatch("env choices "+svc.Name(), svc.Fields(), args[2:])
		if err != nil {
			return err
		}
		if len(pos) != 2 {
			return errors.New(usage)
		}
		name, field := pos[0], pos[1]
		cs, err := c.Choices(ctx, svc.Name(), field, api.ChoicesRequest{Env: name, Set: patch.Set})
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		for _, ch := range cs {
			fmt.Fprintf(tw, "%s\t%s\n", ch.Value, ch.Note)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		f := fieldOf(svc.Fields(), field)
		switch {
		case f.Kind == proxy.List && len(f.Caps) > 0:
			var names []string
			for _, c := range f.Caps {
				names = append(names, c.Name)
			}
			fmt.Fprintf(os.Stderr, "%d; list them with --%s, e.g. psps env edit %s %s --%s VALUE  (VALUE=%s narrows one)\n", len(cs), f.Flag, svc.Name(), name, f.Flag, strings.Join(names, ","))
		case f.Kind == proxy.List:
			fmt.Fprintf(os.Stderr, "%d; list them with --%s, e.g. psps env edit %s %s --%s VALUE\n", len(cs), f.Flag, svc.Name(), name, f.Flag)
		default:
			fmt.Fprintf(os.Stderr, "%d; pick one with --%s, e.g. psps env edit %s %s --%s VALUE\n", len(cs), f.Flag, svc.Name(), name, f.Flag)
		}
		return nil

	case "check":
		if len(args) != 3 {
			return errors.New("usage: psps env check SERVICE NAME")
		}
		res, err := c.CheckEnv(ctx, args[1], args[2])
		if err != nil {
			return err
		}
		fmt.Printf("%s/%s\n", args[1], args[2])
		for _, l := range strings.Split(strings.TrimRight(res.Output, "\n"), "\n") {
			if l != "" {
				fmt.Println("  " + l)
			}
		}
		if res.Error != "" {
			return errors.New(res.Error)
		}
		return nil
	}
	return fmt.Errorf("unknown env command %q", args[0])
}

func envHelp(reg *proxy.Registry, args []string) error {
	if len(args) == 0 {
		for _, s := range reg.All() {
			fmt.Printf("  %-10s %s\n", s.Name(), s.Summary())
		}
		return nil
	}
	svc, err := reg.Get(args[0])
	if err != nil {
		return err
	}
	fmt.Printf("psps env add|edit %s NAME [flags] — %s\n\n", svc.Name(), svc.Summary())
	printFields(svc.Fields())
	if len(svc.Settings()) > 0 {
		fmt.Printf("\npsps iso expose ISOLATION %s [ENV,...] [--default-env NAME] [flags]\n\n", svc.Name())
		printFields(svc.Settings())
	}
	if f, ok := creds.Fields[svc.Name()]; ok {
		fmt.Printf("\nsecret (psps env secret %s NAME): %s\n", svc.Name(), strings.Join(f, ", "))
	}
	return nil
}

// envHelpFor is envHelp for a service the daemon described.
func envHelpFor(svc proxy.Service, secrets, files []string) error {
	fmt.Printf("psps env add|edit %s NAME [flags] — %s\n\n", svc.Name(), svc.Summary())
	printFields(svc.Fields())
	if len(svc.Settings()) > 0 {
		fmt.Printf("\npsps iso expose ISOLATION %s [ENV,...] [--default-env NAME] [flags]\n\n", svc.Name())
		printFields(svc.Settings())
	}
	if len(secrets) > 0 {
		// An installed service's fields are its variables' names.
		var parts []string
		for _, f := range secrets {
			v := strings.ToUpper(f)
			if slices.Contains(files, f) {
				v += " (--file " + v + "=PATH)"
			}
			parts = append(parts, v)
		}
		fmt.Printf("\nsecret (psps env secret %s NAME): %s\n", svc.Name(), strings.Join(parts, ", "))
	}
	return nil
}

func printFields(fields []proxy.Field) {
	for _, f := range fields {
		flagText := "--" + f.Flag
		switch f.Kind {
		case proxy.Bool:
			if f.Neg != "" {
				flagText += " | --" + f.Neg
			}
		case proxy.List:
			flagText += " " + orStr(f.Metavar, "VALUE")
			if f.Clear != "" {
				flagText += "  (--" + f.Clear + ")"
			}
		default:
			flagText += " " + orStr(f.Metavar, strings.ToUpper(string(f.Kind)))
		}
		fmt.Printf("  %-44s %s\n", flagText, f.Help)
		if len(f.Choices) > 0 {
			fmt.Printf("  %-44s one of: %s\n", "", strings.Join(f.Choices, ", "))
		}
	}
}

// listFlag collects a repeated flag, a comma also separating entries.
// caps are the capabilities an entry may narrow itself to (NAME=CAP,CAP):
// a capability after an entry that has one is that entry's, so
// `bucket=read,write` is one entry and not a bucket named write.
type listFlag struct {
	vals []string
	set  bool
	caps map[string]bool
}

func (l *listFlag) String() string { return strings.Join(l.vals, ",") }
func (l *listFlag) Set(v string) error {
	l.set = true
	narrowing := false
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		if narrowing && l.caps[part] {
			l.vals[len(l.vals)-1] += "," + part
			continue
		}
		narrowing = strings.Contains(part, "=")
		l.vals = append(l.vals, part)
	}
	return nil
}

// parsePatch builds a Patch from the CLI flags a service's fields define.
// Only flags actually given end up in it, so an edit leaves the rest alone.
func parsePatch(name string, fields []proxy.Field, args []string, extra ...func(*flag.FlagSet)) (proxy.Patch, []string, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	type binding struct {
		f       proxy.Field
		str     *string
		num     *int
		yes     *bool
		no      *bool
		list    *listFlag
		cleared *bool
	}
	var bs []*binding
	for _, f := range fields {
		b := &binding{f: f}
		switch f.Kind {
		case proxy.String:
			b.str = fs.String(f.Flag, "", f.Help)
		case proxy.Int:
			b.num = fs.Int(f.Flag, 0, f.Help)
		case proxy.Bool:
			b.yes = fs.Bool(f.Flag, false, f.Help)
			if f.Neg != "" {
				b.no = fs.Bool(f.Neg, false, "the opposite of --"+f.Flag)
			}
		case proxy.List:
			b.list = &listFlag{caps: map[string]bool{}}
			for _, c := range f.Caps {
				b.list.caps[c.Name] = true
			}
			fs.Var(b.list, f.Flag, f.Help)
			if f.Clear != "" {
				b.cleared = fs.Bool(f.Clear, false, "empty the list")
			}
		}
		bs = append(bs, b)
	}
	for _, e := range extra {
		e(fs)
	}
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return proxy.Patch{}, nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			break
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	p := proxy.Patch{Set: map[string]any{}}
	for _, b := range bs {
		f := b.f
		switch f.Kind {
		case proxy.String:
			if given[f.Flag] {
				v := *b.str
				if f.Multiline {
					var err error
					if v, err = readFileArg(v); err != nil {
						return p, nil, fmt.Errorf("--%s: %w", f.Flag, err)
					}
				}
				// A relative folder is the CLI's, not the daemon's.
				if f.Path && v != "" && !strings.HasPrefix(v, "~") && !filepath.IsAbs(v) {
					if abs, err := filepath.Abs(v); err == nil {
						v = abs
					}
				}
				p.Set[f.Key] = v
			}
		case proxy.Int:
			if given[f.Flag] {
				p.Set[f.Key] = *b.num
			}
		case proxy.Bool:
			if given[f.Flag] && f.Neg != "" && given[f.Neg] {
				return p, nil, fmt.Errorf("--%s and --%s contradict each other", f.Flag, f.Neg)
			}
			if given[f.Flag] {
				p.Set[f.Key] = *b.yes
			} else if f.Neg != "" && given[f.Neg] {
				p.Set[f.Key] = !*b.no
			}
		case proxy.List:
			if b.cleared != nil && *b.cleared {
				p.Clear = append(p.Clear, f.Key)
			}
			if b.list.set {
				p.Set[f.Key] = b.list.vals
			}
		}
	}
	return p, pos, nil
}

func promptSecret(service, name string, fields []string) (map[string]string, error) {
	values := map[string]string{}
	tty := term.IsTerminal(int(os.Stdin.Fd()))
	var lines *bufio.Scanner
	if !tty {
		// Piped: one line per field, in order, so a secret never has to sit
		// in a shell's history or argv.
		lines = bufio.NewScanner(os.Stdin)
	}
	for _, f := range fields {
		var v string
		if tty {
			fmt.Fprintf(os.Stderr, "%s %s %s: ", service, name, f)
			b, err := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(os.Stderr)
			if err != nil {
				return nil, err
			}
			v = string(b)
		} else {
			if !lines.Scan() {
				if err := lines.Err(); err != nil && err != io.EOF {
					return nil, err
				}
				return nil, fmt.Errorf("stdin ended before %s", f)
			}
			v = lines.Text()
		}
		if v = strings.TrimSpace(v); v == "" {
			return nil, fmt.Errorf("%s is empty; nothing stored", f)
		}
		values[f] = v
	}
	return values, nil
}

func compact(raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return string(raw)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		switch v := m[k].(type) {
		case []any:
			var items []string
			for _, x := range v {
				items = append(items, fmt.Sprint(x))
			}
			parts = append(parts, k+"="+strings.Join(items, ","))
		case string:
			// A value spanning lines (a key, a known_hosts) keeps to one.
			if t := strings.TrimSpace(v); strings.Contains(t, "\n") {
				lines := strings.Split(t, "\n")
				v = fmt.Sprintf("%s…(%d lines)", lines[0], len(lines))
			}
			parts = append(parts, k+"="+v)
		default:
			parts = append(parts, fmt.Sprintf("%s=%v", k, v))
		}
	}
	return strings.Join(parts, " ")
}

func orDash(s string) string { return orStr(s, "-") }

func orStr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// fieldOf is a service's field by key; one it does not have is spelled as
// its own flag.
func fieldOf(fields []proxy.Field, key string) proxy.Field {
	for _, f := range fields {
		if f.Key == key {
			return f
		}
	}
	return proxy.Field{Key: key, Flag: key}
}
