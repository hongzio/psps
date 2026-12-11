package driver

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/hongzio/psps/internal/event"
	"github.com/hongzio/psps/internal/shimproto"
)

// Files as psps keeps them: two images and a PDF.
const (
	nameA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.png"
	nameB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.jpg"
	nameC = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc-보고서 v2.pdf"
	dir   = "/home/agent/.local/share/psps/attachments/"
	imgA  = dir + nameA
	imgB  = dir + nameB
	docC  = dir + nameC
)

// claudeUsers are the user messages among the lines d writes next, as
// written.
func claudeUsers(t *testing.T, d *claude) []string {
	t.Helper()
	var out []string
	for _, l := range d.Next() {
		var m map[string]any
		json.Unmarshal(l, &m)
		if m["type"] == "user" {
			out = append(out, string(l))
		}
	}
	return out
}

func userEvent(evs []event.Event) (event.Event, bool) {
	for _, e := range evs {
		if e.Kind == event.KindUser {
			return e, true
		}
	}
	return event.Event{}, false
}

// Claude is handed a message's images as their paths, in a text block of
// their own after the message's, to open with its Read tool; the
// conversation shows the message's text and the images' names.
func TestClaudeImagesGoAsPathsToRead(t *testing.T) {
	d := newClaude("a1", "s1", Options{})
	tp := &tape{}
	d.Observe(tp.add(shimproto.DirSys, "", &shimproto.Sys{Kind: shimproto.SysStarted, PID: 1, Argv: d.Command()}))
	d.Observe(tp.out(`{"type":"system","subtype":"init","session_id":"s1"}`))

	d.Send("what is wrong here?", imgA, imgB)
	ls := claudeUsers(t, d)
	if len(ls) != 1 {
		t.Fatalf("lines %q", ls)
	}
	var m struct {
		Message struct {
			Content []clBlock `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(ls[0]), &m); err != nil {
		t.Fatal(err)
	}
	bs := m.Message.Content
	if len(bs) != 2 || bs[0].Text != "what is wrong here?" || !strings.HasPrefix(bs[1].Text, filesHead) ||
		!strings.Contains(bs[1].Text, "Read tool") || !strings.HasSuffix(bs[1].Text, "\n"+imgA+"\n"+imgB) {
		t.Fatalf("content %+v", bs)
	}
	// No @: claude would attach the file itself, and leave out one over
	// 256 KB without a word.
	if strings.Contains(bs[1].Text, "@") {
		t.Fatalf("note %q", bs[1].Text)
	}
	e, ok := userEvent(d.Observe(tp.in(ls[0])))
	if !ok || e.Text != "what is wrong here?" || !reflect.DeepEqual(e.Images, []string{nameA, nameB}) {
		t.Fatalf("shown %+v", e)
	}

	// Images alone: no empty text block.
	d.Send("", imgA)
	ls = claudeUsers(t, d)
	json.Unmarshal([]byte(ls[0]), &m)
	if len(m.Message.Content) != 1 || !strings.HasPrefix(m.Message.Content[0].Text, filesHead) {
		t.Fatalf("content %+v", m.Message.Content)
	}
	if e, _ := userEvent(d.Observe(tp.in(ls[0]))); e.Text != "" || !reflect.DeepEqual(e.Images, []string{nameA}) {
		t.Fatalf("shown %+v", e)
	}

	// Any other file goes the same way, its name kept.
	d.Send("read this", imgA, docC)
	ls = claudeUsers(t, d)
	json.Unmarshal([]byte(ls[0]), &m)
	if bs := m.Message.Content; len(bs) != 2 || !strings.HasSuffix(bs[1].Text, "\n"+imgA+"\n"+docC) {
		t.Fatalf("content %+v", bs)
	}
	if e, _ := userEvent(d.Observe(tp.in(ls[0]))); e.Text != "read this" || !reflect.DeepEqual(e.Images, []string{nameA, nameC}) {
		t.Fatalf("shown %+v", e)
	}

	// A message from before files, with its images' note, is read as it was.
	old := `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"old"},{"type":"text","text":"[psps: images with this message]\nYour operator attached these images to this message. Look at each with your Read tool before you answer:\n` + imgB + `"}]}}`
	if e, _ := userEvent(d.Observe(tp.in(old))); e.Text != "old" || !reflect.DeepEqual(e.Images, []string{nameB}) {
		t.Fatalf("shown %+v", e)
	}

	// Text alone is written as before: a string.
	d.Send("thanks")
	if ls := claudeUsers(t, d); len(ls) != 1 || !strings.Contains(ls[0], `"content":"thanks"`) {
		t.Fatalf("lines %q", ls)
	}
}

// A fork's first message carries the fork's note, the message and its
// images' note; the conversation shows neither note.
func TestClaudeForkSendsImagesWithItsNote(t *testing.T) {
	d := newClaude("a1", "own", Options{})
	d.ForkFrom("theirs")
	tp := &tape{}
	d.Observe(tp.add(shimproto.DirSys, "", &shimproto.Sys{Kind: shimproto.SysStarted, PID: 1, Argv: d.Command()}))
	d.Send("and this?", imgA)
	ls := claudeUsers(t, d)
	var m struct {
		Message struct {
			Content []clBlock `json:"content"`
		} `json:"message"`
	}
	json.Unmarshal([]byte(ls[0]), &m)
	if bs := m.Message.Content; len(bs) != 3 || bs[0].Text != clForkNote || bs[1].Text != "and this?" || !strings.HasPrefix(bs[2].Text, filesHead) {
		t.Fatalf("content %+v", bs)
	}
	if e, _ := userEvent(d.Observe(tp.in(ls[0]))); e.Text != "and this?" || !reflect.DeepEqual(e.Images, []string{nameA}) {
		t.Fatalf("shown %+v", e)
	}
}

// Codex is handed a message's images as localImage inputs, which it reads
// itself.
func TestCodexImagesGoAsLocalImages(t *testing.T) {
	tp := &tape{}
	d := newCodex("a1", "", Options{})
	codexReady(t, d, tp)
	d.Send("what is wrong here?", imgA, imgB)
	turn := func() (string, []map[string]any) {
		t.Helper()
		for _, l := range d.Next() {
			var m struct {
				Method string `json:"method"`
				Params struct {
					Input []map[string]any `json:"input"`
				} `json:"params"`
			}
			json.Unmarshal(l, &m)
			if m.Method == "turn/start" {
				return string(l), m.Params.Input
			}
		}
		t.Fatal("no turn/start")
		return "", nil
	}
	l, in := turn()
	want := []map[string]any{{"type": "text", "text": "what is wrong here?"}, {"type": "localImage", "path": imgA}, {"type": "localImage", "path": imgB}}
	if !reflect.DeepEqual(in, want) {
		t.Fatalf("input %v", in)
	}
	e, ok := userEvent(d.Observe(tp.in(l)))
	if !ok || e.Text != "what is wrong here?" || !reflect.DeepEqual(e.Images, []string{nameA, nameB}) {
		t.Fatalf("shown %+v", e)
	}
	d.Observe(tp.out(`{"method":"turn/started","params":{"turn":{"id":"tu-1"}}}`))
	d.Observe(tp.out(`{"method":"turn/completed","params":{"turn":{"id":"tu-1","status":"completed"}}}`))

	// Images alone; and /compact with an image is a message, not codex's
	// command.
	d.Send("/compact", imgA)
	l, in = turn()
	if len(in) != 2 || in[0]["text"] != "/compact" || in[1]["type"] != "localImage" {
		t.Fatalf("input %v", in)
	}
	d.Observe(tp.in(l))
	d.Observe(tp.out(`{"method":"turn/started","params":{"turn":{"id":"tu-2"}}}`))
	d.Observe(tp.out(`{"method":"turn/completed","params":{"turn":{"id":"tu-2","status":"completed"}}}`))
	d.Send("", imgB)
	l, in = turn()
	if !reflect.DeepEqual(in, []map[string]any{{"type": "localImage", "path": imgB}}) {
		t.Fatalf("input %v", in)
	}
	if e, _ := userEvent(d.Observe(tp.in(l))); e.Text != "" || !reflect.DeepEqual(e.Images, []string{nameB}) {
		t.Fatalf("shown %+v", e)
	}
	d.Observe(tp.out(`{"method":"turn/started","params":{"turn":{"id":"tu-3"}}}`))
	d.Observe(tp.out(`{"method":"turn/completed","params":{"turn":{"id":"tu-3","status":"completed"}}}`))

	// Any other file is named in a note of its own, after the images.
	d.Send("read this", docC, imgA)
	l, in = turn()
	if len(in) != 3 || in[0]["text"] != "read this" || in[1]["path"] != imgA || in[2]["type"] != "text" ||
		!strings.HasPrefix(in[2]["text"].(string), filesHead) || !strings.HasSuffix(in[2]["text"].(string), "\n"+docC) {
		t.Fatalf("input %v", in)
	}
	if e, _ := userEvent(d.Observe(tp.in(l))); e.Text != "read this" || !reflect.DeepEqual(e.Images, []string{nameA, nameC}) {
		t.Fatalf("shown %+v", e)
	}
}

// A prompt with no images is kept in a snapshot as its text, as before
// prompts had images, so either version reads the other's.
func TestPromptKeepsItsOldForm(t *testing.T) {
	b, _ := json.Marshal([]Prompt{{Text: "hi"}, {Text: "look", Images: []string{imgA}}})
	if string(b) != `["hi",{"text":"look","images":["`+imgA+`"]}]` {
		t.Fatalf("%s", b)
	}
	var ps []Prompt
	if err := json.Unmarshal(b, &ps); err != nil || !reflect.DeepEqual(ps, []Prompt{{Text: "hi"}, {Text: "look", Images: []string{imgA}}}) {
		t.Fatalf("%+v %v", ps, err)
	}
	var old []Prompt
	if err := json.Unmarshal([]byte(`["a","b"]`), &old); err != nil || !reflect.DeepEqual(old, []Prompt{{Text: "a"}, {Text: "b"}}) {
		t.Fatalf("%+v %v", old, err)
	}
}
