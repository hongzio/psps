package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/driver"
	"github.com/hongzio/psps/internal/event"
)

// Enough of a PNG and a JPEG for their types to be told.
var (
	testPNG = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{1}, 64)...)
	testJPG = append([]byte("\xff\xd8\xff\xe0"), bytes.Repeat([]byte{2}, 64)...)
)

func imageName(b []byte, ext string) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]) + ext
}

// imageSyncs are the images the isolation was given, by path.
func (e *testEnv) imageSyncs() map[string][]byte {
	e.fc.mu.Lock()
	defer e.fc.mu.Unlock()
	out := map[string][]byte{}
	for _, req := range e.fc.syncs {
		for _, f := range req.Files {
			if strings.Contains(f.Path, attachSub+"/") && !strings.HasSuffix(f.Path, "/.keep") {
				if !f.Agent || !f.Base64 {
					e.t.Fatalf("image synced as %+v", f)
				}
				b, _ := base64.StdEncoding.DecodeString(f.Content)
				out[f.Path] = b
			}
		}
	}
	return out
}

// imageRemovals are the images taken out of the isolation.
func (e *testEnv) imageRemovals() []string {
	e.fc.mu.Lock()
	defer e.fc.mu.Unlock()
	var out []string
	for _, req := range e.fc.syncs {
		for _, p := range req.Remove {
			if strings.Contains(p, attachSub+"/") {
				out = append(out, p)
			}
		}
	}
	return out
}

func badRequestErr(err error) bool {
	var he httpError
	return errors.As(err, &he) && he.code == http.StatusBadRequest
}

