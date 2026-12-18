package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/client"
	"github.com/hongzio/psps/internal/creds"
	"github.com/hongzio/psps/internal/paths"
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/proxy/customproxy"
	"github.com/hongzio/psps/internal/proxy/skillproxy"
	"github.com/hongzio/psps/internal/services"
	"github.com/hongzio/psps/internal/store"
)

// svcCmd installs and runs the operator's own services: a folder with
// psps-service.toml, usage/SKILL.md and a script, from a folder of the
// Mac's or a GitHub repository. Once installed, one is a service like
// psps's own: `psps env add NAME ...` defines its envs, `psps env secret`
// stores their secrets, `psps iso expose` turns it on for an isolation.
func svcCmd(p paths.Paths, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: psps svc ls|sources|scan|add|update|rm|show|run|runs|log|cancel  (psps svc help: how a service is made)")
	}
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Print(svcHelp)
		return nil
	}
	c, err := connect(p)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	fs := flag.NewFlagSet("svc "+args[0], flag.ExitOnError)

	switch args[0] {
	case "ls", "list":
		svcs, err := c.CustomServices(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tACTIONS\tENVS\tFROM\tSTATE")
		for _, s := range svcs {
			state := "ok"
			switch {
			case s.Error != "":
				state = "not served: " + s.Error
			case s.Changed:
				state = "edited on the Mac since installed"
			}
			if s.Running > 0 {
				state += fmt.Sprintf(", %d running", s.Running)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", s.Name, actionList(s.Manifest), orDash(strings.Join(s.Envs, ",")), s.Origin, state)
		}
		return tw.Flush()

	case "sources", "source":
		return svcSources(ctx, c, args[1:])

	case "scan":
		ref := fs.String("ref", "", "the branch, tag or commit to read (GitHub)")
		gitEnv := fs.String("git-env", "", "a git env whose token reads a private repository")
		pos := parse(fs, args[1:])
		if len(pos) > 1 {
			return errors.New("usage: psps svc scan [SOURCE [--ref REF] [--git-env NAME]]   (SOURCE: a folder, or owner/repo[/PATH]; none: every source kept)")
		}
		if len(pos) == 0 {
			if *ref != "" || *gitEnv != "" {
				return errors.New("--ref and --git-env are for a SOURCE given; a source kept has its own")
			}
			return scanKept(ctx, c)
		}
		scan, err := c.ScanCustom(ctx, api.CustomSource{Source: sourceArg(pos[0]), Ref: *ref, GitEnv: *gitEnv})
		if err != nil {
			return err
		}
		printScan(scan)
		return nil

	case "add", "install":
		ref := fs.String("ref", "", "the branch, tag or commit to read (GitHub)")
		gitEnv := fs.String("git-env", "", "a git env whose token reads a private repository")
		all := fs.Bool("all", false, "every service the source has")
		pos := parse(fs, args[1:])
		if len(pos) < 1 {
			return errors.New("usage: psps svc add SOURCE [NAME...] [--all] [--ref REF] [--git-env NAME]")
		}
		got, err := c.InstallCustom(ctx, api.CustomInstall{CustomSource: api.CustomSource{Source: sourceArg(pos[0]), Ref: *ref, GitEnv: *gitEnv},
			Names: pos[1:], All: *all})
		if err != nil {
			return err
		}
		for _, s := range got {
			fmt.Printf("installed %s from %s\n", s.Name, s.Origin)
			for _, w := range s.Warnings {
				fmt.Fprintln(os.Stderr, "warning:", w)
			}
			fmt.Printf("  next: psps env add %s ENV ...   (psps env help %s)", s.Name, s.Name)
			if s.Manifest != nil && len(s.Manifest.Secrets) > 0 {
				fmt.Printf(", then psps env secret %s ENV", s.Name)
			}
			fmt.Printf(", then psps iso expose ISOLATION %s ENV\n", s.Name)
		}
		return nil

	case "update":
		ref := fs.String("ref", "", "follow this branch, tag or commit from now on (GitHub)")
		var gitEnv optString
		fs.Var(&gitEnv, "git-env", "read the repository with this git env's token from now on; - reads it unauthenticated")
		force := fs.Bool("force", false, "replace the installed copy even though it was edited on the Mac")
		pos := parse(fs, args[1:])
		if len(pos) != 1 {
			return errors.New("usage: psps svc update NAME [--ref REF] [--git-env NAME|-] [--force]")
		}
		req := api.CustomUpdate{Ref: *ref, Force: *force}
		if gitEnv.set {
			v := gitEnv.v
			if v == "-" {
				v = ""
			}
			req.GitEnv = &v
		}
		s, err := c.UpdateCustom(ctx, pos[0], req)
		if err != nil {
			return err
		}
		if s.Unchanged {
			fmt.Printf("%s is up to date with %s\n", s.Name, s.Origin)
			return nil
		}
		fmt.Printf("updated %s from %s; isolations it is on for get its new usage when their agents are next idle\n", s.Name, s.Origin)
		for _, w := range s.Warnings {
			fmt.Fprintln(os.Stderr, "warning:", w)
		}
		return nil

	case "rm", "remove":
		force := fs.Bool("force", false, "remove its envs with it, their secrets and state too")
		pos := parse(fs, args[1:])
		if len(pos) != 1 {
			return errors.New("usage: psps svc rm NAME [--force]")
		}
		if err := c.RemoveCustom(ctx, pos[0], *force); err != nil {
			return err
		}
		fmt.Printf("removed %s\n", pos[0])
		return nil

	case "show":
		pos := parse(fs, args[1:])
		if len(pos) != 1 {
			return errors.New("usage: psps svc show NAME")
		}
		svcs, err := c.CustomServices(ctx)
		if err != nil {
			return err
		}
		for _, s := range svcs {
			if s.Name == pos[0] {
				printCustom(s)
				return nil
			}
		}
		return fmt.Errorf("no custom service named %s (psps svc ls)", pos[0])

	case "run":
		input := fs.String("input", "", "the action's input, JSON, or @FILE for one in a file")
		wait := fs.Int("wait", 0, "seconds to wait for it to end (default 90, at most 540); it goes on either way")
		asJSON := fs.Bool("json", false, "the answer as JSON, as an agent gets it")
		pos := parse(fs, args[1:])
		if len(pos) != 3 {
			return errors.New("usage: psps svc run NAME ENV ACTION [--input JSON|@FILE] [--wait SECONDS] [--json]")
		}
		raw, err := jsonArg(*input)
		if err != nil {
			return err
		}
		r, err := c.RunCustom(ctx, pos[0], api.CustomRunRequest{Env: pos[1], Action: pos[2], Input: raw, Wait: *wait})
		if err != nil {
			return err
		}
		return printRun(r, *asJSON)

	case "runs":
		service := fs.String("service", "", "only this service's")
		iso := fs.String("iso", "", "only those this isolation's agents asked for")
		limit := fs.Int("n", 30, "how many, newest first")
		pos := parse(fs, args[1:])
		if len(pos) > 0 {
			return errors.New("usage: psps svc runs [--service NAME] [--iso NAME] [-n N]   (psps svc log ID: one, with its output)")
		}
		runs, err := c.CustomRuns(ctx, *service, *iso, *limit)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "RUN\tSTATE\tSERVICE\tENV\tACTION\tFOR\tSTARTED\tTOOK")
		for _, r := range runs {
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Run, runState(r), r.Service, r.Env, r.Action, runFor(r),
				r.StartedAt.Local().Format("Jan 2 15:04:05"), runTook(r))
		}
		return tw.Flush()

	case "log", "show-run":
		wait := fs.Int("wait", 0, "wait up to this many seconds for it to end")
		asJSON := fs.Bool("json", false, "all of it, as JSON")
		pos := parse(fs, args[1:])
		if len(pos) != 1 {
			return errors.New("usage: psps svc log RUN [--wait SECONDS] [--json]")
		}
		id, err := strconv.ParseInt(pos[0], 10, 64)
		if err != nil {
			return fmt.Errorf("%q is not a run number", pos[0])
		}
		r, err := c.CustomRun(ctx, id, *wait)
		if err != nil {
			return err
		}
		return printRun(r, *asJSON)

	case "cancel":
		pos := parse(fs, args[1:])
		if len(pos) != 1 {
			return errors.New("usage: psps svc cancel RUN")
		}
		id, err := strconv.ParseInt(pos[0], 10, 64)
		if err != nil {
			return fmt.Errorf("%q is not a run number", pos[0])
		}
		if _, err := c.CancelCustomRun(ctx, id); err != nil {
			return err
		}
		fmt.Printf("asked run %d to stop: its script gets TERM, and KILL %s later\n", id, customproxy.Grace)
		return nil
	}
	return fmt.Errorf("unknown svc command %q", args[0])
}

