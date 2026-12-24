package daemon

import (
	"io"
	"net/http"
	"time"
)

// upload is how much of a message's body has come, by the key it is sent
// with. The page sending it cannot tell: through a forward on its own
// device, all of it seems gone at once.
type upload struct {
	Key     string `json:"key"`
	Percent int    `json:"percent"`
}

// uploadEvery is how often an upload is told of though its percent stays,
// so a slow one is not taken for one that has stopped.
const uploadEvery = 5 * time.Second

// uploadBody is a request's body, telling whoever listens for changes how
// much of it has come as it is read.
type uploadBody struct {
	io.ReadCloser
	m         *Manager
	key       string
	got, size int64
	said      int
	at        time.Time
}

// countUpload has r's body, if its sender gave a key (?key=) to know it by,
// told of as it comes.
func (m *Manager) countUpload(r *http.Request) {
	key := r.URL.Query().Get("key")
	if key == "" || len(key) > 64 || r.ContentLength <= 0 {
		return
	}
	b := &uploadBody{ReadCloser: r.Body, m: m, key: key, size: r.ContentLength}
	b.say(0)
	r.Body = b
}

func (b *uploadBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.got += int64(n)
		if pc := int(b.got * 100 / b.size); pc != b.said || time.Since(b.at) >= uploadEvery {
			b.say(pc)
		}
	}
	return n, err
}

func (b *uploadBody) say(percent int) {
	b.said, b.at = percent, time.Now()
	c := b.m.changes
	c.mu.Lock()
	defer c.mu.Unlock()
	for s := range c.subs {
		s.mu.Lock()
		s.uploads[b.key] = percent
		s.mu.Unlock()
		s.nudge()
	}
}
