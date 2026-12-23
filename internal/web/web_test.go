package web

import (
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newServer(t *testing.T) (*Server, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "web-token")
	tok, err := EnsureToken(path)
	if err != nil {
		t.Fatal(err)
	}
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("api " + r.Method)) })
	return &Server{API: api, TokenFile: path, Cookie: CookieName(4376)}, tok
}

func do(h http.Handler, method, url string, mod func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, url, nil)
	r.Host = "127.0.0.1:4376"
	if mod != nil {
		mod(r)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestAPIRequiresTheToken(t *testing.T) {
	s, tok := newServer(t)
	h := s.Handler()
	if w := do(h, "GET", "/v1/agents", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("no credentials: %d", w.Code)
	}
	if w := do(h, "GET", "/v1/agents", func(r *http.Request) { r.Header.Set("Authorization", "Bearer nope") }); w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer: %d", w.Code)
	}
	if w := do(h, "POST", "/v1/agents", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }); w.Body.String() != "api POST" {
		t.Fatalf("bearer: %d %s", w.Code, w.Body)
	}
}

func TestLoginLinkSetsAStrictCookie(t *testing.T) {
	s, tok := newServer(t)
	h := s.Handler()
	w := do(h, "GET", "/login?token="+tok, nil)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("login: %d %v", w.Code, w.Header())
	}
	c := w.Result().Cookies()[0]
	// The cookie is a session signed with the token, not the token.
	if c.Name != "psps_session_4376" || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || !strings.HasPrefix(c.Value, "v1.token.") || strings.Contains(c.Value, tok) {
		t.Fatalf("cookie = %+v", c)
	}
	session := c.Value
	withCookie := func(r *http.Request) { r.AddCookie(&http.Cookie{Name: s.Cookie, Value: session}) }
	w = do(h, "GET", "/v1/agents", withCookie)
	if w.Body.String() != "api GET" {
		t.Fatalf("cookie GET: %d", w.Code)
	}
	// Using the session starts its 30 days again.
	if c := w.Result().Cookies(); len(c) != 1 || c[0].Name != s.Cookie || !strings.HasPrefix(c[0].Value, "v1.token.") || c[0].MaxAge != sessionAge || !c[0].HttpOnly || c[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie GET set %+v", c)
	}
	// A session cookie is no bearer.
	if w := do(h, "GET", "/v1/agents", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+session) }); w.Code != http.StatusUnauthorized {
		t.Fatalf("session as bearer: %d", w.Code)
	}
	// A bearer client has no cookie to extend, and a refused one gets none.
	if w := do(h, "GET", "/v1/agents", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }); len(w.Result().Cookies()) != 0 {
		t.Fatalf("bearer GET set %+v", w.Result().Cookies())
	}
	if w := do(h, "GET", "/v1/agents", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: s.Cookie, Value: "nope"}) }); len(w.Result().Cookies()) != 0 {
		t.Fatalf("refused GET set %+v", w.Result().Cookies())
	}
	// A cookie alone cannot change anything: the CSRF header is required.
	if w := do(h, "POST", "/v1/agents", withCookie); w.Code != http.StatusForbidden {
		t.Fatalf("cookie POST without header: %d", w.Code)
	}
	if w := do(h, "POST", "/v1/agents", func(r *http.Request) { withCookie(r); r.Header.Set(csrfHeader, "1") }); w.Body.String() != "api POST" {
		t.Fatalf("cookie POST with header: %d", w.Code)
	}
	if w := do(h, "GET", "/login?token=bad", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("bad login link: %d", w.Code)
	}
}

// A browser keeps cookies by host, not port: two daemons on one Mac, each
// with a token of its own, must not sign each other's browser out. Nor must
// two that both listen on 4376, one on this Mac and one on another, reached
// here through a forward (127.0.0.1:14376): the port the browser used names
// the cookie, not the one listened on.
func TestTwoDaemonsShareABrowser(t *testing.T) {
	for _, forwarded := range []bool{false, true} {
		jar, _ := cookiejar.New(nil)
		browser := &http.Client{Jar: jar}
		start := func() (string, string) {
			s, tok := newServer(t) // listening on 4376, as far as it knows
			srv := httptest.NewUnstartedServer(s.Handler())
			if !forwarded {
				s.Cookie = CookieName(srv.Listener.Addr().(*net.TCPAddr).Port)
			}
			srv.Start()
			t.Cleanup(srv.Close)
			return srv.URL, tok
		}
		a, aTok := start()
		b, bTok := start()
		for _, d := range [][2]string{{a, aTok}, {b, bTok}} {
			resp, err := browser.Get(d[0] + "/login?token=" + d[1])
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		}
		// Twice: a request starts its session's 30 days again, which must
		// not overwrite the other daemon's either.
		for range 2 {
			for _, u := range []string{a, b} {
				resp, err := browser.Get(u + "/v1/agents")
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Errorf("forwarded=%v: %s signed out: %d", forwarded, u, resp.StatusCode)
				}
			}
		}
	}
	// The cookie of before the name had a port is not read.
	s, tok := newServer(t)
	if w := do(s.Handler(), "GET", "/v1/agents", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: SessionCookie, Value: tok}) }); w.Code != http.StatusUnauthorized {
		t.Fatalf("the unported cookie: %d", w.Code)
	}
}

