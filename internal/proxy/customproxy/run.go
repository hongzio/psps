package customproxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// An action runs on the Mac, apart from the daemon: the daemon starts a
// supervisor (`psps __svc-run`) in a session of its own, hands it the run
// on its stdin, secrets included, and lets it go. launchd ends the
// processes of the daemon's process group when it restarts or stops the
// daemon, not those of another session (measured: kickstart -k and bootout
// both), so a deploy outlives a daemon restart. The supervisor holds the
// run folder's lock for as long as it lives, which is how a daemon that
// started after it tells a supervisor that is gone from one that is still
// at work. What the run leaves for the daemon is in its folder:
//
//	input        the agent's JSON, the script's stdin
//	stdout       what it printed, up to the action's max_output
//	stderr
//	result.json  how it ended, written last
//	cancel       made by the daemon to stop it
//	secrets/     file secrets, for as long as it runs
//	tmp/         its TMPDIR, for as long as it runs
//
// The script runs under sandbox-exec, with a profile that keeps psps's
// own folders from it (the credentials file, the database, the daemon's
// socket) except its service's folder (read), its env's state folder and
// its run's tmp/ and secrets/. The profile is against accidents, not
// against a hostile script: a script that is not trusted is not installed.

const (
	// Grace is how long a script told to stop (SIGTERM) has before its
	// processes are killed.
	Grace = 10 * time.Second
	// drain is how long output still arriving after the script's exit is
	// read for, from what it left running, before that is ended too.
	drain = 2 * time.Second
	// SandboxExec runs a command under a Seatbelt profile.
	SandboxExec = "/usr/bin/sandbox-exec"
)

// Spec is a run as the supervisor gets it.
type Spec struct {
	ID int64 `json:"id"`
	// Dir is the run's folder, Pkg the service's, where it runs.
	Dir string `json:"dir"`
	Pkg string `json:"pkg"`
	// Argv is the command with the action's name last.
	Argv []string `json:"argv"`
	// Env is the whole environment; a file's variable holds its path in
	// Dir/secrets, which Files writes.
	Env   []string          `json:"env"`
	Files map[string]string `json:"files,omitempty"`
	// Timeout and MaxOutput are the action's.
	Timeout   time.Duration `json:"timeout"`
	MaxOutput int64         `json:"max_output"`
	// Redact are values never left in the output.
	Redact []string `json:"redact,omitempty"`
	// Profile is the Seatbelt profile; empty, the command runs as it is
	// (tests only).
	Profile string `json:"profile,omitempty"`
}

// Result is how a run ended, as result.json has it.
type Result struct {
	Exit      int       `json:"exit"`
	Signal    string    `json:"signal,omitempty"`
	TimedOut  bool      `json:"timed_out,omitempty"`
	Cancelled bool      `json:"cancelled,omitempty"`
	OutCut    int64     `json:"stdout_cut,omitempty"`
	ErrCut    int64     `json:"stderr_cut,omitempty"`
	Error     string    `json:"error,omitempty"`
	Started   time.Time `json:"started"`
	Ended     time.Time `json:"ended"`
}

// Files of a run's folder.
const (
	InputFile  = "input"
	StdoutFile = "stdout"
	StderrFile = "stderr"
	ResultFile = "result.json"
	CancelFile = "cancel"
	LockFile   = "lock"
	SecretsDir = "secrets"
	TmpDir     = "tmp"
)

