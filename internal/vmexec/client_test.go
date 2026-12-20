package vmexec

import (
	"bufio"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"
)

// serveOnce answers one connection on a socket in a temporary directory as
// answer says, after checking its request asks to set the clock.
func serveOnce(t *testing.T, answer func(*Writer)) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "exec.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		req, err := ReadRequest(bufio.NewReader(c))
		if err != nil || req.Clock == 0 || time.Since(time.Unix(0, req.Clock)).Abs() > time.Minute {
			t.Errorf("request %+v %v", req, err)
			return
		}
		answer(NewWriter(c))
	}()
	return sock
}

func TestSetClockSaysHowFarOff(t *testing.T) {
	sock := serveOnce(t, func(w *Writer) {
		w.Frame(FrameStdout, []byte("-75548000000000"))
		w.Frame(FrameExit, EncodeExit(0))
	})
	off, err := SetClock(sock, time.Second)
	if err != nil || off != -75548*time.Second {
		t.Fatalf("%v %v", off, err)
	}
}

// A shim from before Request.Clock takes it for a command with none.
func TestSetClockOnAnOldShim(t *testing.T) {
	sock := serveOnce(t, func(w *Writer) { w.Frame(FrameError, []byte("no command")) })
	if _, err := SetClock(sock, time.Second); !errors.Is(err, ErrNoClock) {
		t.Fatal(err)
	}
}
