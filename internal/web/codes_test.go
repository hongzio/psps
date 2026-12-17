package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// RFC 6238 Appendix B's SHA-1 vectors, cut to six digits.
func TestCodesAreRFC6238s(t *testing.T) {
	key := []byte("12345678901234567890")
	for unix, want := range map[int64]string{
		59: "287082", 1111111109: "081804", 1111111111: "050471",
		1234567890: "005924", 2000000000: "279037", 20000000000: "353130",
	} {
		if got := hotp(key, uint64(unix/codePeriod)); got != want {
			t.Errorf("T=%d: %s, want %s", unix, got, want)
		}
		if step := matchCode(key, want[:3]+" "+want[3:], time.Unix(unix+codePeriod, 0)); step != unix/codePeriod {
			t.Errorf("T=%d: a code from a period ago matched %d", unix, step)
		}
		if step := matchCode(key, want, time.Unix(unix+2*codePeriod, 0)); step != -1 {
			t.Errorf("T=%d: a code from two periods ago matched %d", unix, step)
		}
	}
	for _, bad := range []string{"", "12345", "1234567", "12a456", "１２３４５６"} {
		if matchCode(key, bad, time.Unix(59, 0)) != -1 {
			t.Errorf("%q matched", bad)
		}
	}
}

// codeServer is a server with an authenticator file of its own and a clock
// the test moves.
type codeServer struct {
	*Server
	h   http.Handler
	tok string
	at  time.Time
}

func newCodeServer(t *testing.T) *codeServer {
	t.Helper()
	s, tok := newServer(t)
	s.TOTPFile = filepath.Join(t.TempDir(), "web-totp")
	cs := &codeServer{Server: s, tok: tok, at: time.Unix(1_800_000_000, 0)}
	s.now = func() time.Time { return cs.at }
	cs.h = s.Handler()
	return cs
}

// call sends a JSON request as a browser with the session cookie (none
// when empty), and gives the answer and the session cookie it set.
func (cs *codeServer) call(method, path, session string, body any) (*httptest.ResponseRecorder, string) {
	var b string
	if body != nil {
		j, _ := json.Marshal(body)
		b = string(j)
	}
	r := httptest.NewRequest(method, path, strings.NewReader(b))
	r.Host = "127.0.0.1:4376"
	r.Header.Set(csrfHeader, "1")
	if session != "" {
		r.AddCookie(&http.Cookie{Name: cs.Cookie, Value: session})
	}
	w := httptest.NewRecorder()
	cs.h.ServeHTTP(w, r)
	set := ""
	for _, c := range w.Result().Cookies() {
		if c.Name == cs.Cookie {
			set = c.Value
		}
	}
	return w, set
}

// setUp sets an authenticator up as Settings does, from a browser signed
// in with session, and gives its key.
func (cs *codeServer) setUp(t *testing.T, session string) []byte {
	t.Helper()
	w, _ := cs.call("POST", "/v1/web/totp/new", session, nil)
	var made struct{ Secret, URI, QR string }
	if err := json.Unmarshal(w.Body.Bytes(), &made); err != nil || w.Code != 200 {
		t.Fatalf("new: %d %s", w.Code, w.Body)
	}
	if !strings.HasPrefix(made.URI, "otpauth://totp/psps:") || !strings.Contains(made.URI, "secret="+made.Secret) || !strings.HasPrefix(made.QR, "data:image/png;base64,") {
		t.Fatalf("new = %+v", made)
	}
	key, err := decodeSecret(made.Secret)
	if err != nil || len(key) != secretBytes {
		t.Fatalf("secret %q: %v", made.Secret, err)
	}
	// Nothing is kept until a code confirms it.
	if _, err := os.Stat(cs.TOTPFile); err == nil {
		t.Fatal("a secret was kept before a code confirmed it")
	}
	if w, _ := cs.call("PUT", "/v1/web/totp", session, map[string]string{"secret": made.Secret, "code": cs.wrong(key)}); w.Code != http.StatusBadRequest {
		t.Fatalf("a wrong code set it up: %d", w.Code)
	}
	if w, _ := cs.call("PUT", "/v1/web/totp", session, map[string]string{"secret": made.Secret, "code": cs.code(key)}); w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":true`) {
		t.Fatalf("set: %d %s", w.Code, w.Body)
	}
	st, err := os.Stat(cs.TOTPFile)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("the file: %v %v", st, err)
	}
	return key
}

func (cs *codeServer) step() uint64           { return uint64(cs.at.Unix() / codePeriod) }
func (cs *codeServer) code(key []byte) string { return hotp(key, cs.step()) }
func (cs *codeServer) next()                  { cs.at = cs.at.Add(codePeriod * time.Second) }

