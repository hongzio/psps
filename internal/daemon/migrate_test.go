package daemon

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/event"
	"github.com/hongzio/psps/internal/isolation"
)

// An isolation moved to krun is the same isolation: its ID, agents and
// sessions, on copies of its volumes. One from gero's time keeps gero's
// paths there.
func TestAnIsolationMovesToKrunWithItsVolumes(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	m, stop := e.daemon()
	defer stop()
	a, err := m.CreateAgent(ctx, api.CreateAgent{Isolation: "dev", Kind: driver.Codex, Prompt: "one"})
	if err != nil {
		t.Fatal(err)
	}
	e.waitFor("first answer", func() bool { return e.hasAssistant(a.ID, "echo: one") && status(m, a.ID) == event.StatusIdle })

	iso, err := m.MigrateIsolation(ctx, "dev", isolation.RuntimeKrun, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	to := "krun-" + testCtr
	if iso.ID != testIsoID || iso.Container != to || !isolation.IsKrun(iso.Container) || !isolation.Gero(iso.Container) ||
		isolation.StateRoot(iso.Container) != "/var/lib/gero" || !m.fromGero(iso.ID) {
		t.Fatalf("moved: %+v", iso)
	}
	if rec, _ := e.st.Isolation(testIsoID); rec.Container != to {
		t.Fatalf("stored: %+v", rec)
	}
	want := []string{testCtr + "-home>" + to + "-home", testCtr + "-state>" + to + "-state"}
	if !slices.Equal(e.fc.copies, want) {
		t.Fatalf("copies %q", e.fc.copies)
	}
	if st, _ := e.fc.State(ctx, testCtr); st == "running" {
		t.Fatal("its container still runs")
	}
	if err := m.Send(a.ID, "two"); err != nil {
		t.Fatal(err)
	}
	e.waitFor("a turn in krun", func() bool { return e.hasAssistant(a.ID, "echo: two") })

	if _, err := m.MigrateIsolation(ctx, "dev", isolation.RuntimeKrun, false, nil); err == nil || !strings.Contains(err.Error(), "already") {
		t.Fatalf("a second move: %v", err)
	}
}

// A move that fails leaves the isolation in its container, as it was.
func TestAFailedMoveToKrunPutsTheIsolationBack(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	m, stop := e.daemon()
	defer stop()
	e.fc.refuseCopy = testCtr + "-state"
	if _, err := m.MigrateIsolation(ctx, "dev", isolation.RuntimeKrun, false, nil); err == nil || !strings.Contains(err.Error(), "back in its container") {
		t.Fatalf("migrate: %v", err)
	}
	if rec, _ := e.st.Isolation(testIsoID); rec.Container != testCtr {
		t.Fatalf("stored: %+v", rec)
	}
	if st, _ := e.fc.State(ctx, testCtr); st != "running" {
		t.Fatalf("its container is %s", st)
	}
	if _, err := m.MigrateIsolation(ctx, "dev", "container", false, nil); err == nil {
		t.Fatal("moved to container")
	}
}
