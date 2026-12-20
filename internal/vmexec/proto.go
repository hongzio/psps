// Package vmexec runs commands in a krun isolation's VM, the way `container
// exec` does in a container's: psps-shim serves it in the VM, on a vsock
// port libkrun connects to a Unix socket on the Mac, and `psps krun exec`
// is its client.
//
// A connection carries one request, a JSON line, and then frames both
// ways: a type byte, a 4-byte big-endian length and that many bytes.
package vmexec

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// Port is the vsock port the VM serves on.
const Port = 1024

// Request is what a connection asks for.
type Request struct {
	// Ping asks only that the VM answer; Shutdown that it end its main
	// process, which ends the VM, giving it Grace seconds.
	Ping     bool `json:"ping,omitempty"`
	Shutdown bool `json:"shutdown,omitempty"`
	Grace    int  `json:"grace,omitempty"`
	// Status asks how the VM's start goes: a FrameStdout of InitStatus,
	// then FrameExit. Commands run only once it is Ready.
	Status bool `json:"status,omitempty"`
	// Clock is the Mac's time, in Unix nanoseconds, for the VM's clock to
	// be set to when the two are more than ClockSlack apart: a VM's clock
	// stands still while the Mac sleeps. The answer is a FrameStdout of
	// how far ahead of it the VM's clock was, in nanoseconds (behind is
	// negative), then FrameExit.
	Clock int64 `json:"clock,omitempty"`

	Argv    []string `json:"argv,omitempty"`
	Env     []string `json:"env,omitempty"`
	User    string   `json:"user,omitempty"` // name, uid or uid:gid; "" is root
	Workdir string   `json:"workdir,omitempty"`
	// Stdin is whether the client sends any; without it the command reads
	// /dev/null. TTY gives it a terminal of Rows by Cols.
	Stdin bool   `json:"stdin,omitempty"`
	TTY   bool   `json:"tty,omitempty"`
	Rows  uint16 `json:"rows,omitempty"`
	Cols  uint16 `json:"cols,omitempty"`
}

// ClockSlack is how far apart a VM's clock and the Mac's may be before
// the VM's is set.
const ClockSlack = time.Second

// Frame types.
const (
	// Client to VM.
	FrameStdin    byte = 1
	FrameStdinEOF byte = 2
	FrameSignal   byte = 3 // one byte, the signal's number
	FrameResize   byte = 4 // rows and cols, 2 bytes each
	// VM to client.
	FrameStdout byte = 10
	FrameStderr byte = 11
	FrameExit   byte = 12 // int32: the exit code, 128+n for signal n
	FrameError  byte = 13 // the command did not start: why
)

// maxFrame bounds one frame's payload, so a bad length is not allocated.
const maxFrame = 1 << 20

// WriteRequest writes req as the connection's first line.
func WriteRequest(w io.Writer, req Request) error {
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// ReadRequest reads the first line; r keeps whatever follows it.
func ReadRequest(r *bufio.Reader) (Request, error) {
	var req Request
	line, err := r.ReadBytes('\n')
	if err != nil {
		return req, err
	}
	err = json.Unmarshal(line, &req)
	return req, err
}

// Writer writes frames, one at a time from any goroutine.
type Writer struct {
	mu sync.Mutex
	w  io.Writer
}

func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

func (fw *Writer) Frame(t byte, p []byte) error {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	var h [5]byte
	h[0] = t
	binary.BigEndian.PutUint32(h[1:], uint32(len(p)))
	if _, err := fw.w.Write(h[:]); err != nil {
		return err
	}
	if len(p) == 0 {
		return nil
	}
	_, err := fw.w.Write(p)
	return err
}

// Stream is an io.Writer of one frame type, as a command's stdout is.
func (fw *Writer) Stream(t byte) io.Writer { return streamWriter{fw, t} }

type streamWriter struct {
	fw *Writer
	t  byte
}

func (s streamWriter) Write(p []byte) (int, error) {
	for off := 0; off < len(p); {
		n := min(len(p)-off, maxFrame)
		if err := s.fw.Frame(s.t, p[off:off+n]); err != nil {
			return off, err
		}
		off += n
	}
	return len(p), nil
}

// ReadFrame reads one frame.
func ReadFrame(r io.Reader) (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(h[1:])
	if n > maxFrame {
		return 0, nil, fmt.Errorf("vmexec: frame of %d bytes", n)
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		return 0, nil, err
	}
	return h[0], p, nil
}

// ExitCode decodes a FrameExit payload.
func ExitCode(p []byte) (int, error) {
	if len(p) != 4 {
		return 0, errors.New("vmexec: bad exit frame")
	}
	return int(int32(binary.BigEndian.Uint32(p))), nil
}

// EncodeExit encodes code for FrameExit.
func EncodeExit(code int) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(int32(code)))
	return b[:]
}

// EncodeSize encodes a terminal size for FrameResize.
func EncodeSize(rows, cols uint16) []byte {
	var b [4]byte
	binary.BigEndian.PutUint16(b[:2], rows)
	binary.BigEndian.PutUint16(b[2:], cols)
	return b[:]
}

// DecodeSize decodes a FrameResize payload.
func DecodeSize(p []byte) (rows, cols uint16, ok bool) {
	if len(p) != 4 {
		return 0, 0, false
	}
	return binary.BigEndian.Uint16(p[:2]), binary.BigEndian.Uint16(p[2:]), true
}
