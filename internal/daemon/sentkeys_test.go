package daemon

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/event"
)

// A message sent again with its key, its first answer lost, reaches the
// agent once; one that was refused may be sent again.
func TestAMessageSentAgainArrivesOnce(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	m, stop := e.daemon()
	defer stop()
	a, err := m.CreateAgent(ctx, api.CreateAgent{Isolation: "dev", Kind: driver.Codex})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if _, err := m.MessageOnce(ctx, a.ID, api.Message{Text: "hello", Key: "k1"}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if _, err := m.MessageOnce(ctx, a.ID, api.Message{Text: "after", Key: "k2"}); err != nil {
		t.Fatal(err)
	}
	e.waitFor("an answer", func() bool { return e.hasAssistant(a.ID, "echo: after") })
	evs, _ := e.st.Events(a.ID, 0, 0)
	n := 0
	for _, ev := range evs {
		if ev.Kind == event.KindUser && strings.Contains(ev.Text, "hello") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("hello arrived %d times", n)
	}

	bad := api.Message{Text: "/stop now", Key: "k3"}
	for range 2 {
		if _, err := m.MessageOnce(ctx, a.ID, bad); err == nil {
			t.Fatal("/stop took a word")
		}
	}
	if len(m.sentKeys.sent) != 2 {
		t.Fatalf("%d keys kept, want the two that went", len(m.sentKeys.sent))
	}
}
