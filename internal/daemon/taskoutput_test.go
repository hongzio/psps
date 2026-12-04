package daemon

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The script reads a task's output file from an offset, or its end, at
// most max bytes; a glob is its first match.
func TestTaskOutputScriptReads(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "tasks", "b1.output")
	os.MkdirAll(filepath.Dir(f), 0o755)
	os.WriteFile(f, []byte("0123456789"), 0o644)
	run := func(p, from, max string) (head, data string) {
		t.Helper()
		out, err := exec.Command("sh", "-c", taskOutputScript, "sh", p, from, max, "").CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		h, d, _ := strings.Cut(string(out), "psps:data\n")
		b, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(d), ""))
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return h, string(b)
	}
	if h, d := run(f, "-1", "100"); d != "0123456789" || !strings.Contains(h, " 0\n") {
		t.Fatalf("whole: %q %q", h, d)
	}
	if h, d := run(f, "-1", "4"); d != "6789" || !strings.Contains(h, " 6\n") {
		t.Fatalf("its end: %q %q", h, d)
	}
	if _, d := run(f, "7", "100"); d != "789" {
		t.Fatalf("from 7: %q", d)
	}
	if h, d := run(f, "10", "100"); d != "" || !strings.Contains(h, " 10\n") {
		t.Fatalf("nothing new: %q", d)
	}
	if h, d := run(f, "40", "100"); d != "0123456789" || !strings.Contains(h, " 0\n") {
		t.Fatalf("past its end, as after it was cut: %q %q", h, d)
	}
	if h, d := run(filepath.Join(dir, "*", "b1.output"), "-1", "100"); d != "0123456789" || !strings.Contains(h, "psps:path ") {
		t.Fatalf("a glob: %q %q", h, d)
	}
	if out, _ := exec.Command("sh", "-c", taskOutputScript, "sh", filepath.Join(dir, "*", "nope.output"), "-1", "100", "").CombinedOutput(); strings.TrimSpace(string(out)) != "psps:none" {
		t.Fatalf("none: %q", out)
	}
}

func TestTaskWrite(t *testing.T) {
	for target, want := range map[string]bool{
		"/tmp/dev.log": true, "/dev/null": true, "pipe:[123]": false, "socket:[9]": false,
		"/dev/pts/0": false, "/tmp/x.log (deleted)": false,
	} {
		if taskWrite(target) != want {
			t.Errorf("%s: %v", target, !want)
		}
	}
}