// Without a port in Host (tailscale serve's HTTPS on 443) the cookie is
// the one named for the listening port, so such a session outlives the
// naming by Host.
func TestAHostWithoutAPortUsesTheListeningPortsCookie(t *testing.T) {
	s, tok := newServer(t)
	h := s.Handler()
	onTailnet := func(r *http.Request) { r.Host = "mini.example.ts.net" }
	w := do(h, "GET", "/login?token="+tok, onTailnet)
	if c := w.Result().Cookies(); len(c) != 1 || c[0].Name != "psps_session_4376" {
		t.Fatalf("login set %+v", c)
	}
	if w := do(h, "GET", "/v1/agents", func(r *http.Request) {
		onTailnet(r)
		r.AddCookie(&http.Cookie{Name: "psps_session_4376", Value: tok})
	}); w.Body.String() != "api GET" {
		t.Fatalf("cookie GET: %d", w.Code)
	}
}

// GET /v1/session tells a page whose change stream ended whether it was
// signed out, which an EventSource never says; it is answered here, not by
// the daemon's API.
func TestSessionSaysWhetherSignedIn(t *testing.T) {
	s, tok := newServer(t)
	h := s.Handler()
	if w := do(h, "GET", "/v1/session", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("signed out: %d", w.Code)
	}
	if w := do(h, "GET", "/v1/session", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: s.Cookie, Value: "nope"}) }); w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", w.Code)
	}
	w := do(h, "GET", "/v1/session", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: s.Cookie, Value: tok}) })
	if w.Code != http.StatusOK || w.Body.String() != `{"ok":true}` {
		t.Fatalf("signed in: %d %s", w.Code, w.Body)
	}
}

func TestRotatingTheTokenSignsEveryoneOut(t *testing.T) {
	s, tok := newServer(t)
	h := s.Handler()
	time.Sleep(10 * time.Millisecond) // a distinct mtime
	if _, err := RotateToken(s.TokenFile); err != nil {
		t.Fatal(err)
	}
	if w := do(h, "GET", "/v1/agents", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }); w.Code != http.StatusUnauthorized {
		t.Fatalf("old token still works: %d", w.Code)
	}
}

func TestHostCheckAndHeaders(t *testing.T) {
	s, _ := newServer(t)
	h := s.Handler()
	if w := do(h, "GET", "/", func(r *http.Request) { r.Host = "evil.example" }); w.Code != http.StatusMisdirectedRequest {
		t.Fatalf("foreign Host: %d", w.Code)
	}
	w := do(h, "GET", "/", func(r *http.Request) { r.Host = "mini.example.ts.net" })
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "<title>psps</title>") {
		t.Fatalf("index via ts.net: %d", w.Code)
	}
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("CSP = %q", csp)
	}
	if w := do(h, "GET", "/assets/app.js", nil); w.Code != http.StatusOK {
		t.Fatalf("app.js: %d", w.Code)
	}
	w = do(h, "GET", "/assets/hangul-mono.woff2", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("font: %d, Cache-Control %q", w.Code, w.Header().Get("Cache-Control"))
	}
	if cc := do(h, "GET", "/assets/app.js", nil).Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("app.js Cache-Control = %q, want no-cache", cc)
	}
}

func TestLoginRedirectStaysLocal(t *testing.T) {
	s, tok := newServer(t)
	h := s.Handler()
	for next, want := range map[string]string{
		"/#/isolations":        "/#/isolations",
		"//evil.example/":      "/",
		"https://evil.example": "/",
		"/\\evil.example":      "/",
		"":                     "/",
	} {
		w := do(h, "GET", "/login?token="+tok+"&next="+url.QueryEscape(next), nil)
		if got := w.Header().Get("Location"); got != want {
			t.Errorf("next=%q redirected to %q, want %q", next, got, want)
		}
	}
}