// sourceArg makes a folder typed here absolute: the daemon does not know
// where it was typed.
func printScan(scan api.CustomScan) {
	fmt.Printf("%s has %d service(s)\n", scan.Where, len(scan.Services))
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	for _, f := range scan.Services {
		what := f.Summary
		if f.Error != "" {
			what = "cannot be installed: " + f.Error
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\n", orDash(f.Name), f.Where, what)
	}
	tw.Flush()
}

// scanKept lists what every source kept has; one that cannot be read
// says why, and the rest are still listed.
func scanKept(ctx context.Context, c *client.Client) error {
	srcs, err := c.CustomSources(ctx)
	if err != nil {
		return err
	}
	if len(srcs) == 0 {
		return errors.New("no source is kept: psps svc scan SOURCE, or psps svc sources add SOURCE to keep one")
	}
	failed := 0
	for i, s := range srcs {
		if i > 0 {
			fmt.Println()
		}
		scan, err := c.ScanCustom(ctx, api.CustomSource{Source: s.Source, Ref: s.Ref, GitEnv: s.GitEnv})
		if err != nil {
			fmt.Printf("%s cannot be read: %v\n", s.Where, err)
			failed++
			continue
		}
		printScan(scan)
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d sources could not be read", failed, len(srcs))
	}
	return nil
}

// svcSources keeps the sources services are installed from, so they need
// not be typed again: psps svc add keeps the one it installs from too.
func svcSources(ctx context.Context, c *client.Client, args []string) error {
	sub := "ls"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("svc sources "+sub, flag.ExitOnError)
	switch sub {
	case "ls", "list":
		parse(fs, args)
		srcs, err := c.CustomSources(ctx)
		if err != nil {
			return err
		}
		if len(srcs) == 0 {
			fmt.Println("no source is kept: psps svc sources add SOURCE [--ref REF] [--git-env NAME]")
			return nil
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "SOURCE\tGIT ENV\tKEPT")
		for _, s := range srcs {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", s.Where, orDash(s.GitEnv), s.AddedAt.Local().Format("2006-01-02 15:04"))
		}
		return tw.Flush()

	case "add":
		ref := fs.String("ref", "", "the branch, tag or commit to read (GitHub; default: the default branch)")
		gitEnv := fs.String("git-env", "", "a git env whose token reads a private repository")
		pos := parse(fs, args)
		if len(pos) != 1 {
			return errors.New("usage: psps svc sources add SOURCE [--ref REF] [--git-env NAME]   (SOURCE: a folder, or owner/repo[/PATH])")
		}
		got, err := c.AddCustomSource(ctx, api.CustomSource{Source: sourceArg(pos[0]), Ref: *ref, GitEnv: *gitEnv})
		if err != nil {
			return err
		}
		fmt.Printf("kept %s\n", got.Source.Where)
		printScan(got.Scan)
		return nil

	case "rm", "forget":
		ref := fs.String("ref", "", "the ref of the one to forget, when several of one repository are kept")
		pos := parse(fs, args)
		if len(pos) != 1 {
			return errors.New("usage: psps svc sources rm SOURCE [--ref REF]")
		}
		srcs, err := c.CustomSources(ctx)
		if err != nil {
			return err
		}
		hit := keptSource(srcs, pos[0], *ref)
		switch len(hit) {
		case 0:
			return fmt.Errorf("no source %s is kept (psps svc sources lists them)", pos[0])
		case 1:
		default:
			var refs []string
			for _, s := range hit {
				refs = append(refs, s.Ref)
			}
			return fmt.Errorf("%s is kept at %s: give --ref", pos[0], strings.Join(refs, ", "))
		}
		if err := c.ForgetCustomSource(ctx, hit[0].ID); err != nil {
			return err
		}
		fmt.Printf("forgot %s; what was installed from it stays\n", hit[0].Where)
		return nil
	}
	return errors.New("usage: psps svc sources [ls] | add SOURCE [--ref REF] [--git-env NAME] | rm SOURCE [--ref REF]")
}

// keptSource is the sources kept that arg names, as it was typed to keep
// one (a folder, owner/repo[/PATH][@REF], a github.com address) or as the
// list says it.
func keptSource(srcs []api.SavedSource, arg, ref string) []api.SavedSource {
	key := sourceArg(arg)
	if !customproxy.IsPath(key) {
		if sp, err := skillproxy.ParseSpec(arg); err == nil {
			key = strings.TrimSuffix(sp.Repo+"/"+sp.Path, "/")
			if ref == "" {
				ref = sp.Ref
			}
		}
	}
	var out []api.SavedSource
	for _, s := range srcs {
		if s.Where == strings.TrimSpace(arg) {
			return []api.SavedSource{s}
		}
		if s.Source == key && (ref == "" || s.Ref == ref) {
			out = append(out, s)
		}
	}
	return out
}

func sourceArg(s string) string {
	if strings.HasPrefix(s, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, s[2:])
		}
	}
	if customproxy.IsPath(s) {
		if abs, err := filepath.Abs(s); err == nil {
			return abs
		}
	}
	return s
}