// Supervise runs spec, read from in, to its end and writes its result. lock
// is the run folder's lock, already held: handed over open, it stays held
// for as long as this process lives.
func Supervise(in io.Reader, lock *os.File) error {
	var spec Spec
	if err := json.NewDecoder(io.LimitReader(in, 64<<20)).Decode(&spec); err != nil {
		return fmt.Errorf("reading the run: %w", err)
	}
	if lock != nil {
		// The script must not hold it after this process is gone.
		syscall.CloseOnExec(int(lock.Fd()))
	}
	res := Result{Started: time.Now().UTC()}
	err := supervise(spec, &res)
	if err != nil {
		res.Error, res.Exit = err.Error(), -1
	}
	os.RemoveAll(filepath.Join(spec.Dir, SecretsDir))
	os.RemoveAll(filepath.Join(spec.Dir, TmpDir))
	for _, f := range []string{StdoutFile, StderrFile} {
		redactFile(filepath.Join(spec.Dir, f), spec.Redact)
	}
	res.Ended = time.Now().UTC()
	b, _ := json.Marshal(res)
	tmp := filepath.Join(spec.Dir, ResultFile+".tmp")
	if werr := os.WriteFile(tmp, b, 0o600); werr != nil {
		return werr
	}
	return os.Rename(tmp, filepath.Join(spec.Dir, ResultFile))
}

func supervise(spec Spec, res *Result) error {
	secrets := filepath.Join(spec.Dir, SecretsDir)
	if err := os.MkdirAll(secrets, 0o700); err != nil {
		return err
	}
	for name, content := range spec.Files {
		if strings.ContainsAny(name, "/\x00") || name == "" || name == "." || name == ".." {
			return fmt.Errorf("%q is not a file name", name)
		}
		if content != "" && !strings.HasSuffix(content, "\n") {
			// ssh refuses a key without its last line break.
			content += "\n"
		}
		if err := os.WriteFile(filepath.Join(secrets, name), []byte(content), 0o600); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Join(spec.Dir, TmpDir), 0o700); err != nil {
		return err
	}
	argv := spec.Argv
	if spec.Profile != "" {
		argv = append([]string{SandboxExec, "-p", spec.Profile}, argv...)
	}
	stdin, err := os.Open(filepath.Join(spec.Dir, InputFile))
	if err != nil {
		return err
	}
	defer stdin.Close()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env, cmd.Stdin = spec.Pkg, spec.Env, stdin
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	outs := make([]*capped, 2)
	var reads, writes []*os.File
	for i, name := range []string{StdoutFile, StderrFile} {
		f, err := os.OpenFile(filepath.Join(spec.Dir, name), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		outs[i] = &capped{w: f, left: spec.MaxOutput}
		r, w, err := os.Pipe()
		if err != nil {
			return err
		}
		defer r.Close()
		reads, writes = append(reads, r), append(writes, w)
	}
	cmd.Stdout, cmd.Stderr = writes[0], writes[1]
	err = cmd.Start()
	for _, w := range writes {
		w.Close()
	}
	if err != nil {
		return fmt.Errorf("the command could not be started: %w", err)
	}
	pgid := cmd.Process.Pid
	copied := make(chan struct{})
	var copying sync.WaitGroup
	for i, r := range reads {
		copying.Add(1)
		go func() {
			defer copying.Done()
			io.Copy(outs[i], r)
		}()
	}
	go func() { copying.Wait(); close(copied) }()
	exited := make(chan error, 1)
	go func() {
		werr := cmd.Wait()
		select {
		case <-copied:
		case <-time.After(drain):
			// Something it left keeps the pipes open: it goes too.
			syscall.Kill(-pgid, syscall.SIGKILL)
			select {
			case <-copied:
			case <-time.After(time.Second):
				// One that left the group: stop reading it.
				for _, r := range reads {
					r.Close()
				}
				<-copied
			}
		}
		exited <- werr
	}()
	deadline := time.NewTimer(spec.Timeout)
	defer deadline.Stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	var killAt <-chan time.Time
	stop := func() {
		if killAt == nil {
			syscall.Kill(-pgid, syscall.SIGTERM)
			killAt = time.After(Grace)
		}
	}
	for {
		select {
		case werr := <-exited:
			// Whatever it left behind goes with it: it was given secrets.
			syscall.Kill(-pgid, syscall.SIGKILL)
			res.OutCut, res.ErrCut = outs[0].cut, outs[1].cut
			var ee *exec.ExitError
			switch {
			case werr == nil:
			case errors.As(werr, &ee):
				res.Exit = ee.ExitCode()
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					res.Signal = ws.Signal().String()
				}
			default:
				return werr
			}
			return nil
		case <-deadline.C:
			res.TimedOut = true
			stop()
		case <-tick.C:
			if _, err := os.Stat(filepath.Join(spec.Dir, CancelFile)); err == nil && !res.Cancelled {
				res.Cancelled = true
				stop()
			}
		case <-killAt:
			syscall.Kill(-pgid, syscall.SIGKILL)
		}
	}
}

