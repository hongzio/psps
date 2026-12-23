// Package web serves psps's browser UI and puts the daemon API behind a
// token, for the daemon's TCP listener. The listener is loopback-only;
// reaching it from a phone is `tailscale serve`'s job, which brings HTTPS and
// the tailnet's own access control. The token is what stands between the
// API and anything else that can reach the port; once one is set up in
// Settings, an authenticator app's code signs a browser in as well.
package web

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed static
var static embed.FS

const (
	// SessionCookie begins the name of every daemon's session cookie, which
	// holds a session signed with its web token. A browser keeps cookies by host, not port, so
	// each daemon names its own for the port the browser reaches it on
	// (CookieName): under one name, two daemons on one Mac would sign each
	// other's browser out. A browser sends them all to every port of the
	// host, so a forwarded port's HTTP proxy keeps every name that begins so
	// from the isolation, other daemons' too.
	SessionCookie = "psps_session"
	// csrfHeader must accompany every request that changes something. A
	// cross-site page cannot set a custom header without a CORS preflight,
	// which this server never approves.
	csrfHeader = "X-Psps-Request"
	// sessionAge is how long a browser stays signed in without using the
	// UI: every request on the session's cookie starts it again.
	sessionAge = 30 * 24 * 3600
)

// Server is the browser-facing handler. TokenFile is read again when it
// changes, so rotating the token takes effect without a restart; so is
// TOTPFile.
type Server struct {
	API       http.Handler
	TokenFile string
	// TOTPFile holds the authenticator app set up in Settings, whose codes
	// sign a browser in as the token does. Empty means codes never do.
	TOTPFile string
	// Logf, when set, notes sign-ins with a code and wrong codes.
	Logf func(format string, args ...any)
	// Hosts are extra Host header names to accept besides loopback names and
	// *.ts.net (what `tailscale serve` forwards).
	Hosts []string
	// Cookie is the session cookie's name when the request's Host has no
	// port (tailscale serve's HTTPS): CookieName of the port the server
	// listens on. Empty means SessionCookie.
	Cookie string

	now func() time.Time // the clock, for tests

	mu      sync.Mutex
	token   string
	modTime time.Time
	auth    *authenticator
	authMod time.Time
	// usedStep is the period of the last code that signed in: a code is
	// good once (RFC 6238 5.2).
	usedStep int64
	limit    codeLimit
}

// EnsureToken creates the token file unless it exists and returns the token.
func EnsureToken(path string) (string, error) {
	if b, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(b))) >= 32 {
		return strings.TrimSpace(string(b)), nil
	}
	return RotateToken(path)
}

// RotateToken writes a new token, which signs every browser out.
func RotateToken(path string) (string, error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(b[:])
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(tok+"\n"), 0o600); err != nil {
		return "", err
	}
	return tok, os.Rename(tmp, path)
}

// CookieName is the session cookie of the daemon a browser reaches on port.
func CookieName(port int) string { return fmt.Sprintf("%s_%d", SessionCookie, port) }

// cookieName is r's session cookie, named for the port in its Host: the one
// the browser used, which a forward makes another than the one the server
// listens on. Named for the listening port, a daemon on this Mac's 4376 and
// another machine's, forwarded to 127.0.0.1:14376, shared one name in the
// browser and each signed the other out at its every request.
func (s *Server) cookieName(r *http.Request) string {
	if _, p, err := net.SplitHostPort(r.Host); err == nil {
		if port, err := strconv.Atoi(p); err == nil && port > 0 && port < 1<<16 {
			return CookieName(port)
		}
	}
	if s.Cookie != "" {
		return s.Cookie
	}
	return SessionCookie
}

func (s *Server) currentToken() string {
	st, err := os.Stat(s.TokenFile)
	if err != nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !st.ModTime().Equal(s.modTime) {
		b, err := os.ReadFile(s.TokenFile)
		if err != nil {
			return ""
		}
		s.token, s.modTime = strings.TrimSpace(string(b)), st.ModTime()
	}
	return s.token
}

func (s *Server) valid(candidate string) bool {
	tok := s.currentToken()
	return tok != "" && subtle.ConstantTimeCompare([]byte(candidate), []byte(tok)) == 1
}

