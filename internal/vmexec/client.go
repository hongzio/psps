package vmexec

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"
)

// Session is one command's client side: its stdin goes to the VM as it is
// read, and its output comes back to Stdout and Stderr.
type Session struct {
	Stdin          io.Reader // nil unless the request has Stdin
	Stdout, Stderr io.Writer
	// Signals are passed on to the command; Resizes, rows and cols, to its
	// terminal.
	Signals <-chan byte
	Resizes <-chan [2]uint16
}

// ErrNoStart is a command that did not start in the VM.
type ErrNoStart struct{ Why string }

func (e ErrNoStart) Error() string { return "vmexec: " + e.Why }

// Run sends req on conn and relays the session until the command exits,
// returning its exit code.
func (s Session) Run(conn net.Conn, req Request) (int, error) {
	defer conn.Close()
	if err := WriteRequest(conn, req); err != nil {
		return 0, err
	}
	fw := NewWriter(conn)
	done := make(chan struct{})
	defer close(done)
	if req.Stdin && s.Stdin != nil {
		go func() {
			buf := make([]byte, 32<<10)
			for {
				n, err := s.Stdin.Read(buf)
				if n > 0 {
					if fw.Frame(FrameStdin, buf[:n]) != nil {
						return
					}
				}
				if err != nil {
					fw.Frame(FrameStdinEOF, nil)
					return
				}
			}
		}()
	}
	go func() {
		for {
			select {
			case sig := <-s.Signals:
				fw.Frame(FrameSignal, []byte{sig})
			case sz := <-s.Resizes:
				fw.Frame(FrameResize, EncodeSize(sz[0], sz[1]))
			case <-done:
				return
			}
		}
	}()
	r := bufio.NewReaderSize(conn, 64<<10)
	for {
		t, p, err := ReadFrame(r)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return 0, errors.New("vmexec: the VM closed the connection")
			}
			return 0, err
		}
		switch t {
		case FrameStdout:
			if s.Stdout != nil {
				s.Stdout.Write(p)
			}
		case FrameStderr:
			if s.Stderr != nil {
				s.Stderr.Write(p)
			}
		case FrameExit:
			return ExitCode(p)
		case FrameError:
			return 0, ErrNoStart{string(p)}
		}
	}
}

// Dial connects to a VM's exec socket.
func Dial(socket string, timeout time.Duration) (net.Conn, error) {
	c, err := net.DialTimeout("unix", socket, timeout)
	if err != nil {
		return nil, fmt.Errorf("the VM's exec socket: %w", err)
	}
	return c, nil
}

// Ping asks the VM behind socket whether it answers, within timeout.
func Ping(socket string, timeout time.Duration) error {
	return simple(socket, Request{Ping: true}, timeout)
}

// ErrNoStatus is a VM that says nothing of its start: its shim is from
// before shimproto.DiskVersion, and it is ready once it answers.
var ErrNoStatus = errors.New("vmexec: this VM says nothing of how its start goes")

// Status asks the VM behind socket how its start goes, within timeout.
func Status(socket string, timeout time.Duration) (InitStatus, error) {
	var st InitStatus
	c, err := Dial(socket, timeout)
	if err != nil {
		return st, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(timeout))
	if err := WriteRequest(c, Request{Status: true}); err != nil {
		return st, err
	}
	var out []byte
	for {
		t, p, err := ReadFrame(c)
		if err != nil {
			return st, fmt.Errorf("the VM did not answer: %w", err)
		}
		switch t {
		case FrameStdout:
			out = append(out, p...)
		case FrameExit:
			if err := json.Unmarshal(out, &st); err != nil {
				return st, fmt.Errorf("vmexec: status: %w", err)
			}
			return st, nil
		case FrameError:
			// An older shim takes the request for a command with none.
			return st, ErrNoStatus
		}
	}
}

// ErrNoClock is a VM whose shim cannot set its clock: it is from before
// Request.Clock.
var ErrNoClock = errors.New("vmexec: this VM cannot set its clock")

// SetClock sets the clock of the VM behind socket to the Mac's, if they are
// more than ClockSlack apart, within timeout, and says how far ahead of the
// Mac's it was.
func SetClock(socket string, timeout time.Duration) (time.Duration, error) {
	c, err := Dial(socket, timeout)
	if err != nil {
		return 0, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(timeout))
	if err := WriteRequest(c, Request{Clock: time.Now().UnixNano()}); err != nil {
		return 0, err
	}
	var out []byte
	for {
		t, p, err := ReadFrame(c)
		if err != nil {
			return 0, fmt.Errorf("the VM did not answer: %w", err)
		}
		switch t {
		case FrameStdout:
			out = append(out, p...)
		case FrameExit:
			n, err := strconv.ParseInt(string(out), 10, 64)
			if err != nil {
				return 0, fmt.Errorf("vmexec: clock: %q", out)
			}
			return time.Duration(n), nil
		case FrameError:
			// An older shim takes the request for a command with none.
			if string(p) == "no command" {
				return 0, ErrNoClock
			}
			return 0, ErrNoStart{string(p)}
		}
	}
}

// Shutdown asks the VM to end its main process, giving it grace to, and
// waits up to timeout for it to say it will.
func Shutdown(socket string, grace, timeout time.Duration) error {
	return simple(socket, Request{Shutdown: true, Grace: int(grace / time.Second)}, timeout)
}

func simple(socket string, req Request, timeout time.Duration) error {
	c, err := Dial(socket, timeout)
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(timeout))
	if err := WriteRequest(c, req); err != nil {
		return err
	}
	t, p, err := ReadFrame(c)
	if err != nil {
		return fmt.Errorf("the VM did not answer: %w", err)
	}
	if t == FrameError {
		return ErrNoStart{string(p)}
	}
	return nil
}
