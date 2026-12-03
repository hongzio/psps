package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hongzio/psps/internal/isolation"
	"github.com/hongzio/psps/internal/krun"
	"github.com/hongzio/psps/internal/vmexec"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// krunCmd is not for people: the daemon runs a krun isolation's VM as
// `psps krun run DIR`, and a command in one as `psps krun exec`, the way
// it runs `container exec` for container's.
func krunCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: psps krun run DIR | exec [-i] [-t] [-u USER] [-w DIR] [-e K[=V]]... DIR -- ARGV...")
	}
	switch args[0] {
	case "run":
		if len(args) != 2 {
			return errors.New("usage: psps krun run DIR")
		}
		return krunRun(args[1])
	case "exec":
		return krunExec(args[1:])
	}
	return fmt.Errorf("unknown krun command %q", args[0])
}

// krunRun becomes the VM in dir. It holds dir's lock for as long as it
// lives, which is how the daemon knows the VM runs.
func krunRun(dir string) error {
	lock, err := os.OpenFile(filepath.Join(dir, "vm.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("the VM in %s runs already", dir)
	}
	if err := os.WriteFile(filepath.Join(dir, "vm.pid"), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		return err
	}
	err = krun.Run(dir)
	lock.Close()
	return err
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(s string) error { *m = append(*m, s); return nil }

// krunExec runs a command in a krun VM as `container exec` does in a
// container, with its exit code.
func krunExec(args []string) error {
	fs := flag.NewFlagSet("krun exec", flag.ContinueOnError)
	interactive := fs.Bool("i", false, "send stdin")
	tty := fs.Bool("t", false, "give the command a terminal")
	user := fs.String("u", "", "user[:group]")
	workdir := fs.String("w", "", "working directory")
	var envs multiFlag
	fs.Var(&envs, "e", "KEY=VALUE, or KEY for this process's own")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) < 3 || rest[1] != "--" {
		return errors.New("usage: psps krun exec [flags] DIR -- ARGV...")
	}
	dir, argv := rest[0], rest[2:]
	req := vmexec.Request{Argv: argv, User: *user, Workdir: *workdir, Stdin: *interactive, TTY: *tty}
	for _, e := range envs {
		if _, _, ok := strings.Cut(e, "="); ok {
			req.Env = append(req.Env, e)
		} else if v, ok := os.LookupEnv(e); ok {
			req.Env = append(req.Env, e+"="+v)
		}
	}

	fd := int(os.Stdin.Fd())
	raw := *tty && *interactive && term.IsTerminal(fd)
	if *tty {
		if t := os.Getenv("TERM"); t != "" {
			req.Env = append([]string{"TERM=" + t}, req.Env...)
		}
		if w, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil {
			req.Rows, req.Cols = uint16(h), uint16(w)
		}
	}
	conn, err := vmexec.Dial(isolation.KrunExecSocket(dir), 10*time.Second)
	if err != nil {
		return err
	}
	if raw {
		if st, err := term.MakeRaw(fd); err == nil {
			defer term.Restore(fd, st)
		}
	}

	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGWINCH)
	toVM := make(chan byte, 4)
	resizes := make(chan [2]uint16, 4)
	go func() {
		for s := range sigs {
			if s == syscall.SIGWINCH {
				if w, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil {
					resizes <- [2]uint16{uint16(h), uint16(w)}
				}
				continue
			}
			toVM <- byte(s.(syscall.Signal))
		}
	}()
	sess := vmexec.Session{Stdout: os.Stdout, Stderr: os.Stderr, Signals: toVM, Resizes: resizes}
	if *interactive {
		sess.Stdin = os.Stdin
	}
	code, err := sess.Run(conn, req)
	if err != nil {
		var ns vmexec.ErrNoStart
		if errors.As(err, &ns) {
			fmt.Fprintln(os.Stderr, "psps krun exec:", ns.Why)
			return exitCode(126)
		}
		return err
	}
	if code != 0 {
		return exitCode(code)
	}
	return nil
}
