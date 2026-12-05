package daemon

import (
	"context"
	"time"

	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/shimproto"
)

// A turn claude starts on a message another of its sessions sent (see
// driver.ClaudePeerTurn): the message is read from the session's transcript
// in the agent's isolation, for its conversation to show it, as it shows
// mail, ahead of the turn.

// peerScript prints the transcript lines of session ($2) that name entry
// ($3), from whichever project of home ($1) holds the session.
const peerScript = `for f in "$1"/.claude/projects/*/"$2".jsonl; do
  [ -f "$f" ] && grep -F -- "\"uuid\":\"$3\"" "$f"
done; true`

// peerWait is how long a transcript entry is looked for: claude writes
// its transcript a moment after it says the turn started.
var peerWait = []time.Duration{0, 200 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second}

// peerMessage is the event text of the message rec starts a turn on, if
// another session sent it and rec is not yet committed; "" otherwise. It
// reads the isolation, so it is called without the lock.
func (r *runtime) peerMessage(rec shimproto.Record) (entry, text string) {
	session, entry, ok := driver.ClaudePeerTurn(rec)
	if !ok {
		return "", ""
	}
	r.mu.Lock()
	a := r.agent
	r.mu.Unlock()
	if a.Kind != driver.Claude || rec.Seq <= a.LastSrc {
		return "", ""
	}
	_, container, home, err := r.m.viewerAgent(a.ID)
	if err != nil {
		r.m.log.Printf("agent %s: message from another session: %v", a.ID, err)
		return "", ""
	}
	for _, wait := range peerWait {
		select {
		case <-time.After(wait):
		case <-r.ctx.Done():
			return "", ""
		}
		ctx, cancel := context.WithTimeout(r.ctx, 10*time.Second)
		out, err := r.m.cli.RunAsAgent(ctx, container, "sh", "-c", peerScript, "sh", home, session, entry)
		cancel()
		if err != nil {
			r.m.log.Printf("agent %s: message from another session: %v", a.ID, err)
			return "", ""
		}
		if out == "" {
			continue
		}
		from, body, ok := driver.ClaudePeerMessage(out, entry)
		if !ok {
			// Another turn claude started itself, not on a message.
			return "", ""
		}
		return entry, driver.PeerLetter(from, body)
	}
	r.m.log.Printf("agent %s: message from another session: entry %s is not in transcript %s", a.ID, entry, session)
	return "", ""
}
