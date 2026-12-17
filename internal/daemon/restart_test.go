package daemon

import (
	"context"
	"io"
	"log"
	"slices"
	"testing"
	"time"

	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/event"
	"github.com/hongzio/psps/internal/shim"
	"github.com/hongzio/psps/internal/shimproto"
	"github.com/hongzio/psps/internal/store"
)

// A new environment waits for the tasks the process runs in the
// background, which would die with it; a rewind does not.
func TestANewEnvironmentWaitsForWhatRunsInTheBackground(t *testing.T) {
	r := &runtime{restartWhenIdle: true}
	if r.envRestartDue(driver.State{Alive: true, Background: 1}) {
		t.Fatal("replaced with a task in the background")
	}
	if !r.envRestartDue(driver.State{Alive: true}) {
		t.Fatal("not replaced with nothing in the background")
	}
	if r.freeLocked(driver.State{Alive: true, Background: 1, Status: "idle"}) == false {
		t.Fatal("an agent waiting on its background for a new environment takes no turns")
	}
}

// Claude's new options wait for what its process runs in the background,
// as a new environment does, but for an approvals mode it switches to
// while it runs; Codex's reach its next turn, and options saved as they were
// replace nothing.
func TestNewOptionsWaitForWhatRunsInTheBackground(t *testing.T) {
	for _, c := range []struct {
		kind    driver.Kind
		was, o  driver.Options
		replace bool
	}{
		{driver.Claude, driver.Options{Approvals: driver.ApprovalsAuto}, driver.Options{Approvals: driver.ApprovalsAuto, Effort: "high"}, true},
		{driver.Claude, driver.Options{Approvals: driver.ApprovalsAuto}, driver.Options{Approvals: driver.ApprovalsAuto}, false},
		{driver.Claude, driver.Options{Approvals: driver.ApprovalsAsk}, driver.Options{Approvals: driver.ApprovalsAuto}, false},
		{driver.Claude, driver.Options{Approvals: driver.ApprovalsAsk}, driver.Options{Approvals: driver.ApprovalsNever}, true},
		{driver.Codex, driver.Options{Approvals: driver.ApprovalsAuto}, driver.Options{Approvals: driver.ApprovalsAuto, Effort: "high"}, false},
	} {
		d, err := driver.New(c.kind, "a1", "", c.was)
		if err != nil {
			t.Fatal(err)
		}
		d.Observe(shimproto.Record{Dir: shimproto.DirSys, Sys: &shimproto.Sys{Kind: shimproto.SysStarted, PID: 1, Argv: d.Command()}})
		r := &runtime{agent: store.Agent{ID: "a1", Kind: c.kind, Options: c.was}, drv: d}
		r.setOptions(c.o)
		st := r.drv.State()
		if st.Restart {
			t.Fatalf("%s %+v: replaced at once, whatever runs in the background", c.kind, c.o)
		}
		busy := st
		busy.Background = 1
		if r.envRestartDue(busy) {
			t.Fatalf("%s %+v: replaced with a task in the background", c.kind, c.o)
		}
		if got := r.envRestartDue(st); got != c.replace {
			t.Fatalf("%s %+v: replaced with nothing in the background = %v, want %v", c.kind, c.o, got, c.replace)
		}
	}
}

// stateDriver is a driver whose state is what a test says.
type stateDriver struct {
	driver.Driver
	st driver.State
}

func (d stateDriver) State() driver.State { return d.st }

// A reload refuses a process that is not idle, or runs tasks in the
// background that would end with it, and ends nothing then.
func TestAReloadWaitsForAnIdleProcessWithNothingInTheBackground(t *testing.T) {
	for _, c := range []struct {
		why string
		st  driver.State
	}{
		{"working", driver.State{Alive: true, Busy: true, Status: event.StatusWorking}},
		{"blocked", driver.State{Alive: true, Status: event.StatusBlocked}},
		{"starting", driver.State{Alive: true, Status: event.StatusStarting}},
		{"queued", driver.State{Alive: true, Status: event.StatusIdle, Queued: 1}},
		{"in the background", driver.State{Alive: true, Status: event.StatusIdle, Background: 1}},
	} {
		r := &runtime{caughtUp: true, att: &shim.Attachment{}, drv: stateDriver{st: c.st}}
		if err := r.reload(); err == nil || r.stopping || r.relaunch {
			t.Fatalf("%s: reloaded (%v)", c.why, err)
		}
	}
}

// A process asked to end that is still running after stopGrace is killed,
// and only that one: not one that ended, nor a later one asked to end.
func TestAProcessThatOutlivesTERMIsKilled(t *testing.T) {
	defer func(g time.Duration) { stopGrace = g }(stopGrace)
	stopGrace = time.Millisecond
	for _, c := range []struct {
		why   string
		after func(r *runtime)
		alive bool
		want  []string
	}{
		{"still running", func(*runtime) {}, true, []string{"TERM", "KILL"}},
		{"ended", func(r *runtime) { r.stopping = false }, false, []string{"TERM"}},
		{"replaced again", func(r *runtime) { r.stopGen++ }, true, []string{"TERM"}},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		r := &runtime{m: &Manager{log: log.New(io.Discard, "", 0)}, ctx: ctx, drv: stateDriver{st: driver.State{Alive: c.alive}}}
		r.stopping, r.stopGen = true, 1
		c.after(r)
		var sent []string
		r.endProcess(1, func(sig string) error { sent = append(sent, sig); return nil })
		cancel()
		if !slices.Equal(sent, c.want) {
			t.Fatalf("%s: sent %v, want %v", c.why, sent, c.want)
		}
	}
}