func jsonArg(s string) (json.RawMessage, error) {
	if s == "" {
		return nil, nil
	}
	if name, ok := strings.CutPrefix(s, "@"); ok {
		b, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		s = string(b)
	}
	if !json.Valid([]byte(s)) {
		return nil, errors.New("--input is JSON, as '{\"lines\": 200}'")
	}
	return json.RawMessage(s), nil
}

type optString struct {
	v   string
	set bool
}

func (o *optString) String() string     { return o.v }
func (o *optString) Set(s string) error { o.v, o.set = s, true; return nil }

func actionList(m *customproxy.Manifest) string {
	if m == nil {
		return "-"
	}
	var out []string
	for _, a := range m.Actions {
		n := a.Name
		if a.Kind == customproxy.Write {
			n += "(w)"
		}
		out = append(out, n)
	}
	return strings.Join(out, ",")
}

func printCustom(s api.CustomService) {
	fmt.Printf("%s — %s\n", s.Name, orStr(s.Summary, "(not served)"))
	fmt.Printf("  from:      %s\n", s.Origin)
	if s.Origin.Commit != "" {
		fmt.Printf("  commit:    %s\n", s.Origin.Commit)
	}
	fmt.Printf("  installed: %s (updated %s)\n", s.InstalledAt.Local().Format("2006-01-02 15:04"), s.UpdatedAt.Local().Format("2006-01-02 15:04"))
	if s.Error != "" {
		fmt.Printf("  NOT SERVED: %s\n", s.Error)
	}
	if s.Changed {
		fmt.Println("  edited on the Mac since it was installed")
	}
	fmt.Printf("  envs:      %s\n", orDash(strings.Join(s.Envs, ", ")))
	m := s.Manifest
	if m == nil {
		return
	}
	fmt.Printf("  runs:      %s ACTION, in %s\n", strings.Join(m.Run.Command, " "), "its folder")
	fmt.Println("  actions:")
	for _, a := range m.Actions {
		extra := ""
		if a.Lock != "" {
			extra = ", lock " + a.Lock
		}
		fmt.Printf("    %-12s %s, up to %s%s  %s\n", a.Name, a.Kind, a.Limit(), extra, a.Help)
	}
	if len(m.Secrets) > 0 {
		fmt.Println("  secrets (psps env secret):")
		for _, v := range m.Secrets {
			fmt.Printf("    %-12s %s%s\n", v.Env, map[bool]string{true: "[file] "}[v.File], v.Help)
		}
	}
	if len(m.Settings) > 0 {
		fmt.Println("  settings (psps env add|edit):")
		for _, v := range m.Settings {
			fmt.Printf("    --%-11s %s%s\n", customproxy.SettingFlag(v.Env), map[bool]string{true: "[file] "}[v.File], v.Help)
		}
	}
}

