package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/event"
)

// The web gets a tool call as the line it draws: not its input, only that
// there is output, and nothing twice.
func TestTheWebsEventsLeaveOutWhatItDoesNotDraw(t *testing.T) {
	long := strings.Repeat("y", 50_000)
	evs := []event.Event{
		{ID: 1, Agent: "a", Turn: "t", Kind: event.KindToolStart, Item: "i", Tool: &event.Tool{Name: "Bash", Summary: "make", Input: json.RawMessage(`{"command":"` + long + `"}`)}},
		{ID: 2, Agent: "a", Turn: "t", Kind: event.KindToolEnd, Item: "i", Tool: &event.Tool{Name: "Bash", Summary: "make", Output: long, IsError: true}},
		// Its start is on an earlier page.
		{ID: 3, Agent: "a", Turn: "t", Kind: event.KindToolEnd, Item: "j", Tool: &event.Tool{Name: "Read", Summary: "/x", Output: " \n"}},
	}
	got := newWebView().events(evs)
	b, _ := json.Marshal(got)
	if len(b) > 600 {
		t.Fatalf("%d bytes: %.600s", len(b), b)
	}
	if s := got[0].Tool; s.Name != "Bash" || s.Summary != "make" || s.Out {
		t.Errorf("start = %+v", s)
	}
	if e := got[1].Tool; e.Name != "" || e.Summary != "" || !e.Out || !e.IsError {
		t.Errorf("end = %+v", e)
	}
	if e := got[2].Tool; e.Name != "Read" || e.Summary != "/x" || e.Out {
		t.Errorf("end without its start = %+v", e)
	}
}

func TestClipOutput(t *testing.T) {
	var fifty []string
	for i := range 50 {
		fifty = append(fifty, fmt.Sprint(i))
	}
	for _, c := range []struct {
		in, text string
		more     int
	}{
		{"\none\ntwo\n", "one\ntwo", 0},
		{strings.Join(fifty, "\n"), strings.Join(fifty[:40], "\n"), 10},
		{strings.Join(fifty[:40], "\n"), strings.Join(fifty[:40], "\n"), 0},
		{strings.Repeat("한", 10_000), strings.Repeat("한", outputBytes/3), 0},
	} {
		if got := clipOutput(c.in); got != (api.ToolOutput{Text: c.text, More: c.more}) {
			t.Errorf("clipOutput(%.20q) = %d bytes, %d more", c.in, len(got.Text), got.More)
		}
	}
}

// The first piece of a message goes at once, those close after it as one,
// and before whatever follows them.
func TestAMessageUnderWayIsSentInFewerPieces(t *testing.T) {
	w := httptest.NewRecorder()
	flushes := 0
	s := newWebStream(w, func() { flushes++ })
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	piece := func(text string) event.Event {
		return event.Event{Agent: "a", Src: 7, Time: at, Kind: event.KindDelta, Item: "m", Text: text, Ephemeral: true}
	}
	sent := func() (out []webEvent) {
		for _, l := range strings.Split(w.Body.String(), "\n") {
			if d, ok := strings.CutPrefix(l, "data: "); ok {
				var e webEvent
				json.Unmarshal([]byte(d), &e)
				out = append(out, e)
			}
		}
		w.Body = &bytes.Buffer{}
		return out
	}
	s.send(piece("Hel"))
	if got := sent(); len(got) != 1 || got[0].Text != "Hel" || got[0].Src != 7 || got[0].Time == nil || flushes != 1 {
		t.Fatalf("first = %+v, %d flushes", got, flushes)
	}
	s.send(piece("lo"))
	s.send(piece(" there"))
	if got := sent(); len(got) != 0 {
		t.Fatalf("sent at once: %+v", got)
	}
	s.tick()
	if got := sent(); len(got) != 1 || got[0].Text != "lo there" || got[0].Time != nil {
		t.Fatalf("held = %+v", got)
	}
	s.send(piece("!"))
	s.send(event.Event{ID: 9, Src: 8, Time: at, Kind: event.KindAssistant, Item: "m", Text: "Hello there!"})
	if got := sent(); len(got) != 2 || got[0].Text != "!" || got[1].ID != 9 {
		t.Fatalf("the end = %+v", got)
	}
	s.tick()
	if !s.quiet || len(sent()) != 0 {
		t.Fatal("not quiet after nothing more came")
	}
}

// A page that lost its connection asks as it first did, saying what it has:
// it gets only what came since, not its history again.
func TestAReconnectedPageGoesOnWhereItWas(t *testing.T) {
	e := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	m, stop := e.daemon()
	defer stop()
	srv := httptest.NewServer(m.Handler())
	defer srv.Close()
	a, err := m.CreateAgent(ctx, api.CreateAgent{Isolation: "dev", Kind: driver.Codex})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Send(a.ID, "one"); err != nil {
		t.Fatal(err)
	}
	e.waitFor("an answer", func() bool { return e.hasAssistant(a.ID, "echo: one") })
	follow := func(last string) (ids []string, ready string) {
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v1/agents/"+a.ID+"/events?view=web&follow=1&tail=100", nil)
		if last != "" {
			req.Header.Set("Last-Event-ID", last)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		r := bufio.NewReader(resp.Body)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if id, ok := strings.CutPrefix(line, "id: "); ok {
				ids = append(ids, strings.TrimSpace(id))
			}
			if line == "event: ready\n" {
				ready, _ = r.ReadString('\n')
				return ids, strings.TrimSpace(ready)
			}
		}
	}
	ids, ready := follow("")
	if len(ids) < 2 || ready != `data: {"earlier":false}` {
		t.Fatalf("at first: %v, %s", ids, ready)
	}
	again, ready := follow(ids[len(ids)-2])
	if len(again) == 0 || again[0] != ids[len(ids)-1] || ready != `data: {}` {
		t.Fatalf("again after %s: %v, %s", ids[len(ids)-2], again, ready)
	}
}

// A page is told how much is to come before it comes, and counts each
// event for as much as the daemon did.
func TestAPageIsToldHowMuchItLoads(t *testing.T) {
	var out bytes.Buffer
	atFlush := ""
	s := newWebStream(&out, func() { atFlush = out.String() })
	if err := s.history([]event.Event{
		{ID: 9, Kind: event.KindUser, Text: "안녕"},
		{ID: 10, Kind: event.KindAssistant, Item: "m", Text: "hello"},
	}, historyStart{Earlier: new(true), Asked: "why"}); err != nil {
		t.Fatal(err)
	}
	var size int
	if _, err := fmt.Sscanf(atFlush, "event: loading\ndata: {\"size\":%d,\"earlier\":true,\"asked\":\"why\"}\n\n", &size); err != nil {
		t.Fatalf("sent first: %q, %v", atFlush, err)
	}
	rest := strings.TrimPrefix(out.String(), atFlush)
	if len(rest) != size {
		t.Fatalf("said %d bytes, sent %d", size, len(rest))
	}
	// As the page's heardPiece counts them.
	got := 0
	for _, block := range strings.Split(strings.TrimSuffix(rest, "\n\n"), "\n\n") {
		id, data, _ := strings.Cut(block, "\n")
		got += len(strings.TrimPrefix(data, "data: ")) + len(strings.TrimPrefix(id, "id: ")) + 13
	}
	if got != size {
		t.Fatalf("the page counts %d of %d bytes", got, size)
	}
}
