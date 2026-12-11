package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/event"
	"github.com/hongzio/psps/internal/shimproto"
	"github.com/hongzio/psps/internal/store"
)

// Files sent with a message (pasted, dropped or picked in the web), images
// or not: psps keeps each on the Mac (attachDir), for the web to show in
// the conversation, and copies it into the home of the agent's isolation,
// where the agent's CLI reads it: Claude with its Read tool, Codex an image
// as a local image and any other file as it does any. Both make a big
// image small enough to send. They go there before the message is
// recorded, so a message a daemon delivers after it restarts finds its
// files in place. An image (PNG, JPEG, GIF or WebP, by its bytes) is kept
// under its sha256 and extension, any other file under its sha256, a dash
// and the name it was sent with (event.IsImage).
//
// An agent holds the files its conversation shows (store attachments),
// and a fork what its original held. The Mac's copy goes when no agent
// holds it; an isolation's goes with `agent rm --purge`, when no agent
// there holds it any more.

const (
	maxFiles     = 10
	maxFileBytes = 20 << 20
	// maxFileName is the most of a file's name, in bytes, it is kept
	// under.
	maxFileName = 120
	// maxMessageBytes is the most a message's request may be: its files
	// as base64, and room for its text.
	maxMessageBytes = maxFiles*maxFileBytes*4/3 + 1<<20
	// attachSub is where, in the agent's home, an isolation keeps its
	// files: under a path element starting with psps, as everything psps
	// writes there is (shim.Managed).
	attachSub = "/.local/share/psps/attachments"
)

var imageExts = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp"}

// keptName says whether name is one a file is kept under.
func keptName(name string) bool {
	if event.IsImage(name) {
		return true
	}
	if len(name) < 66 || name[64] != '-' || strings.Trim(name[:64], "0123456789abcdef") != "" {
		return false
	}
	return name[65:] == fileName(name[65:])
}

// fileName is name, as sent with a file, made one to keep it under: its
// last path element, without control characters, invalid UTF-8 or
// slashes, cut short (its extension kept) if it is long.
func fileName(name string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == utf8.RuneError {
			return '_'
		}
		return r
	}, strings.ToValidUTF8(name, "_"))
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return "file"
	}
	if len(name) <= maxFileName {
		return name
	}
	ext := filepath.Ext(name)
	if len(ext) > 16 {
		ext = ""
	}
	cut := maxFileName - len(ext)
	for cut > 0 && !utf8.RuneStart(name[cut]) {
		cut--
	}
	return name[:cut] + ext
}

// attachDirIn is where agents in isolation id read their files. On the
// Mac it is the Mac's own copy.
func (m *Manager) attachDirIn(id string) string {
	if id == store.HostIsolation {
		return m.attachDir
	}
	return m.home + attachSub
}

// attached is files put where an agent's CLI reads them: each one's path
// there, and the name it is kept under.
type attached struct {
	paths, names []string
}

// attach keeps files and puts them where agent a's CLI reads them.
func (m *Manager) attach(ctx context.Context, a store.Agent, files []api.Attachment) (attached, error) {
	var out attached
	if len(files) == 0 {
		return out, nil
	}
	if m.attachDir == "" {
		return out, errors.New("this daemon keeps no files")
	}
	if len(files) > maxFiles {
		return out, badRequest(fmt.Errorf("%d files; a message takes up to %d", len(files), maxFiles))
	}
	data := map[string][]byte{}
	for i, f := range files {
		b := f.Data
		what := fmt.Sprintf("file %d", i+1)
		if f.Name != "" {
			what = fmt.Sprintf("%s %q", what, f.Name)
		}
		switch {
		case len(b) == 0:
			return out, badRequest(fmt.Errorf("%s is empty", what))
		case len(b) > maxFileBytes:
			return out, badRequest(fmt.Errorf("%s is %.1f MiB; one may be up to %d MiB", what, float64(len(b))/(1<<20), maxFileBytes>>20))
		}
		sum := sha256.Sum256(b)
		name := hex.EncodeToString(sum[:])
		if ext, ok := imageExts[http.DetectContentType(b)]; ok {
			name += ext
		} else {
			name += "-" + fileName(f.Name)
		}
		data[name] = b
		out.names = append(out.names, name)
		out.paths = append(out.paths, m.attachDirIn(a.IsolationID)+"/"+name)
	}
	for name, b := range data {
		if err := m.keepFile(name, b); err != nil {
			return attached{}, err
		}
	}
	if a.IsolationID == store.HostIsolation {
		return out, nil
	}
	iso, err := m.store.Isolation(a.IsolationID)
	if err != nil {
		return attached{}, err
	}
	if _, err := m.ensureIsolation(ctx, iso.ID); err != nil {
		return attached{}, fmt.Errorf("isolation %s: %w", iso.Name, err)
	}
	// One from before the rename writes only under gero, and one older
	// still a binary file as its base64.
	if v := m.shimVersion(iso.ID); v != "" && !shimproto.AtLeast(v, shimproto.RenameVersion) {
		return attached{}, httpError{http.StatusConflict, fmt.Errorf("isolation %s runs an image too old to take files; `psps iso upgrade %s` moves it onto the current one", iso.Name, iso.Name)}
	}
	var req shimproto.SyncRequest
	for name, b := range data {
		req.Files = append(req.Files, shimproto.SyncFile{Path: m.attachDirIn(iso.ID) + "/" + name, Mode: 0o644, Agent: true,
			Content: base64.StdEncoding.EncodeToString(b), Base64: true})
	}
	if _, err := m.cli.Sync(ctx, iso.Container, req); err != nil {
		return attached{}, fmt.Errorf("putting the files in %s: %w", iso.Name, err)
	}
	return out, nil
}

