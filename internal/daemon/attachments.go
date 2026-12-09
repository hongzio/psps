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
	"regexp"
	"strings"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/shimproto"
	"github.com/hongzio/psps/internal/store"
)

// Images sent with a message (pasted, dropped or picked in the web): psps
// keeps each on the Mac under its sha256 (attachDir), for the web to show
// in the conversation, and copies it into the home of the agent's
// isolation, where the agent's CLI reads it: Claude with its Read tool,
// Codex as a local image. Both make a big one small enough to send. They go
// there before the message is recorded, so a message a daemon delivers
// after it restarts finds its images in place.
//
// An agent holds the images its conversation shows (store attachments),
// and a fork what its original held. The Mac's copy goes when no agent
// holds it; an isolation's goes with `agent rm --purge`, when no agent
// there holds it any more.

const (
	maxImages     = 10
	maxImageBytes = 20 << 20
	// maxMessageBytes is the most a message's request may be: its images
	// as base64, and room for its text.
	maxMessageBytes = maxImages*maxImageBytes*4/3 + 1<<20
	// attachSub is where, in the agent's home, an isolation keeps its
	// images: under a path element starting with psps, as everything psps
	// writes there is (shim.Managed).
	attachSub = "/.local/share/psps/attachments"
)

var imageExts = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp"}

// attachmentName is a name an image is kept under.
var attachmentName = regexp.MustCompile(`^[0-9a-f]{64}\.(png|jpg|gif|webp)$`)

// attachDirIn is where agents in isolation id read their images. On the
// Mac it is the Mac's own copy.
func (m *Manager) attachDirIn(id string) string {
	if id == store.HostIsolation {
		return m.attachDir
	}
	return m.home + attachSub
}

// attached is images put where an agent's CLI reads them: each one's path
// there, and the name it is kept under.
type attached struct {
	paths, names []string
}

// attach keeps images and puts them where agent a's CLI reads them.
func (m *Manager) attach(ctx context.Context, a store.Agent, images [][]byte) (attached, error) {
	var out attached
	if len(images) == 0 {
		return out, nil
	}
	if m.attachDir == "" {
		return out, errors.New("this daemon keeps no images")
	}
	if len(images) > maxImages {
		return out, badRequest(fmt.Errorf("%d images; a message takes up to %d", len(images), maxImages))
	}
	data := map[string][]byte{}
	for i, b := range images {
		switch {
		case len(b) == 0:
			return out, badRequest(fmt.Errorf("image %d is empty", i+1))
		case len(b) > maxImageBytes:
			return out, badRequest(fmt.Errorf("image %d is %.1f MiB; one may be up to %d MiB", i+1, float64(len(b))/(1<<20), maxImageBytes>>20))
		}
		typ := http.DetectContentType(b)
		ext, ok := imageExts[typ]
		if !ok {
			return out, badRequest(fmt.Errorf("image %d is %s, not a PNG, JPEG, GIF or WebP image", i+1, strings.TrimSuffix(typ, "; charset=utf-8")))
		}
		sum := sha256.Sum256(b)
		name := hex.EncodeToString(sum[:]) + ext
		data[name] = b
		out.names = append(out.names, name)
		out.paths = append(out.paths, m.attachDirIn(a.IsolationID)+"/"+name)
	}
	for name, b := range data {
		if err := m.keepImage(name, b); err != nil {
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
		return attached{}, httpError{http.StatusConflict, fmt.Errorf("isolation %s runs an image too old to take images; `psps iso upgrade %s` moves it onto the current one", iso.Name, iso.Name)}
	}
	var req shimproto.SyncRequest
	for name, b := range data {
		req.Files = append(req.Files, shimproto.SyncFile{Path: m.attachDirIn(iso.ID) + "/" + name, Mode: 0o644, Agent: true,
			Content: base64.StdEncoding.EncodeToString(b), Base64: true})
	}
	if _, err := m.cli.Sync(ctx, iso.Container, req); err != nil {
		return attached{}, fmt.Errorf("putting the images in %s: %w", iso.Name, err)
	}
	return out, nil
}

// keepImage keeps b on the Mac as name, unless it is there already.
func (m *Manager) keepImage(name string, b []byte) error {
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

// keptImages are the images name as kept on the Mac, read again: what
// rewinding to a message sends with its new text.
func (m *Manager) keptImages(names []string) ([][]byte, error) {
	var out [][]byte
	for _, n := range names {
		if !attachmentName.MatchString(n) {
			return nil, fmt.Errorf("%q is no image psps keeps", n)
		}
		b, err := os.ReadFile(filepath.Join(m.attachDir, n))
		if errors.Is(err, os.ErrNotExist) {
			return nil, httpError{http.StatusConflict, fmt.Errorf("image %s is no longer kept, so the message cannot be sent again with it", n)}
		}
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

// ImagePath is where the image name is kept on the Mac, for the web to
// show.
func (m *Manager) ImagePath(name string) (string, error) {
	if m.attachDir == "" || !attachmentName.MatchString(name) {
		return "", fmt.Errorf("image %s: %w", name, store.ErrNotFound)
	}
	return filepath.Join(m.attachDir, name), nil
}

// MessageWith is Message with images to go with text: kept, put where the
// agent's CLI reads them, then sent with it, text being optional. A message
// with images is never one of psps's commands.
func (m *Manager) MessageWith(ctx context.Context, id string, msg api.Message) (api.Sent, error) {
	if len(msg.Images) == 0 {
		return m.Message(id, msg.Text)
	}
	if _, ok := btwQuestion(msg.Text); ok {
		return api.Sent{}, badRequest(errors.New("/btw takes no images"))
	}
	if name, _, ok := pspsCommand(msg.Text); ok {
		return api.Sent{}, badRequest(fmt.Errorf("/%s takes no images", name))
	}
	r, err := m.runtime(id)
	if err != nil {
		return api.Sent{}, err
	}
	a, _, _ := r.view()
	imgs := make([][]byte, len(msg.Images))
	for i, im := range msg.Images {
		imgs[i] = im.Data
	}
	at, err := m.attach(ctx, a, imgs)
	if err != nil {
		return api.Sent{}, err
	}
	return api.Sent{}, r.sendImages(msg.Text, at)
}

// sendImages is send, with images to go with text.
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

// dropImages lets go of the images agent a held, which is deleted: the
// Mac's copy of each that no agent holds now, and with purge the
// isolation's of each that no agent there does.
func (m *Manager) dropImages(ctx context.Context, iso store.Isolation, names []string, purge bool) {
	var remove []string
	for _, n := range names {
		inIso, anywhere, err := m.store.AttachmentHeld(n, iso.ID)
		if err != nil {
			m.log.Printf("image %s: %v", n, err)
			continue
		}
		if !anywhere && m.attachDir != "" {
			if err := os.Remove(filepath.Join(m.attachDir, n)); err != nil && !errors.Is(err, os.ErrNotExist) {
				m.log.Printf("image %s: %v", n, err)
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
		m.log.Printf("isolation %s: removing %d image(s): %v", iso.Name, len(remove), err)
	}
}
