package vmexec

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Server runs the commands of the connections it is given.
type Server struct {
	// Env is every command's environment before its own.
	Env []string
	// Shutdown ends the VM's main process, giving it grace; it returns at
	// once.
	Shutdown func(grace time.Duration)
	// Status is how the VM's start goes; nil is ready from the first.
	// Commands are refused until it is Ready.
	Status func() InitStatus
}

// Listen listens on the vsock port.
func Listen(port uint32) (net.Listener, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("vsock: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: port}); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("vsock bind %d: %w", port, err)
	}
	if err := unix.Listen(fd, 64); err != nil {
		unix.Close(fd)
		return nil, err
	}
	// Go's net package knows no vsock addresses: FileListener and FileConn
	// refuse its sockets, so they are files here.
	return &vsockListener{fd: fd}, nil
}

type vsockListener struct{ fd int }

func (l *vsockListener) Accept() (net.Conn, error) {
	for {
		nfd, _, err := unix.Accept4(l.fd, unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
		if err == unix.EINTR || err == unix.ECONNABORTED {
			continue
		}
		if err != nil {
			return nil, err
		}
		// Non-blocking, so the runtime's poller takes it.
		return &vsockConn{File: os.NewFile(uintptr(nfd), "vsock")}, nil
	}
}

func (l *vsockListener) Close() error   { return unix.Close(l.fd) }
func (l *vsockListener) Addr() net.Addr { return vsockAddr{} }

type vsockConn struct{ *os.File }

func (c *vsockConn) LocalAddr() net.Addr  { return vsockAddr{} }
func (c *vsockConn) RemoteAddr() net.Addr { return vsockAddr{} }

type vsockAddr struct{}

func (vsockAddr) Network() string { return "vsock" }
func (vsockAddr) String() string  { return "vsock" }

// Serve serves l until it fails.
func (s *Server) Serve(l net.Listener) error {
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		go s.handle(c)
	}
}

func (s *Server) handle(c net.Conn) {
	defer c.Close()
	r := bufio.NewReaderSize(c, 64<<10)
	req, err := ReadRequest(r)
	if err != nil {
		return
	}
	fw := NewWriter(c)
	switch {
	case req.Ping:
		fw.Frame(FrameExit, EncodeExit(0))
		return
	case req.Shutdown:
		if s.Shutdown == nil {
			fw.Frame(FrameError, []byte("this VM cannot be shut down"))
			return
		}
		s.Shutdown(time.Duration(req.Grace) * time.Second)
		fw.Frame(FrameExit, EncodeExit(0))
		return
	case req.Status:
		b, _ := json.Marshal(s.status())
		fw.Frame(FrameStdout, b)
		fw.Frame(FrameExit, EncodeExit(0))
		return
	case req.Clock != 0:
		off, err := setClock(req.Clock)
		if err != nil {
			fw.Frame(FrameError, []byte(err.Error()))
			return
		}
		fw.Frame(FrameStdout, []byte(strconv.FormatInt(int64(off), 10)))
		fw.Frame(FrameExit, EncodeExit(0))
		return
	case len(req.Argv) == 0:
		fw.Frame(FrameError, []byte("no command"))
		return
	}
	if st := s.status(); !st.Ready {
		fw.Frame(FrameError, []byte("the VM is not ready yet: "+st.Doing))
		return
	}
	code, err := s.run(req, r, fw)
	if err != nil {
		fw.Frame(FrameError, []byte(err.Error()))
		return
	}
	fw.Frame(FrameExit, EncodeExit(code))
}

// setClock sets the VM's clock to mac, the Mac's time in Unix
// nanoseconds, if it is more than ClockSlack off, and says how far ahead
// of it it was.
func setClock(mac int64) (time.Duration, error) {
	off := time.Duration(time.Now().UnixNano() - mac)
	if off.Abs() <= ClockSlack {
		return off, nil
	}
	ts := unix.NsecToTimespec(mac)
	if err := unix.ClockSettime(unix.CLOCK_REALTIME, &ts); err != nil {
		return off, fmt.Errorf("setting the clock: %w", err)
	}
	return off, nil
}

