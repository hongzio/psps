package web

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"sync"
)

// The page's scripts and styles are served under a name of their contents,
// /assets/v-HASH/app.js, which a browser keeps for good: a visit costs one
// question about the page itself, answered 304, until a new build names new
// ones. The scripts import each other relative to themselves, so they stay
// in one version. Fonts keep their own names, and outlast a version.

type asset struct {
	ctype, etag string
	body, gz    []byte
}

type pageAssets struct {
	version string // the path element, v-HASH
	index   asset
	files   map[string]asset // the scripts and styles, by name
}

var assetTypes = map[string]string{".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8"}

var loadAssets = sync.OnceValue(func() *pageAssets {
	p := &pageAssets{files: map[string]asset{}}
	all := sha256.New()
	names, _ := fs.Glob(static, "static/assets/*") // sorted
	for _, name := range names {
		t := assetTypes[path.Ext(name)]
		if t == "" {
			continue
		}
		b, _ := static.ReadFile(name)
		all.Write([]byte(name))
		all.Write(b)
		p.files[path.Base(name)] = newAsset(t, b)
	}
	p.version = "v-" + hex.EncodeToString(all.Sum(nil)[:8])
	index, _ := static.ReadFile("static/index.html")
	p.index = newAsset("text/html; charset=utf-8", bytes.ReplaceAll(index, []byte(`"/assets/`), []byte(`"/assets/`+p.version+`/`)))
	return p
})

func newAsset(ctype string, body []byte) asset {
	var gz bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&gz, gzip.BestCompression)
	zw.Write(body)
	zw.Close()
	sum := sha256.Sum256(body)
	return asset{ctype: ctype, etag: `W/"` + hex.EncodeToString(sum[:8]) + `"`, body: body, gz: gz.Bytes()}
}

// serve answers with a, or that the browser's copy is still it.
func (a asset) serve(w http.ResponseWriter, r *http.Request, cache string) {
	h := w.Header()
	h.Set("Cache-Control", cache)
	h.Set("ETag", a.etag)
	if strings.Contains(r.Header.Get("If-None-Match"), a.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Type", a.ctype)
	body := a.body
	if takesGzip(r) {
		h.Set("Content-Encoding", "gzip")
		body = a.gz
	}
	w.Write(body)
}

const keepForGood = "public, max-age=31536000, immutable"

// serveAsset serves the scripts and styles from memory, and the rest (fonts,
// licenses) from files. A version not this build's, asked for by a page
// opened before it, gets this build's file, not to be kept under that name.
func (p *pageAssets) serveAsset(files http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/assets/")
		cache := "no-cache"
		if v, rest, ok := strings.Cut(name, "/"); ok && strings.HasPrefix(v, "v-") {
			name = rest
			if v == p.version {
				cache = keepForGood
			}
		}
		if a, ok := p.files[name]; ok {
			a.serve(w, r, cache)
			return
		}
		files.ServeHTTP(w, r)
	})
}
