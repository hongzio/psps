package web

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

func gunzip(t *testing.T, r io.Reader) string {
	t.Helper()
	zr, err := gzip.NewReader(r)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Text goes gzipped to who takes it; what is compressed already, a part of
// a file, or nothing at all goes as it is.
func TestTextIsCompressed(t *testing.T) {
	long := strings.Repeat("the same words again ", 200)
	serve := func(ctype string, code int, mod func(http.Header)) http.Handler {
		return compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ctype != "" {
				w.Header().Set("Content-Type", ctype)
			}
			if mod != nil {
				mod(w.Header())
			}
			w.WriteHeader(code)
			if code != http.StatusNoContent && code != http.StatusNotModified {
				io.WriteString(w, long)
			}
		}))
	}
	gz := func(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip, deflate, br") }
	w := do(serve("application/json", 200, func(h http.Header) { h.Set("Content-Length", fmt.Sprint(len(long))) }), "GET", "/", gz)
	if w.Header().Get("Content-Encoding") != "gzip" || w.Header().Get("Content-Length") != "" || w.Body.Len() > len(long)/10 || gunzip(t, w.Body) != long {
		t.Fatalf("JSON: %v, %d bytes", w.Header(), w.Body.Len())
	}
	for name, c := range map[string]struct {
		h   http.Handler
		mod func(*http.Request)
	}{
		"not taken": {serve("application/json", 200, nil), nil},
		"refused":   {serve("application/json", 200, nil), func(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip;q=0") }},
		"image":     {serve("image/png", 200, nil), gz},
		"part":      {serve("text/plain", 206, nil), gz},
		"unchanged": {serve("text/plain", 304, nil), gz},
	} {
		if w := do(c.h, "GET", "/", c.mod); w.Header().Get("Content-Encoding") != "" {
			t.Errorf("%s: compressed", name)
		}
	}
}

// Each event of a stream reaches the browser as it is sent, not when the
// compressor has enough to go on.
func TestACompressedStreamIsLive(t *testing.T) {
	next := make(chan struct{})
	srv := httptest.NewServer(compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := range 3 {
			fmt.Fprintf(w, "data: %d\n\n", i)
			w.(http.Flusher).Flush()
			select {
			case <-next:
			case <-r.Context().Done():
				return
			}
		}
	})))
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	c := &http.Client{Timeout: 5 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	zr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(zr)
	for i := range 3 {
		line, err := br.ReadString('\n')
		if err != nil || line != fmt.Sprintf("data: %d\n", i) {
			t.Fatalf("event %d: %q, %v", i, line, err)
		}
		br.ReadString('\n')
		next <- struct{}{}
	}
}

// The page names its scripts by their contents, so a browser keeps them
// until a build changes them, and asks only whether the page is the same.
func TestThePagesAssetsAreKeptByVersion(t *testing.T) {
	s, _ := newServer(t)
	h := s.Handler()
	w := do(h, "GET", "/", nil)
	tag := w.Header().Get("ETag")
	m := regexp.MustCompile(`src="(/assets/v-[0-9a-f]+/)app\.js"`).FindStringSubmatch(w.Body.String())
	if m == nil || tag == "" {
		t.Fatalf("page: ETag %q\n%s", tag, w.Body)
	}
	if w := do(h, "GET", "/", func(r *http.Request) { r.Header.Set("If-None-Match", tag) }); w.Code != http.StatusNotModified || w.Body.Len() != 0 {
		t.Fatalf("the same page again: %d, %d bytes", w.Code, w.Body.Len())
	}
	for _, name := range []string{"app.js", "app.css", "icons.js", "marked.esm.js"} {
		want, _ := static.ReadFile("static/assets/" + name)
		w := do(h, "GET", m[1]+name, func(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip") })
		if w.Code != 200 || !strings.Contains(w.Header().Get("Cache-Control"), "immutable") || gunzip(t, w.Body) != string(want) {
			t.Errorf("%s: %d, %v", name, w.Code, w.Header())
		}
		// A page from before the last build.
		w = do(h, "GET", "/assets/v-0123/"+name, nil)
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-cache" || w.Body.String() != string(want) {
			t.Errorf("another version's %s: %d, %v", name, w.Code, w.Header())
		}
	}
}