// keepFile keeps b on the Mac as name, unless it is there already.
func (m *Manager) keepFile(name string, b []byte) error {
	path := filepath.Join(m.attachDir, name)
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if err := os.MkdirAll(m.attachDir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(m.attachDir, ".part-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// keptFiles are the files names as kept on the Mac, read again with the
// names they were sent with: what rewinding to a message sends with its
// new text.
func (m *Manager) keptFiles(names []string) ([]api.Attachment, error) {
	var out []api.Attachment
	for _, n := range names {
		if !keptName(n) {
			return nil, fmt.Errorf("%q is no file psps keeps", n)
		}
		b, err := os.ReadFile(filepath.Join(m.attachDir, n))
		if errors.Is(err, os.ErrNotExist) {
			return nil, httpError{http.StatusConflict, fmt.Errorf("file %s is no longer kept, so the message cannot be sent again with it", event.AttachmentName(n))}
		}
		if err != nil {
			return nil, err
		}
		out = append(out, api.Attachment{Name: event.AttachmentName(n), Data: b})
	}
	return out, nil
}

// AttachmentPath is where the file name is kept on the Mac, for the web to
// show.
func (m *Manager) AttachmentPath(name string) (string, error) {
	if m.attachDir == "" || !keptName(name) {
		return "", fmt.Errorf("file %s: %w", name, store.ErrNotFound)
	}
	return filepath.Join(m.attachDir, name), nil
}

// MessageWith is Message with files to go with text: kept, put where the
// agent's CLI reads them, then sent with it, text being optional. A message
// with files is never one of psps's commands.
func (m *Manager) MessageWith(ctx context.Context, id string, msg api.Message) (api.Sent, error) {
	if len(msg.Files) == 0 {
		return m.Message(id, msg.Text)
	}
	if _, ok := btwQuestion(msg.Text); ok {
		return api.Sent{}, badRequest(errors.New("/btw takes no files"))
	}
	if name, _, ok := pspsCommand(msg.Text); ok {
		return api.Sent{}, badRequest(fmt.Errorf("/%s takes no files", name))
	}
	r, err := m.runtime(id)
	if err != nil {
		return api.Sent{}, err
	}
	a, _, _ := r.view()
	at, err := m.attach(ctx, a, msg.Files)
	if err != nil {
		return api.Sent{}, err
	}
	return api.Sent{}, r.sendImages(msg.Text, at)
}

// sendImages is send, with files to go with text.
func (r *runtime) sendImages(text string, at attached) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	after := max(r.lastSeen, r.agent.LastSrc)
	p := store.Pending{Text: text, After: after, Images: at.paths}
	id, err := r.m.store.AddMessage(r.agent.ID, p, at.names)
	if err != nil {
		return err
	}
	p.ID = id
	r.outbox = append(r.outbox, p)
	r.noteBusyLocked()
	r.nameLocked(text)
	if r.caughtUp {
		r.drv.Send(text, at.paths...)
		r.kickLocked()
	}
	return nil
}

// dropImages lets go of the files agent a held, which is deleted: the
// Mac's copy of each that no agent holds now, and with purge the
// isolation's of each that no agent there does.
func (m *Manager) dropImages(ctx context.Context, iso store.Isolation, names []string, purge bool) {
	var remove []string
	for _, n := range names {
		inIso, anywhere, err := m.store.AttachmentHeld(n, iso.ID)
		if err != nil {
			m.log.Printf("attachment %s: %v", n, err)
			continue
		}
		if !anywhere && m.attachDir != "" {
			if err := os.Remove(filepath.Join(m.attachDir, n)); err != nil && !errors.Is(err, os.ErrNotExist) {
				m.log.Printf("attachment %s: %v", n, err)
			}
		}
		if purge && !inIso && iso.ID != store.HostIsolation {
			remove = append(remove, m.attachDirIn(iso.ID)+"/"+n)
		}
	}
	if len(remove) == 0 {
		return
	}
	if _, err := m.cli.Sync(ctx, iso.Container, shimproto.SyncRequest{Remove: remove}); err != nil {
		m.log.Printf("isolation %s: removing %d attachment(s): %v", iso.Name, len(remove), err)
	}
}
