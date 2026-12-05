package driver

import (
	"cmp"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/hongzio/psps/internal/shimproto"
)

// Another claude session can send a running one a message (its SendMessage
// tool: a /btw side agent writing to its agent, say). Claude starts a turn
// on it by itself, and all its output says of it is that a command started;
// the message is in the session's transcript only, under the command's id.
// The daemon reads it from there (internal/daemon/peer.go) so the agent's
// conversation shows what started the turn.

// ClaudePeerTurn reads rec as claude starting a turn on a command nobody
// wrote to it: the transcript of session, entry the entry that carries the
// command.
func ClaudePeerTurn(rec shimproto.Record) (session, entry string, ok bool) {
	if rec.Dir != shimproto.DirOut || !strings.Contains(rec.Line, `"command_lifecycle"`) {
		return "", "", false
	}
	var m struct {
		Type      string `json:"type"`
		State     string `json:"state"`
		Command   string `json:"command_uuid"`
		SessionID string `json:"session_id"`
	}
	if json.Unmarshal([]byte(rec.Line), &m) != nil || m.Type != "command_lifecycle" || m.State != "started" ||
		!clID.MatchString(m.Command) || !clID.MatchString(m.SessionID) {
		return "", "", false
	}
	return m.SessionID, m.Command, true
}

// clID is an id claude gives a session or an entry, safe in a path and a
// pattern.
var clID = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z-]*$`)

// ClaudePeerMessage reads transcript lines for entry: the message another
// session sent, who sent it (the name it goes by) and what it says. ok is
// false where the entry is not one.
func ClaudePeerMessage(lines, entry string) (from, body string, ok bool) {
	for _, l := range strings.Split(lines, "\n") {
		var m struct {
			Type   string `json:"type"`
			UUID   string `json:"uuid"`
			Origin struct {
				Kind string `json:"kind"`
				Name string `json:"name"`
				From string `json:"from"`
				Body string `json:"body"`
			} `json:"origin"`
		}
		if json.Unmarshal([]byte(l), &m) != nil || m.Type != "user" || m.UUID != entry {
			continue
		}
		o := m.Origin
		if o.Kind != "peer" || strings.TrimSpace(o.Body) == "" {
			return "", "", false
		}
		from = strings.Join(strings.Fields(strings.ReplaceAll(cmp.Or(o.Name, o.From), "]", "")), " ")
		return cmp.Or(from, "another session"), o.Body, true
	}
	return "", "", false
}

// PeerLetter is, as the agent's conversation keeps it, a message another
// session of its CLI sent it: who from, ahead of what it says.
func PeerLetter(from, body string) string {
	return "[message from session " + from + ", another agent's, not your operator's]\n\n" + body
}

// PeerEnvelope is a PeerLetter taken apart.
type PeerEnvelope struct{ From, Body string }

var peerHead = regexp.MustCompile(`^\[message from session ([^\n\]]+), another agent's, not your operator's\]\n\n`)

// ReadPeerLetter is PeerLetter's reverse.
func ReadPeerLetter(text string) (PeerEnvelope, bool) {
	m := peerHead.FindStringSubmatch(text)
	if m == nil {
		return PeerEnvelope{}, false
	}
	return PeerEnvelope{From: m[1], Body: text[len(m[0]):]}, true
}
