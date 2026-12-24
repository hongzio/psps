package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/event"
	"github.com/hongzio/psps/internal/store"
)

// The web asks for events with ?view=web: only what its page draws. A
// conversation's bytes are nearly all tool calls, which the page shows
// folded to a line each, so a call's input is left out, and its output is
// only said to be there: the page asks for it (handleOutputs) as it is
// opened. Everyone else gets whole events.

// webEvent is an event as the web gets it. What the page knows (the agent)
// or never reads (the turn, a tool's input) is not there.
type webEvent struct {
	ID        int64           `json:"id,omitempty"`
	Src       int64           `json:"src,omitempty"`
	Time      *time.Time      `json:"time,omitempty"`
	Kind      event.Kind      `json:"kind"`
	Item      string          `json:"item,omitempty"`
	Text      string          `json:"text,omitempty"`
	Images    []string        `json:"images,omitempty"`
	Status    event.Status    `json:"status,omitempty"`
	Tool      *webTool        `json:"tool,omitempty"`
	Approval  *event.Approval `json:"approval,omitempty"`
	Rewind    *event.Rewind   `json:"rewind,omitempty"`
	Ephemeral bool            `json:"ephemeral,omitempty"`
}

type webTool struct {
	Name    string `json:"name,omitempty"`
	Summary string `json:"summary,omitempty"`
	IsError bool   `json:"is_error,omitempty"`
	// Out: it has output, to be asked for by the event's ID.
	Out bool `json:"out,omitempty"`
}

// The page shows the first outputLines of a tool's output, and never more
// than outputBytes of it.
const (
	outputLines = 40
	outputBytes = 16 << 10
)

// webView makes a page's events, in order: what one before said is not
// said again.
type webView struct {
	tools map[string][2]string // a running tool's name and summary, by item
	live  map[string]int       // bytes sent of a message or output under way, by item
}

func newWebView() *webView {
	return &webView{tools: map[string][2]string{}, live: map[string]int{}}
}

// event is e as the page gets it; false if it draws nothing of it.
func (v *webView) event(e event.Event) (webEvent, bool) {
	out := webEvent{ID: e.ID, Src: e.Src, Time: &e.Time, Kind: e.Kind, Item: e.Item, Text: e.Text, Images: e.Images,
		Status: e.Status, Approval: e.Approval, Rewind: e.Rewind, Ephemeral: e.Ephemeral}
	switch e.Kind {
	case event.KindDelta, event.KindToolOutput:
		sent, again := v.live[e.Item]
		if e.Kind == event.KindToolOutput && sent >= outputBytes {
			return webEvent{}, false
		}
		v.live[e.Item] = sent + len(e.Text)
		// The message's first says when it began, and where.
		if again {
			out = webEvent{Kind: e.Kind, Item: e.Item, Text: e.Text}
		}
	case event.KindAssistant, event.KindToolEnd:
		delete(v.live, e.Item)
	case event.KindTurnEnd:
		// What a stopped turn was writing is over: the page begins anew.
		clear(v.live)
	}
	if e.Tool != nil {
		t := &webTool{Name: e.Tool.Name, Summary: e.Tool.Summary, IsError: e.Tool.IsError}
		switch e.Kind {
		case event.KindToolStart:
			v.tools[e.Item] = [2]string{t.Name, t.Summary}
		case event.KindToolEnd:
			if was, ok := v.tools[e.Item]; ok {
				if was[0] == t.Name {
					t.Name = ""
				}
				if was[1] == t.Summary {
					t.Summary = ""
				}
				delete(v.tools, e.Item)
			}
			t.Out = strings.TrimSpace(e.Tool.Output) != ""
		}
		out.Tool = t
	}
	return out, true
}

func (v *webView) events(evs []event.Event) []webEvent {
	out := make([]webEvent, 0, len(evs))
	for _, e := range evs {
		if w, ok := v.event(e); ok {
			out = append(out, w)
		}
	}
	return out
}

// webTail is the end of a history as the web gets it. Asked, where the
// first event is in the middle of a turn, is the message that began it.
type webTail struct {
	Events  []webEvent `json:"events"`
	Earlier bool       `json:"earlier"`
	Asked   string     `json:"asked,omitempty"`
}

// askedBytes is how much of a message Asked says: a line is shown of it.
const askedBytes = 1 << 10

func (m *Manager) webTail(agentID string, before int64, limit int) (evs []event.Event, earlier bool, asked string, err error) {
	evs, earlier, asked, err = m.store.EventsWindow(agentID, before, limit)
	return evs, earlier, cutBytes(asked, askedBytes), err
}

// cutBytes is the first n bytes of s at most, no character cut in two.
func cutBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// clipOutput is as much of a tool's output as the page shows: its first
// lines, and how many more there are.
func clipOutput(s string) api.ToolOutput {
	s = strings.TrimSpace(s)
	total := strings.Count(s, "\n") + 1
	lines := strings.SplitN(s, "\n", outputLines+1)
	text := strings.Join(lines[:min(len(lines), outputLines)], "\n")
	text = cutBytes(text, outputBytes)
	return api.ToolOutput{Text: text, More: total - strings.Count(text, "\n") - 1}
}

