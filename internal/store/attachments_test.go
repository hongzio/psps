package store

import (
	"reflect"
	"testing"
	"time"

	"github.com/hongzio/psps/internal/driver"
)

// A message's images are kept with it in the outbox, and the agent holds
// their names from the moment it is recorded; a fork holds them too, and
// deleting an agent lets go of its own.
func TestAttachmentsAreHeldByTheirAgents(t *testing.T) {
	s := open(t)
	now := time.Now()
	for _, iso := range []string{"dev", "prod"} {
		if err := s.PutIsolation(Isolation{ID: iso, Name: iso, Container: "c-" + iso, Image: "i", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range []Agent{
		{ID: "a1", Kind: driver.Claude, IsolationID: "dev", Workdir: "/w", CreatedAt: now},
		{ID: "a2", Kind: driver.Claude, IsolationID: "dev", Workdir: "/w", CreatedAt: now},
		{ID: "b1", Kind: driver.Codex, IsolationID: "prod", Workdir: "/w", CreatedAt: now},
	} {
		if err := s.CreateAgent(a); err != nil {
			t.Fatal(err)
		}
	}
	paths := []string{"/h/aa.png", "/h/bb.jpg"}
	id, err := s.AddMessage("a1", Pending{Text: "look", After: 5, Images: paths}, []string{"aa.png", "bb.jpg"})
	if err != nil {
		t.Fatal(err)
	}
	s.AddPending("a1", "plain", 6)
	ps, err := s.Pending("a1")
	if err != nil || len(ps) != 2 || !reflect.DeepEqual(ps[0], Pending{ID: id, Text: "look", After: 5, Images: paths}) || ps[1].Images != nil {
		t.Fatalf("pending %+v %v", ps, err)
	}
	// The same image again is held once.
	s.AddMessage("a1", Pending{Text: "again", Images: paths[:1]}, []string{"aa.png"})
	if ns, _ := s.Attachments("a1"); !reflect.DeepEqual(ns, []string{"aa.png", "bb.jpg"}) {
		t.Fatalf("held %v", ns)
	}

	s.AddMessage("b1", Pending{Text: "x", Images: []string{"/h/aa.png"}}, []string{"aa.png"})
	if err := s.CopyAttachments("a1", "a2"); err != nil {
		t.Fatal(err)
	}
	if ns, _ := s.Attachments("a2"); !reflect.DeepEqual(ns, []string{"aa.png", "bb.jpg"}) {
		t.Fatalf("the fork holds %v", ns)
	}

	held := func(name, iso string, in, any bool) {
		t.Helper()
		gotIn, gotAny, err := s.AttachmentHeld(name, iso)
		if err != nil || gotIn != in || gotAny != any {
			t.Fatalf("%s in %s: %v %v %v", name, iso, gotIn, gotAny, err)
		}
	}
	for _, id := range []string{"a1", "a2"} {
		if err := s.DeleteAgent(id); err != nil {
			t.Fatal(err)
		}
	}
	held("aa.png", "dev", false, true) // b1 in prod still has it
	held("bb.jpg", "dev", false, false)
	held("aa.png", "prod", true, true)
	if err := s.DeleteAgent("b1"); err != nil {
		t.Fatal(err)
	}
	held("aa.png", "prod", false, false)
}
