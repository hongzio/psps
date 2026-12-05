package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/event"
	"github.com/hongzio/psps/internal/shimproto"
)

// A turn claude starts on another session's message shows that message,
// read from the session's transcript, ahead of the turn.
func TestPeerMessage(t *testing.T) {
	e := newTestEnv(t)
	m, stop := e.daemon()
	defer stop()
	a, err := m.CreateAgent(context.Background(), api.CreateAgent{Isolation: "dev", Kind: driver.Claude})
	if err != nil {
		t.Fatal(err)
	}
	r, err := m.runtime(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	e.waitFor("its driver", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.drv != nil })

	project := filepath.Join(e.home, ".claude", "projects", "-home-agent-work")
	os.MkdirAll(project, 0o700)
	os.WriteFile(filepath.Join(project, "s1.jsonl"), []byte(`{"type":"queue-operation","content":"x"}
{"type":"user","uuid":"c1","isMeta":true,"origin":{"kind":"peer","name":"helper-fb","body":"Do ① first."},"message":{"role":"user","content":"Another Claude session sent a message: ..."}}
{"type":"user","uuid":"c2","message":{"role":"user","content":"<task-notification>done</task-notification>"}}
`), 0o600)
	lifecycle := func(seq int64, cmd string) shimproto.Record {
		return shimproto.Record{Seq: seq, Time: time.Now(), Dir: shimproto.DirOut,
			Line: `{"type":"command_lifecycle","command_uuid":"` + cmd + `","state":"started","session_id":"s1"}`}
	}

	was := peerWait
	peerWait = []time.Duration{0}
	t.Cleanup(func() { peerWait = was })
	if _, text := r.peerMessage(lifecycle(1<<40, "c2")); text != "" {
		t.Fatalf("a turn not on another session's message: %q", text)
	}
	if _, text := r.peerMessage(lifecycle(1<<40, "zz")); text != "" {
		t.Fatalf("an entry the transcript lacks: %q", text)
	}
	item, text := r.peerMessage(lifecycle(1<<40, "c1"))
	if item != "c1" || text != driver.PeerLetter("helper-fb", "Do ① first.") {
		t.Fatalf("%q %q", item, text)
	}

	r.observe(lifecycle(1<<40, "c1"), 1<<40, item, text)
	evs, err := m.store.Events(a.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	last := evs[len(evs)-1]
	if last.Kind != event.KindUser || last.Text != text || last.Item != "c1" {
		t.Fatalf("%+v", last)
	}
	if _, text := r.peerMessage(lifecycle(1<<40, "c1")); text != "" {
		t.Fatal("a record already committed is not read again")
	}
}