func (s *Server) status() InitStatus {
	if s.Status == nil {
		return InitStatus{Ready: true}
	}
	return s.Status()
}

// outputGrace is how long a command's output is still read after it
// exits: what it started may hold it open for good.
const outputGrace = time.Second

func (s *Server) run(req Request, r io.Reader, fw *Writer) (int, error) {
	cred, home, err := lookupUser(req.User)
	if err != nil {
		return 0, err
	}
	env := mergeEnv(s.Env, []string{"HOME=" + home}, req.Env)
	path, err := lookPath(req.Argv[0], env)
	if err != nil {
		return 0, err
	}
	cmd := &exec.Cmd{Path: path, Args: req.Argv, Env: env, Dir: req.Workdir}
	if cmd.Dir == "" {
		cmd.Dir = "/"
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred, Setsid: true}

	var (
		stdin   io.WriteCloser
		outputs []*os.File
		toClose []*os.File
		pty     *os.File
	)
	if req.TTY {
		master, slave, err := openPTY(req.Rows, req.Cols)
		if err != nil {
			return 0, err
		}
		pty = master
		cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
		cmd.SysProcAttr.Setctty = true
		cmd.SysProcAttr.Ctty = 0
		toClose = append(toClose, slave)
		outputs = append(outputs, master)
		if req.Stdin {
			stdin = master
		}
	} else {
		if req.Stdin {
			pr, pw, err := os.Pipe()
			if err != nil {
				return 0, err
			}
			cmd.Stdin, stdin = pr, pw
			toClose = append(toClose, pr)
		}
		or, ow, err := os.Pipe()
		if err != nil {
			return 0, err
		}
		er, ew, err := os.Pipe()
		if err != nil {
			return 0, err
		}
		cmd.Stdout, cmd.Stderr = ow, ew
		toClose = append(toClose, ow, ew)
		outputs = append(outputs, or, er)
	}
	err = cmd.Start()
	for _, f := range toClose {
		f.Close()
	}
	if err != nil {
		for _, f := range outputs {
			f.Close()
		}
		if stdin != nil && stdin != pty {
			stdin.Close()
		}
		return 0, err
	}

	var copying sync.WaitGroup
	types := []byte{FrameStdout, FrameStderr}
	for i, f := range outputs {
		copying.Add(1)
		go func() {
			defer copying.Done()
			io.Copy(fw.Stream(types[i]), f)
		}()
	}

	// What the client sends: stdin, signals, resizes. The client gone
	// before the command ends it.
	exited := make(chan struct{})
	go func() {
		stdinOpen := stdin != nil
		for {
			t, p, err := ReadFrame(r)
			if err != nil {
				select {
				case <-exited:
				default:
					cmd.Process.Signal(syscall.SIGTERM)
				}
				if stdinOpen && stdin != pty {
					stdin.Close()
				}
				return
			}
			switch t {
			case FrameStdin:
				if stdinOpen {
					if _, err := stdin.Write(p); err != nil && stdin != pty {
						stdin.Close()
						stdinOpen = false
					}
				}
			case FrameStdinEOF:
				if stdinOpen && stdin != pty {
					stdin.Close()
					stdinOpen = false
				}
			case FrameSignal:
				if len(p) == 1 {
					cmd.Process.Signal(syscall.Signal(p[0]))
				}
			case FrameResize:
				if rows, cols, ok := DecodeSize(p); ok && pty != nil {
					unix.IoctlSetWinsize(int(pty.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols})
				}
			}
		}
	}()

	werr := cmd.Wait()
	close(exited)
	for _, f := range outputs {
		f.SetReadDeadline(time.Now().Add(outputGrace))
	}
	copying.Wait()
	for _, f := range outputs {
		f.Close()
	}
	code := 0
	if werr != nil {
		var ee *exec.ExitError
		if !errors.As(werr, &ee) {
			return 0, werr
		}
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = 128 + int(ws.Signal())
		} else {
			code = ee.ExitCode()
		}
	}
	return code, nil
}