func runState(r api.CustomRun) string {
	if r.ExitCode != nil && *r.ExitCode != 0 && r.State == store.RunFailed {
		return fmt.Sprintf("failed (%d)", *r.ExitCode)
	}
	return r.State
}

func runFor(r api.CustomRun) string {
	if r.Isolation == "" {
		return "you"
	}
	return r.Agent + "@" + r.Isolation
}

func runTook(r api.CustomRun) string {
	end := time.Now()
	if r.EndedAt != nil {
		end = *r.EndedAt
	}
	return end.Sub(r.StartedAt).Round(time.Second).String()
}

func printRun(r api.CustomRun, asJSON bool) error {
	if asJSON {
		b, _ := json.MarshalIndent(r, "", "  ")
		fmt.Println(string(b))
		return nil
	}
	fmt.Fprintf(os.Stderr, "run %d: %s %s %s for %s — %s, %s\n", r.Run, r.Service, r.Env, r.Action, runFor(r), runState(r), runTook(r))
	if r.Error != "" {
		fmt.Fprintln(os.Stderr, "  "+r.Error)
	}
	fmt.Print(r.Stdout)
	if r.Stderr != "" {
		fmt.Fprint(os.Stderr, r.Stderr)
	}
	if r.Note != "" {
		fmt.Fprintln(os.Stderr, "note: "+r.Note)
	}
	if r.State != store.RunDone && r.State != store.RunRunning {
		return exitCode(1)
	}
	return nil
}