// Images sent with a message are kept on the Mac, put in the isolation's
// home before the message is recorded, and handed to the agent's CLI with
// it; the conversation shows them by name, and the web gets them back.
func TestImagesGoWithAMessage(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	m, stop := e.daemon()
	defer stop()
	m.attachDir = t.TempDir()
	a, err := m.CreateAgent(ctx, api.CreateAgent{Isolation: "dev", Kind: driver.Codex, Prompt: "one"})
	if err != nil {
		t.Fatal(err)
	}
	e.waitFor("first answer", func() bool { return e.hasAssistant(a.ID, "echo: one") })

	png, jpg := imageName(testPNG, ".png"), imageName(testJPG, ".jpg")
	if _, err := m.MessageWith(ctx, a.ID, api.Message{Text: "look", Files: []api.Attachment{{Data: testPNG}, {Data: testJPG}}}); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the images seen", func() bool { return e.hasAssistant(a.ID, "echo: look +"+png+","+jpg) })
	if ev := e.userEvent(a.ID, "look"); !reflect.DeepEqual(ev.Images, []string{png, jpg}) {
		t.Fatalf("shown %+v", ev)
	}
	dir := e.home + attachSub
	if got := e.imageSyncs(); len(got) != 2 || !bytes.Equal(got[dir+"/"+png], testPNG) || !bytes.Equal(got[dir+"/"+jpg], testJPG) {
		t.Fatalf("synced %d image(s), want %s and %s in %s", len(got), png, jpg, dir)
	}
	for name, want := range map[string][]byte{png: testPNG, jpg: testJPG} {
		if b, err := os.ReadFile(filepath.Join(m.attachDir, name)); err != nil || !bytes.Equal(b, want) {
			t.Fatalf("kept %s: %v", name, err)
		}
	}
	if ns, _ := e.st.Attachments(a.ID); !reflect.DeepEqual(ns, []string{png, jpg}) && !reflect.DeepEqual(ns, []string{jpg, png}) {
		t.Fatalf("held %v", ns)
	}

	// Images alone.
	if _, err := m.MessageWith(ctx, a.ID, api.Message{Files: []api.Attachment{{Data: testPNG}}}); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the image alone seen", func() bool { return e.hasAssistant(a.ID, "echo:  +"+png) })

	// The web gets one back by its name, and nothing else.
	h := m.Handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/v1/attachments/"+png, nil))
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || !bytes.Equal(w.Body.Bytes(), testPNG) {
		t.Fatalf("GET %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	for _, name := range []string{"..%2Fpsps.db", strings.Repeat("0", 64) + ".png", png + ".svg", strings.Repeat("0", 64) + "-a%0Ab", strings.Repeat("0", 64) + "-"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/v1/attachments/"+name, nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("GET %s: %d", name, w.Code)
		}
	}

	// Any other file is kept under the name it was sent with, and the web
	// only downloads it.
	doc := []byte("%PDF-1.7 a report")
	docName := imageName(doc, "-보고서 v2.pdf")
	if _, err := m.MessageWith(ctx, a.ID, api.Message{Text: "read", Files: []api.Attachment{{Name: "C:\\tmp\\보고서 v2.pdf", Data: doc}}}); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the file seen", func() bool {
		return slices.ContainsFunc(e.events(a.ID), func(ev event.Event) bool {
			return ev.Kind == event.KindAssistant && strings.HasPrefix(ev.Text, "echo: [psps: files with this message]") && strings.HasSuffix(ev.Text, "/"+docName)
		})
	})
	if got := e.imageSyncs()[dir+"/"+docName]; !bytes.Equal(got, doc) {
		t.Fatalf("synced %q", got)
	}
	if ev := e.userEvent(a.ID, "read"); !reflect.DeepEqual(ev.Images, []string{docName}) {
		t.Fatalf("shown %+v", ev)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/v1/attachments/"+url.PathEscape(docName), nil))
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/octet-stream" ||
		w.Header().Get("Content-Disposition") != "attachment; filename*=utf-8''%EB%B3%B4%EA%B3%A0%EC%84%9C%20v2.pdf" || !bytes.Equal(w.Body.Bytes(), doc) {
		t.Fatalf("GET %d %v", w.Code, w.Header())
	}
	// Sent again by a rewind, it keeps its name.
	if err := m.Rewind(a.ID, e.userEvent(a.ID, "read").ID, "read again"); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the file sent again", func() bool {
		return slices.ContainsFunc(e.events(a.ID), func(ev event.Event) bool {
			return ev.Kind == event.KindUser && ev.Text == "read again" && reflect.DeepEqual(ev.Images, []string{docName})
		})
	})

	// Refused: an empty file, too many, and a command of psps's.
	for _, msg := range []api.Message{
		{Text: "x", Files: []api.Attachment{{}}},
		{Text: "x", Files: slices.Repeat([]api.Attachment{{Data: testPNG}}, maxFiles+1)},
		{Text: "/model gpt-5", Files: []api.Attachment{{Data: testPNG}}},
		{Text: "/btw what is this?", Files: []api.Attachment{{Data: testPNG}}},
	} {
		if _, err := m.MessageWith(ctx, a.ID, msg); !badRequestErr(err) {
			t.Fatalf("%q with %d image(s): %v", msg.Text, len(msg.Files), err)
		}
	}
}

// A file's name is kept as it came, but for what would break a path or a
// line, and cut short if long.
func TestFileNames(t *testing.T) {
	long := strings.Repeat("가", 60) + ".csv"
	for in, want := range map[string]string{
		"report.pdf": "report.pdf", "dir/sub/a b.txt": "a b.txt", `C:\x\y.log`: "y.log",
		"a\nb\x00c": "a_b_c", "  ": "file", "..": "file", "bad\xffutf8": "bad_utf8",
		long: strings.Repeat("가", 38) + ".csv",
	} {
		if got := fileName(in); got != want {
			t.Errorf("fileName(%q) = %q, want %q", in, got, want)
		}
		if got := fileName(in); !keptName(strings.Repeat("a", 64) + "-" + got) {
			t.Errorf("%q is not a kept name", got)
		}
	}
}

