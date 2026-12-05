package driver

import (
	"testing"

	"github.com/hongzio/psps/internal/shimproto"
)

// A turn claude starts on another session's message is read as one, and
// the message from the transcript entry that carries it.
func TestClaudePeerTurn(t *testing.T) {
	rec := shimproto.Record{Seq: 7, Dir: shimproto.DirOut,
		Line: `{"type":"command_lifecycle","command_uuid":"ee2ab845-35c1","state":"started","uuid":"34cc","session_id":"a10e40a0-6c87"}`}
	if s, e, ok := ClaudePeerTurn(rec); !ok || s != "a10e40a0-6c87" || e != "ee2ab845-35c1" {
		t.Fatalf("%q %q %v", s, e, ok)
	}
	for _, l := range []string{
		`{"type":"command_lifecycle","command_uuid":"ee2ab845-35c1","state":"completed","session_id":"a10e40a0-6c87"}`,
		`{"type":"command_lifecycle","command_uuid":"../x","state":"started","session_id":"a10e40a0-6c87"}`,
		`{"type":"system","subtype":"init","session_id":"a10e40a0-6c87"}`,
	} {
		if _, _, ok := ClaudePeerTurn(shimproto.Record{Dir: shimproto.DirOut, Line: l}); ok {
			t.Fatalf("not a turn on a message: %s", l)
		}
	}
	if _, _, ok := ClaudePeerTurn(shimproto.Record{Dir: shimproto.DirIn, Line: rec.Line}); ok {
		t.Fatal("what psps wrote to claude is not claude's")
	}

	lines := `{"parentUuid":"ee2ab845-35c1","type":"assistant","uuid":"next"}
{"type":"user","uuid":"ee2ab845-35c1","isMeta":true,"origin":{"kind":"peer","from":"uds:/tmp/cc-socks/1.sock","name":"ee0c2107-fb","body":"[요청] ① 먼저"},"message":{"role":"user","content":"Another Claude session sent a message: ..."}}`
	from, body, ok := ClaudePeerMessage(lines, "ee2ab845-35c1")
	if !ok || from != "ee0c2107-fb" || body != "[요청] ① 먼저" {
		t.Fatalf("%q %q %v", from, body, ok)
	}
	if _, _, ok := ClaudePeerMessage(`{"type":"user","uuid":"u1","message":{"content":"task done"}}`, "u1"); ok {
		t.Fatal("an entry not from another session")
	}

	l, ok := ReadPeerLetter(PeerLetter(from, body))
	if !ok || l.From != from || l.Body != body {
		t.Fatalf("%+v %v", l, ok)
	}
	if _, ok := ReadPeerLetter(body); ok {
		t.Fatal("a plain message")
	}
}