// superviseCmd is a run's supervisor, started by the daemon in a session
// of its own: the run on stdin, the run folder's lock (held) as fd 3.
func superviseCmd() error {
	lock := os.NewFile(3, "lock")
	if lock == nil {
		return errors.New("no run lock on fd 3")
	}
	return customproxy.Supervise(os.Stdin, lock)
}

// --- services the daemon knows and this binary does not ---------------------

// remoteService is a service as the daemon describes it (one the operator
// installed): enough of one for flags and messages.
type remoteService struct{ api.Service }

func (r remoteService) Name() string                                     { return r.Service.Name }
func (r remoteService) Ports() []int                                     { return r.Service.Ports }
func (r remoteService) Summary() string                                  { return r.Service.Summary }
func (r remoteService) Fields() []proxy.Field                            { return r.Service.Fields }
func (r remoteService) Settings() []proxy.Field                          { return r.Service.Settings }
func (remoteService) Normalize(string, map[string]any) ([]string, error) { return nil, nil }
func (remoteService) NormalizeSettings(map[string]any) error             { return nil }
func (remoteService) TokenKeys(store.Exposure) []string                  { return nil }
func (remoteService) Workspace(proxy.View) (proxy.Workspace, error)      { return proxy.Workspace{}, nil }
func (remoteService) Managed() []string                                  { return nil }
func (remoteService) New(proxy.Host) proxy.Instance                      { return nil }
func (remoteService) Check(context.Context, string, json.RawMessage, *creds.Store) (string, error) {
	return "", nil
}
func (remoteService) Refusals(proxy.View) []proxy.Refusal { return nil }

