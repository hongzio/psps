package web

import (
	"compress/gzip"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// smallBody is the size under which a body whose length is known goes as it
// is: it fits in one packet either way.
const smallBody = 512

var gzips = sync.Pool{New: func() any {
	zw, _ := gzip.NewWriterLevel(nil, 5)
	return zw
}}

// compress gzips the answers that are text, for a browser that takes it:
// JSON, the page, and the event streams, where one window over the whole
// stream makes the fields each event repeats cost almost nothing. A
// stream's Flush ends a gzip block, so an event leaves when it is sent.
func compress(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Accept-Encoding")
		if r.Method == http.MethodHead || !takesGzip(r) {
			next.ServeHTTP(w, r)
			return
		}
		g := &gzipResponse{ResponseWriter: w}
		// Not deferred: a handler that panics has its answer cut off, which
		// an ending written here would make look whole.
		next.ServeHTTP(g, r)
		g.close()
	})
}

// takesGzip says whether r's client accepts gzip.
func takesGzip(r *http.Request) bool {
	for _, part := range strings.Split(strings.Join(r.Header.Values("Accept-Encoding"), ","), ",") {
		name, params, _ := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		q, ok := strings.CutPrefix(strings.ReplaceAll(params, " ", ""), "q=")
		if !ok {
			return true
		}
		v, err := strconv.ParseFloat(q, 64)
		return err == nil && v > 0
	}
	return false
}

type gzipResponse struct {
	http.ResponseWriter
	zw      *gzip.Writer // nil: the body goes as it is
	decided bool
}

func (g *gzipResponse) WriteHeader(code int) {
	if !g.decided && code >= 200 {
		g.decided = true
		if g.compresses(code) {
			h := g.Header()
			h.Del("Content-Length")
			h.Del("Accept-Ranges")
			h.Set("Content-Encoding", "gzip")
			g.zw = gzips.Get().(*gzip.Writer)
			g.zw.Reset(g.ResponseWriter)
		}
	}
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipResponse) compresses(code int) bool {
	h := g.Header()
	if code == http.StatusNoContent || code == http.StatusNotModified || code == http.StatusPartialContent || h.Get("Content-Encoding") != "" {
		return false
	}
	if n, err := strconv.Atoi(h.Get("Content-Length")); err == nil && n < smallBody {
		return false
	}
	t, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
	return strings.HasPrefix(t, "text/") || t == "application/json" || t == "application/javascript" || t == "image/svg+xml"
}

func (g *gzipResponse) Write(p []byte) (int, error) {
	if !g.decided {
		// net/http would go by the compressed bytes.
		if g.Header().Get("Content-Type") == "" {
			g.Header().Set("Content-Type", http.DetectContentType(p))
		}
		g.WriteHeader(http.StatusOK)
	}
	if g.zw != nil {
		return g.zw.Write(p)
	}
	return g.ResponseWriter.Write(p)
}

func (g *gzipResponse) Flush() {
	if !g.decided {
		g.WriteHeader(http.StatusOK)
	}
	if g.zw != nil {
		g.zw.Flush()
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (g *gzipResponse) close() {
	if g.zw == nil {
		return
	}
	g.zw.Close()
	g.zw.Reset(nil)
	gzips.Put(g.zw)
	g.zw = nil
}