func (s *Server) Handler() http.Handler {
	assets, _ := fs.Sub(static, "static")
	files := http.FileServer(http.FS(assets))
	mux := http.NewServeMux()
	page := loadAssets()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		page.index.serve(w, r, "no-cache")
	})
	mux.Handle("GET /assets/", page.serveAsset(fonts(files)))
	mux.HandleFunc("GET /login", s.login)
	// A page asks whether it is still signed in when its change stream ends:
	// an EventSource never says it was refused.
	mux.Handle("GET /v1/session", s.requireAuth(http.HandlerFunc(signedIn)))
	// The sign-in page asks which ways in there are.
	mux.HandleFunc("GET /v1/session/methods", s.methods)
	mux.HandleFunc("POST /v1/session", s.session)
	mux.HandleFunc("DELETE /v1/session", s.logout)
	mux.Handle("GET /v1/web/totp", s.requireAuth(http.HandlerFunc(s.totpStatus)))
	mux.Handle("POST /v1/web/totp/new", s.requireAuth(http.HandlerFunc(s.totpNew)))
	mux.Handle("PUT /v1/web/totp", s.requireAuth(http.HandlerFunc(s.totpSet)))
	mux.Handle("DELETE /v1/web/totp", s.requireAuth(http.HandlerFunc(s.totpRemove)))
	mux.Handle("/v1/", s.requireAuth(s.API))
	return s.checkHost(secure(compress(mux)))
}

// fonts lets a browser keep a font: the embedded files carry no date to
// revalidate against, and a font is large and never changes under its
// name (a new one gets a new name).
func fonts(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".woff2") {
			w.Header().Set("Cache-Control", keepForGood)
		}
		next.ServeHTTP(w, r)
	})
}

func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		// Agent output is untrusted text; the UI never renders it as HTML,
		// and this policy would refuse an injected script if it did.
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; "+
			"connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

// checkHost refuses Host names the server was never meant to answer, which
// takes DNS rebinding off the table even before the token check.
func (s *Server) checkHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.TrimSuffix(strings.ToLower(host), ".")
		ok := host == "localhost" || host == "127.0.0.1" || host == "::1" || strings.HasSuffix(host, ".ts.net")
		for _, h := range s.Hosts {
			ok = ok || host == strings.ToLower(h)
		}
		if !ok {
			http.Error(w, "unexpected Host", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// authorized says how r's client signed in, if it did: a bearer always
// with the token itself, a browser with its session cookie.
func (s *Server) authorized(r *http.Request) (by how, ok, bearer bool) {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return byToken, s.valid(strings.TrimPrefix(h, "Bearer ")), true
	}
	c, err := r.Cookie(s.cookieName(r))
	if err != nil {
		return "", false, false
	}
	by, ok = s.sessionOf(c.Value)
	return by, ok, false
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		by, ok, bearer := s.authorized(r)
		if !ok {
			jsonError(w, http.StatusUnauthorized, "sign in with the link from `psps web`")
			return
		}
		// A bearer token is never sent by a browser on its own, so only
		// cookie sessions need the CSRF header.
		if !bearer && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get(csrfHeader) != "1" {
			jsonError(w, http.StatusForbidden, "missing "+csrfHeader+" header")
			return
		}
		if !bearer {
			s.setCookie(w, r, s.issue(by), sessionAge)
		}
		next.ServeHTTP(w, withHow(r, by))
	})
}

func (s *Server) setCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: s.cookieName(r), Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
}

// login exchanges the token in a link for a session cookie and takes the
// token out of the address bar.
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if !s.valid(r.URL.Query().Get("token")) {
		http.Error(w, "this sign-in link is not valid any more; run `psps web` for a new one", http.StatusUnauthorized)
		return
	}
	s.setCookie(w, r, s.issue(byToken), sessionAge)
	http.Redirect(w, r, localPath(r.URL.Query().Get("next")), http.StatusSeeOther)
}

// localPath keeps a post-login redirect on this server: a path, never a
// scheme-relative or absolute URL that would hand the visitor elsewhere.
func localPath(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") || strings.ContainsAny(next, "\r\n") {
		return "/"
	}
	return next
}

// session signs a browser in with the token or an authenticator's code.
// It wants the CSRF header too: a page of another site could otherwise
// post codes from a visitor's browser and use up code sign-in's tries.
func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(csrfHeader) != "1" {
		jsonError(w, http.StatusForbidden, "missing "+csrfHeader+" header")
		return
	}
	var req struct {
		Token string `json:"token"`
		Code  string `json:"code"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)
	if req.Token == "" && req.Code != "" {
		s.signInWithCode(w, r, req.Code)
		return
	}
	if !s.valid(strings.TrimSpace(req.Token)) {
		jsonError(w, http.StatusUnauthorized, "that token is not valid")
		return
	}
	s.setCookie(w, r, s.issue(byToken), sessionAge)
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"ok":true}`))
}

func signedIn(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"ok":true}`))
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	s.setCookie(w, r, "", -1)
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"ok":true}`))
}

func jsonError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