// Editing a message that had images sends them again with its new text.
func TestARewindKeepsTheImages(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	m, stop := e.daemon()
	defer stop()
	m.attachDir = t.TempDir()
	a, err := m.CreateAgent(ctx, api.CreateAgent{Isolation: "dev", Kind: driver.Codex, Prompt: "one"})
	if err != nil {
		t.Fatal(err)
	}
	e.waitFor("first answer", func() bool { return e.hasAssistant(a.ID, "echo: one") })
	png := imageName(testPNG, ".png")
	if _, err := m.MessageWith(ctx, a.ID, api.Message{Text: "look", Files: []api.Attachment{{Data: testPNG}}}); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the image seen", func() bool { return e.hasAssistant(a.ID, "echo: look +"+png) })
	if err := m.Rewind(a.ID, e.userEvent(a.ID, "look").ID, "look again"); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the image seen again", func() bool { return e.hasAssistant(a.ID, "echo: look again +"+png) })
	if ev := e.userEvent(a.ID, "look again"); !reflect.DeepEqual(ev.Images, []string{png}) {
		t.Fatalf("shown %+v", ev)
	}
	// With its images, its text may go.
	if err := m.Rewind(a.ID, e.userEvent(a.ID, "look again").ID, " "); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the image alone", func() bool { return e.hasAssistant(a.ID, "echo:   +"+png) })
}

// Deleting an agent lets go of its images: the Mac's copy of one no agent
// holds goes, and with --purge the isolation's of one no agent there holds.
func TestDeletingAnAgentLetsGoOfItsImages(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	m, stop := e.daemon()
	defer stop()
	m.attachDir = t.TempDir()
	png, jpg := imageName(testPNG, ".png"), imageName(testJPG, ".jpg")
	var ids []string
	for i, imgs := range [][]api.Attachment{{{Data: testPNG}, {Data: testJPG}}, {{Data: testPNG}}} {
		a, err := m.CreateAgent(ctx, api.CreateAgent{Isolation: "dev", Kind: driver.Codex, Prompt: "one"})
		if err != nil {
			t.Fatal(err)
		}
		e.waitFor("first answer", func() bool { return e.hasAssistant(a.ID, "echo: one") })
		if _, err := m.MessageWith(ctx, a.ID, api.Message{Text: "look", Files: imgs}); err != nil {
			t.Fatal(err)
		}
		e.waitFor("the images seen", func() bool {
			return slices.ContainsFunc(e.events(a.ID), func(ev event.Event) bool {
				return ev.Kind == event.KindAssistant && strings.HasPrefix(ev.Text, "echo: look +")
			})
		})
		if err := m.Archive(ctx, a.ID); err != nil {
			t.Fatal(i, err)
		}
		ids = append(ids, a.ID)
	}
	kept := func(name string) bool {
		_, err := os.Stat(filepath.Join(m.attachDir, name))
		return err == nil
	}
	dir := e.home + attachSub

	// The first, purged: its JPEG is no one's now; its PNG the second's.
	e.waitFor("the first deleted", func() bool { return errOf(m.DeleteAgent(ctx, ids[0], true)) == nil })
	if !kept(png) || kept(jpg) {
		t.Fatalf("kept png %v, jpg %v", kept(png), kept(jpg))
	}
	if got := e.imageRemovals(); !reflect.DeepEqual(got, []string{dir + "/" + jpg}) {
		t.Fatalf("removed %v", got)
	}
	// The second, not purged: the Mac lets go of the PNG; the isolation
	// keeps it.
	e.waitFor("the second deleted", func() bool { return errOf(m.DeleteAgent(ctx, ids[1], false)) == nil })
	if kept(png) {
		t.Fatal("the PNG is still kept")
	}
	if got := e.imageRemovals(); len(got) != 1 {
		t.Fatalf("removed %v", got)
	}
}

// Claude is given the images' directory as one of its own, so its Read
// tool opens an image without asking; Codex reads them itself.
func TestClaudeIsGivenTheImagesDirectory(t *testing.T) {
	got := launchArgv(driver.Claude, []string{"claude", "-p"}, nil, nil, "/home/agent"+attachSub)
	if strings.Join(got, " ") != "claude -p --add-dir /home/agent"+attachSub {
		t.Fatalf("argv %q", got)
	}
	if got := launchArgv(driver.Codex, []string{"codex", "app-server"}, nil, nil, "/img"); strings.Join(got, " ") != "codex app-server" {
		t.Fatalf("argv %q", got)
	}
}