// capped keeps the first left bytes written and counts the rest.
type capped struct {
	w    io.Writer
	left int64
	cut  int64
}

func (c *capped) Write(p []byte) (int, error) {
	n := len(p)
	keep := p
	if int64(len(keep)) > c.left {
		keep = keep[:c.left]
	}
	if len(keep) > 0 {
		if _, err := c.w.Write(keep); err != nil {
			return 0, err
		}
		c.left -= int64(len(keep))
	}
	c.cut += int64(n - len(keep))
	return n, nil
}

// Redacted is what a secret is replaced with in a run's output.
const Redacted = "[redacted by psps]"

// RedactValues are the strings to take out of output for secrets: each
// value, and each long line of one that spans lines (a key printed in
// part).
func RedactValues(values []string) []string {
	var out []string
	for _, v := range values {
		v = strings.TrimSpace(v)
		if len(v) < 6 {
			// Too short to tell from ordinary text.
			continue
		}
		out = append(out, v)
		if strings.Contains(v, "\n") {
			for _, l := range strings.Split(v, "\n") {
				if l = strings.TrimSpace(l); len(l) >= 16 && !strings.HasPrefix(l, "-----") {
					out = append(out, l)
				}
			}
		}
	}
	return out
}

// Redact takes every value out of b.
func Redact(b []byte, values []string) []byte {
	for _, v := range values {
		if v != "" && bytes.Contains(b, []byte(v)) {
			b = bytes.ReplaceAll(b, []byte(v), []byte(Redacted))
		}
	}
	return b
}

func redactFile(p string, values []string) {
	if len(values) == 0 {
		return
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return
	}
	if r := Redact(b, values); !bytes.Equal(r, b) {
		os.WriteFile(p, r, 0o600)
	}
}

// Profile is the Seatbelt profile a run is held to: deny names psps's own
// folders (and the sockets in them), and the rest are opened again, read
// only or read and write, inside them.
func Profile(deny, read, write []string) string {
	var b strings.Builder
	b.WriteString("(version 1)\n(allow default)\n")
	for _, p := range deny {
		fmt.Fprintf(&b, "(deny file-read* file-write* (subpath %s))\n", sbQuote(p))
		fmt.Fprintf(&b, "(deny network-outbound (remote unix-socket (subpath %s)))\n", sbQuote(p))
	}
	for _, p := range read {
		fmt.Fprintf(&b, "(allow file-read* (subpath %s))\n", sbQuote(p))
	}
	for _, p := range write {
		fmt.Fprintf(&b, "(allow file-read* file-write* (subpath %s))\n", sbQuote(p))
	}
	return b.String()
}

func sbQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// Held is whether the run folder's lock is held: its supervisor still
// lives. A folder with no lock file has none.
func Held(dir string) bool {
	f, err := os.OpenFile(filepath.Join(dir, LockFile), os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// ReadResult is the run's result, once it has one.
func ReadResult(dir string) (Result, bool) {
	b, err := os.ReadFile(filepath.Join(dir, ResultFile))
	if err != nil {
		return Result{}, false
	}
	var r Result
	if json.Unmarshal(b, &r) != nil {
		return Result{}, false
	}
	return r, true
}