// serviceNamed is a service by name: psps's own, or one the daemon has
// installed.
func serviceNamed(ctx context.Context, c *client.Client, name string) (proxy.Service, error) {
	reg := services.Registry()
	if svc, err := reg.Get(name); err == nil {
		return svc, nil
	}
	svcs, err := c.Services(ctx)
	if err != nil {
		return nil, err
	}
	for _, s := range svcs {
		if s.Name == name {
			return remoteService{s}, nil
		}
	}
	_, err = reg.Get(name)
	return nil, fmt.Errorf("%v; installed: psps svc ls", err)
}

// secretFields are a service's secret fields, and those that span lines.
func secretFields(ctx context.Context, c *client.Client, service string) (fields, files []string, keeps bool) {
	if f, ok := creds.Fields[service]; ok {
		return f, nil, true
	}
	svcs, err := c.Services(ctx)
	if err != nil {
		return nil, nil, false
	}
	for _, s := range svcs {
		if s.Name == service {
			return s.Secrets, s.SecretFiles, len(s.Secrets) > 0
		}
	}
	return nil, nil, false
}

// readFileArg is a Multiline field's value: @FILE is the file's content.
func readFileArg(v string) (string, error) {
	name, ok := strings.CutPrefix(v, "@")
	if !ok {
		return v, nil
	}
	if strings.HasPrefix(name, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			name = filepath.Join(h, name[2:])
		}
	}
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	return string(b), err
}

const svcHelp = `A custom service is a folder:

  psps-service.toml   what it is: its name, its actions, its variables, its command
  usage/SKILL.md      how an agent uses it: the only part an isolation is given
  run                 its script (any executable, any language)

psps-service.toml:

  name = "deploy"                       # also usage/SKILL.md's name
  summary = "deploys to the server and reads its logs"

  [[secret]]                            # kept in the credentials file: psps env secret
  env = "SSH_KEY"
  file = true                           # the script gets a file's path, for as long as it runs
  help = "the deploy account's private key"

  [[setting]]                           # kept in the env: psps env add|edit --host ...
  env = "HOST"
  help = "user@host"
  # default = "..."   optional = true   file = true

  [[action]]
  name = "logs"
  kind = "read"                         # read: allowed when the service is on; write: one by one
  timeout = "2m"                        # default 1m, at most 6h
  # max_output = "1MiB"                 # of each of stdout and stderr; at most 16MiB

  [[action]]
  name = "deploy"
  kind = "write"
  timeout = "20m"
  lock = "deploy"                       # actions with one lock never run at once for an env

  [run]
  command = ["./run"]                   # the action's name is put after it

A run is the command, in the service's folder on the Mac, with:

  stdin                  the action's input, the JSON the agent sent ({} without one)
  $1 (last argument)     the action's name
  the env's settings and secrets, by their names (file ones as paths)
  PSPS_SERVICE PSPS_ENV PSPS_ACTION PSPS_RUN
  PSPS_STATE_DIR         a folder kept for the env across runs
  PSPS_CALLER            agent or operator; PSPS_CALLER_ISOLATION PSPS_CALLER_AGENT
  TMPDIR                 removed when it ends

What it prints is the answer (secrets taken out); its exit status says
whether it worked. It runs under sandbox-exec, which keeps psps's own
folders from it (the credentials file, the database, the daemon's socket);
past its timeout it gets TERM, then KILL 10s later. It outlives a daemon
restart.

An agent asks, from an isolation the service is on for:

  curl -sS "$PSPS_SVC_URL/deploy/prod/logs" --json '{"lines": 200}'

  psps svc add ./my-services [NAME...] | owner/repo[/PATH] [--ref R] [--git-env G]
  psps svc sources [add SOURCE [--ref R] [--git-env G] | rm SOURCE]   kept to install from
                                        again (svc add keeps its source); psps svc scan: what they have
  psps env add deploy prod --host u@h && psps env secret deploy prod --file SSH_KEY=~/.ssh/deploy
  psps iso expose dev deploy prod [--actions logs,deploy]
`