func openPTY(rows, cols uint16) (master, slave *os.File, err error) {
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("pty: %w", err)
	}
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		unix.Close(fd)
		return nil, nil, fmt.Errorf("pty unlock: %w", err)
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		unix.Close(fd)
		return nil, nil, fmt.Errorf("pty number: %w", err)
	}
	if rows > 0 && cols > 0 {
		unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols})
	}
	sfd, err := unix.Open("/dev/pts/"+strconv.Itoa(n), unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		unix.Close(fd)
		return nil, nil, fmt.Errorf("pty slave: %w", err)
	}
	// Non-blocking, so the poller takes it and a read can time out.
	unix.SetNonblock(fd, true)
	return os.NewFile(uintptr(fd), "ptmx"), os.NewFile(uintptr(sfd), "pts"), nil
}

// mergeEnv is layers of KEY=VALUE lists, each overriding the ones before.
func mergeEnv(layers ...[]string) []string {
	var keys []string
	vals := map[string]string{}
	for _, l := range layers {
		for _, kv := range l {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				continue
			}
			if _, seen := vals[k]; !seen {
				keys = append(keys, k)
			}
			vals[k] = v
		}
	}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+vals[k])
	}
	return out
}

func lookPath(name string, env []string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	path := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = v
		}
	}
	for _, dir := range filepath.SplitList(path) {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s: executable file not found in $PATH", name)
}

// lookupUser is the credential and home of a user as `container exec -u`
// takes one: a name or uid, with an optional :group (name or gid).
func lookupUser(spec string) (*syscall.Credential, string, error) {
	if spec == "" {
		spec = "root"
	}
	u, g, hasGroup := strings.Cut(spec, ":")
	passwd := readColon("/etc/passwd")
	var (
		uid, gid uint32
		home     = "/"
		name     string
		found    bool
	)
	if n, err := strconv.ParseUint(u, 10, 32); err == nil {
		uid = uint32(n)
		for _, f := range passwd {
			if len(f) >= 6 && f[2] == u {
				name, home, found = f[0], f[5], true
				gid = parseID(f[3])
				break
			}
		}
		if !found {
			gid = uid
		}
	} else {
		for _, f := range passwd {
			if len(f) >= 6 && f[0] == u {
				uid, gid, name, home, found = parseID(f[2]), parseID(f[3]), f[0], f[5], true
				break
			}
		}
		if !found {
			return nil, "", fmt.Errorf("user %s not found", u)
		}
	}
	groups := map[uint32]bool{}
	if hasGroup {
		if n, err := strconv.ParseUint(g, 10, 32); err == nil {
			gid = uint32(n)
		} else {
			ok := false
			for _, f := range readColon("/etc/group") {
				if len(f) >= 3 && f[0] == g {
					gid, ok = parseID(f[2]), true
					break
				}
			}
			if !ok {
				return nil, "", fmt.Errorf("group %s not found", g)
			}
		}
	} else if name != "" {
		for _, f := range readColon("/etc/group") {
			if len(f) >= 4 && f[3] != "" {
				for _, m := range strings.Split(f[3], ",") {
					if m == name {
						groups[parseID(f[2])] = true
					}
				}
			}
		}
	}
	cred := &syscall.Credential{Uid: uid, Gid: gid, Groups: []uint32{}}
	for g := range groups {
		cred.Groups = append(cred.Groups, g)
	}
	if home == "" {
		home = "/"
	}
	return cred, home, nil
}

func parseID(s string) uint32 {
	n, _ := strconv.ParseUint(s, 10, 32)
	return uint32(n)
}

func readColon(path string) [][]string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out [][]string
	for line := range strings.SplitSeq(string(b), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, strings.Split(line, ":"))
		}
	}
	return out
}
