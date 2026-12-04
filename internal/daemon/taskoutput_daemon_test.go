package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/store"
)

// tasksDriver says its agent runs tasks, with their output files.
type tasksDriver struct {
	driver.Driver
	tasks, ended []driver.Task
}

func (d tasksDriver) State() driver.State {
	st := d.Driver.State()
	st.Tasks, st.Ended = d.tasks, d.ended
	return st
}

// The output of an agent's task is read from its file in the isolation:
// a shell's as it is, from where it was read to; a subagent's transcript
// as what it said and did.
func TestTaskOutput(t *testing.T) {
	dir := t.TempDir()
	shell := filepath.Join(dir, "tasks", "b1.output")
	sub := filepath.Join(dir, "tasks", "a2.output")
	os.MkdirAll(filepath.Dir(shell), 0o755)
	os.WriteFile(shell, []byte("step 1\nstep 2\n"), 0o644)
	os.WriteFile(sub, []byte(`{"type":"user","message":{"role":"user","content":"Audit the config"}}
{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"config.yaml"}},{"type":"text","text":"Three gain sets."}]}}
`), 0o644)
	wrapDriver = func(agent string, d driver.Driver) driver.Driver {
		return tasksDriver{d, []driver.Task{{Kind: driver.TaskShell, ID: "b1", Description: "tests", Output: shell}},
			[]driver.Task{{Kind: driver.TaskAgent, ID: "a2", Description: "audit", Output: sub, Status: "completed"}}}
	}
	t.Cleanup(func() { wrapDriver = nil })
	e := newTestEnv(t)
	m, stop := e.daemon()
	defer stop()
	ctx := context.Background()
	a, err := m.CreateAgent(ctx, api.CreateAgent{Isolation: "dev", Kind: driver.Claude})
	if err != nil {
		t.Fatal(err)
	}
	e.waitFor("its tasks", func() bool { v, _ := m.Agent(a.ID); return len(v.State.Tasks) == 1 })

	out, err := m.TaskOutput(ctx, a.ID, "b1", "", -1)
	if err != nil || out.Text != "step 1\nstep 2\n" || out.From != 0 || out.To != 14 || out.Size != 14 || out.Rendered {
		t.Fatalf("%+v %v", out, err)
	}
	f, _ := os.OpenFile(shell, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("step 3 — 끝\n")
	f.Close()
	if out, err = m.TaskOutput(ctx, a.ID, "b1", "", out.To); err != nil || out.Text != "step 3 — 끝\n" || out.From != 14 {
		t.Fatalf("what was added: %+v %v", out, err)
	}
	if out, err = m.TaskOutput(ctx, a.ID, "a2", "", 0); err != nil || !out.Rendered || out.Text != "Audit the config\n\n→ Read config.yaml\nThree gain sets.\n" {
		t.Fatalf("a subagent's: %+v %v", out, err)
	}
	if _, err = m.TaskOutput(ctx, a.ID, "zz", "", -1); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("no such task: %v", err)
	}
	log := filepath.Join(dir, "app.log")
	os.WriteFile(log, []byte("served\n"), 0o644)
	if out, err = m.TaskOutput(ctx, a.ID, "b1", log, -1); err != nil || out.Text != "served\n" || !strings.HasSuffix(out.Path, "app.log") {
		t.Fatalf("a file it writes to: %+v %v", out, err)
	}
}