// maxOutputs is how many events' outputs one request may ask for.
const maxOutputs = 200

// handleOutputs answers what the tool calls that ended with ?events=ID,ID
// put out, by event ID, as much as the page shows.
func (m *Manager) handleOutputs(w http.ResponseWriter, r *http.Request) {
	a, err := m.Agent(r.PathValue("id"))
	if err != nil {
		reply(w, nil, err)
		return
	}
	ids := strings.Split(r.URL.Query().Get("events"), ",")
	if len(ids) > maxOutputs {
		reply(w, nil, badRequest(fmt.Errorf("at most %d events at a time", maxOutputs)))
		return
	}
	out := map[int64]api.ToolOutput{}
	for _, s := range ids {
		id, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			reply(w, nil, badRequest(errors.New("events are IDs, with commas between")))
			return
		}
		e, err := m.store.Event(a.ID, id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			reply(w, nil, err)
			return
		}
		if e.Tool != nil {
			out[id] = clipOutput(e.Tool.Output)
		}
	}
	reply(w, out, nil)
}

// sizeHeader is a page of a history's size before it is compressed, which
// is what a browser counts it by as it comes.
const sizeHeader = "X-Psps-Size"

// replySized is reply, saying first how much is to come.
func replySized(w http.ResponseWriter, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		reply(w, nil, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(sizeHeader, strconv.Itoa(len(b)))
	w.Write(b)
}

// historyStart is what a followed history's ready event says: with a tail,
// whether there are events before it, and what was asked (webTail).
type historyStart struct {
	// Size, in a page's loading event, is how many bytes are to come.
	Size    int    `json:"size,omitempty"`
	Earlier *bool  `json:"earlier,omitempty"`
	Asked   string `json:"asked,omitempty"`
}

// history writes the events a page opens with, after how much they are (a
// loading event, sent at once), for the page to say how far it is. That
// says where they start too: a page cut off before they are all there goes
// on from the last it got, and is told that no more.
func (s *webStream) history(evs []event.Event, start historyStart) error {
	w := s.w
	var buf bytes.Buffer
	s.w = &buf
	defer func() { s.w = w }()
	for _, e := range evs {
		if err := s.write(e); err != nil {
			return err
		}
	}
	start.Size = buf.Len()
	b, _ := json.Marshal(start)
	if _, err := fmt.Fprintf(w, "event: loading\ndata: %s\n\n", b); err != nil {
		return err
	}
	s.flush()
	_, err := w.Write(buf.Bytes())
	return err
}

// liveEvery is how often a followed message's text is sent as it is
// written: the page draws no oftener, and each event sent costs a packet.
const liveEvery = 40 * time.Millisecond

// webStream writes events to a followed page. The first piece of a message
// goes at once, those that come within liveEvery of the last sent together.
type webStream struct {
	w     io.Writer
	flush func()
	view  *webView
	held  *event.Event // pieces of one item not sent yet, as one
	timer *time.Timer  // runs while a piece sent is recent
	quiet bool         // none is: the timer is not running
}

func newWebStream(w io.Writer, flush func()) *webStream {
	t := time.NewTimer(time.Hour)
	t.Stop()
	return &webStream{w: w, flush: flush, view: newWebView(), timer: t, quiet: true}
}

// write puts e on the stream, for a flush to send. A stored event has its
// ID as the stream's, which a browser that reconnects says it has.
func (s *webStream) write(e event.Event) error {
	v, ok := s.view.event(e)
	if !ok {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if e.ID != 0 {
		_, err = fmt.Fprintf(s.w, "id: %d\ndata: %s\n\n", e.ID, b)
	} else {
		_, err = fmt.Fprintf(s.w, "data: %s\n\n", b)
	}
	return err
}

// send sends e now, or holds it for the timer. What is held always goes
// before what came after it.
func (s *webStream) send(e event.Event) error {
	piece := e.Ephemeral && (e.Kind == event.KindDelta || e.Kind == event.KindToolOutput)
	if piece && !s.quiet {
		if s.held != nil && s.held.Kind == e.Kind && s.held.Item == e.Item {
			s.held.Text += e.Text
			return nil
		}
		err := s.release()
		s.held = &e
		return err
	}
	if err := s.release(); err != nil {
		return err
	}
	if err := s.write(e); err != nil {
		return err
	}
	s.flush()
	if piece {
		s.quiet = false
		s.timer.Reset(liveEvery)
	}
	return nil
}

func (s *webStream) release() error {
	if s.held == nil {
		return nil
	}
	e := *s.held
	s.held = nil
	return s.write(e)
}

// tick is the timer's end: what was held goes, or it is quiet again.
func (s *webStream) tick() error {
	if s.held == nil {
		s.quiet = true
		return nil
	}
	err := s.release()
	s.flush()
	s.timer.Reset(liveEvery)
	return err
}