// wrong is a code no period near now has.
func (cs *codeServer) wrong(key []byte) string {
	for _, c := range []string{"000000", "111111", "222222", "333333"} {
		if matchCode(key, c, cs.at) < 0 {
			return c
		}
	}
	panic("unreachable")
}
func (cs *codeServer) signIn(code string) (*httptest.ResponseRecorder, string) {
	return cs.call("POST", "/v1/session", "", map[string]string{"code": code})
}

func (cs *codeServer) tokenSession(t *testing.T) string {
	t.Helper()
	w, set := cs.call("POST", "/v1/session", "", map[string]string{"token": cs.tok})
	if w.Code != 200 || !strings.HasPrefix(set, "v1.token.") {
		t.Fatalf("token sign-in: %d %s", w.Code, set)
	}
	return set
}

func holds(cs *codeServer, session string) bool {
	w, _ := cs.call("GET", "/v1/session", session, nil)
	return w.Code == 200
}

func TestSigningInWithACode(t *testing.T) {
	cs := newCodeServer(t)
	if w, _ := cs.call("GET", "/v1/session/methods", "", nil); w.Body.String() != "{\"token\":true,\"totp\":false}\n" {
		t.Fatalf("methods before: %s", w.Body)
	}
	if w, _ := cs.signIn("123456"); w.Code != http.StatusUnauthorized {
		t.Fatalf("a code with no authenticator: %d", w.Code)
	}
	key := cs.setUp(t, cs.tokenSession(t))
	if w, _ := cs.call("GET", "/v1/session/methods", "", nil); w.Body.String() != "{\"token\":true,\"totp\":true}\n" {
		t.Fatalf("methods after: %s", w.Body)
	}
	// The code that confirmed the setup signs no one in.
	if w, _ := cs.signIn(cs.code(key)); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "used already") {
		t.Fatalf("the setup's code: %d %s", w.Code, w.Body)
	}
	cs.next()
	w, session := cs.signIn(cs.code(key))
	if w.Code != 200 || !strings.HasPrefix(session, "v1.code.") {
		t.Fatalf("code sign-in: %d %s %q", w.Code, w.Body, session)
	}
	if !holds(cs, session) {
		t.Fatal("the code's session does not hold")
	}
	if w, _ := cs.call("GET", "/v1/web/totp", session, nil); !strings.Contains(w.Body.String(), `"by":"code"`) {
		t.Fatalf("status: %s", w.Body)
	}
	// A code is good once.
	if w, _ := cs.signIn(cs.code(key)); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "used already") {
		t.Fatalf("the same code again: %d %s", w.Code, w.Body)
	}
	// Without the CSRF header no code is even looked at.
	r := httptest.NewRequest("POST", "/v1/session", strings.NewReader(`{"code":"123456"}`))
	r.Host = "127.0.0.1:4376"
	rw := httptest.NewRecorder()
	cs.h.ServeHTTP(rw, r)
	if rw.Code != http.StatusForbidden {
		t.Fatalf("no CSRF header: %d", rw.Code)
	}
	// A session ends 30 days after its last use.
	cs.at = cs.at.Add(sessionAge*time.Second - time.Second)
	if !holds(cs, session) {
		t.Fatal("ended before 30 days")
	}
	cs.at = cs.at.Add(time.Second)
	if holds(cs, session) {
		t.Fatal("held past 30 days")
	}
}

func TestSessionsCannotBeForged(t *testing.T) {
	cs := newCodeServer(t)
	session := cs.tokenSession(t)
	parts := strings.Split(session, ".")
	for name, v := range map[string]string{
		"later expiry":  parts[0] + ".token." + "9999999999." + parts[3],
		"other method":  parts[0] + ".code." + parts[2] + "." + parts[3],
		"no mac":        strings.Join(parts[:3], ".") + ".",
		"extra part":    session + ".x",
		"other version": "v2" + session[2:],
	} {
		if holds(cs, v) {
			t.Errorf("%s: signed in", name)
		}
	}
	// A cookie from before sessions were signed is the token itself: it
	// still holds, and is replaced with a signed one.
	w, set := cs.call("GET", "/v1/session", cs.tok, nil)
	if w.Code != 200 || !strings.HasPrefix(set, "v1.token.") {
		t.Fatalf("the token as cookie: %d %q", w.Code, set)
	}
	// A new token ends every session.
	time.Sleep(10 * time.Millisecond) // a distinct mtime
	if _, err := RotateToken(cs.TokenFile); err != nil {
		t.Fatal(err)
	}
	if holds(cs, session) {
		t.Fatal("a session outlived the token")
	}
}

func TestWrongCodesLockCodeSignIn(t *testing.T) {
	cs := newCodeServer(t)
	key := cs.setUp(t, cs.tokenSession(t))
	cs.next()
	for i := range codeFree {
		if w, _ := cs.signIn(cs.wrong(key)); w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "Too many") {
			t.Fatalf("wrong code %d: %d %s", i+1, w.Code, w.Body)
		}
	}
	w, _ := cs.signIn(cs.wrong(key))
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "try again in 30s") {
		t.Fatalf("wrong code %d: %d %s", codeFree+1, w.Code, w.Body)
	}
	// Locked, a right code is not looked at either; the token still works.
	w, _ = cs.signIn(cs.code(key))
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "30" {
		t.Fatalf("locked: %d %s %v", w.Code, w.Body, w.Header())
	}
	cs.tokenSession(t)
	// Each wrong code after doubles the lock, up to an hour.
	for _, want := range []string{"1m", "2m", "4m", "8m", "16m", "32m", "1h", "1h"} {
		cs.at = cs.at.Add(cs.limit.wait(cs.at))
		if w, _ := cs.signIn(cs.wrong(key)); !strings.Contains(w.Body.String(), "try again in "+want) {
			t.Fatalf("want a lock of %s: %s", want, w.Body)
		}
	}
	// A right code once the lock is over signs in, and does not start the
	// count again.
	cs.at = cs.at.Add(cs.limit.wait(cs.at))
	if w, _ := cs.signIn(cs.code(key)); w.Code != 200 {
		t.Fatalf("after the lock: %d %s", w.Code, w.Body)
	}
	if w, _ := cs.signIn(cs.wrong(key)); !strings.Contains(w.Body.String(), "try again in 1h") {
		t.Fatalf("after a right code: %s", w.Body)
	}
	// A day without a wrong code forgets them.
	cs.at = cs.at.Add(codeForget)
	if w, _ := cs.signIn(cs.wrong(key)); w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "Too many") {
		t.Fatalf("a day later: %d %s", w.Code, w.Body)
	}
}

func TestRemovingOrReplacingTheAuthenticatorEndsItsSessions(t *testing.T) {
	cs := newCodeServer(t)
	byToken := cs.tokenSession(t)
	key := cs.setUp(t, byToken)
	signInWithCode := func() string {
		t.Helper()
		cs.next()
		w, s := cs.signIn(cs.code(key))
		if w.Code != 200 {
			t.Fatalf("code sign-in: %d %s", w.Code, w.Body)
		}
		return s
	}
	phone, tablet := signInWithCode(), signInWithCode()

	// Replaced from the phone: the tablet is signed out, the phone stays,
	// on a cookie of the new authenticator.
	cs.next()
	key = func() []byte {
		w, _ := cs.call("POST", "/v1/web/totp/new", phone, nil)
		var made struct{ Secret string }
		json.Unmarshal(w.Body.Bytes(), &made)
		k, _ := decodeSecret(made.Secret)
		w, set := cs.call("PUT", "/v1/web/totp", phone, map[string]string{"secret": made.Secret, "code": cs.code(k)})
		if w.Code != 200 || !strings.HasPrefix(set, "v1.code.") {
			t.Fatalf("replace: %d %s", w.Code, w.Body)
		}
		phone = set
		return k
	}()
	if holds(cs, tablet) {
		t.Fatal("the tablet outlived the authenticator it signed in with")
	}
	if !holds(cs, phone) || !holds(cs, byToken) {
		t.Fatal("replacing signed out the phone that did it, or the token's browser")
	}
	tablet = signInWithCode()

	// Removed: every code's session ends, the token's does not.
	w, set := cs.call("DELETE", "/v1/web/totp", byToken, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":false`) || !strings.HasPrefix(set, "v1.token.") {
		t.Fatalf("remove: %d %s %q", w.Code, w.Body, set)
	}
	if holds(cs, phone) || holds(cs, tablet) {
		t.Fatal("a code's session outlived the authenticator")
	}
	if !holds(cs, byToken) {
		t.Fatal("removing signed the token's browser out")
	}
	cs.next()
	if w, _ := cs.signIn(cs.code(key)); w.Code != http.StatusUnauthorized {
		t.Fatalf("a code after removal: %d", w.Code)
	}
}

// Deleting the file by hand is as good as Remove in Settings.
func TestDeletingTheFileEndsCodeSignIn(t *testing.T) {
	cs := newCodeServer(t)
	key := cs.setUp(t, cs.tokenSession(t))
	cs.next()
	_, session := cs.signIn(cs.code(key))
	if err := os.Remove(cs.TOTPFile); err != nil {
		t.Fatal(err)
	}
	if holds(cs, session) {
		t.Fatal("a code's session outlived the file")
	}
}
