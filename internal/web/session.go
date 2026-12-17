package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// A session cookie says how its browser signed in and until when, signed
// with a key made from the token, and for a code's session from the
// authenticator's secret as well: a new token ends every session, and a
// removed or replaced authenticator the ones its codes began. The token
// itself is not in it, so a cookie a code earned is not the token: it is
// no bearer, and it ends.
//
//	v1.<how>.<expires, unix seconds>.<HMAC-SHA256, base64url>

// how a browser signed in.
type how string

const (
	byToken how = "token"
	byCode  how = "code"
)

const sessionVersion = "v1"

func sessionKey(tok string, by how, a *authenticator) []byte {
	m := hmac.New(sha256.New, []byte(tok))
	m.Write([]byte("psps web session " + sessionVersion + "\x00" + string(by)))
	if by == byCode {
		m.Write([]byte{0})
		m.Write(a.key)
	}
	return m.Sum(nil)
}

func sessionMAC(key []byte, payload string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (s *Server) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// issue is a session cookie for a browser signed in by, good for
// sessionAge, or "" when that way is closed (no token, or no authenticator
// for a code's).
func (s *Server) issue(by how) string {
	tok := s.currentToken()
	if tok == "" {
		return ""
	}
	var a *authenticator
	if by == byCode {
		if a = s.currentAuthenticator(); a == nil {
			return ""
		}
	}
	payload := sessionVersion + "." + string(by) + "." + strconv.FormatInt(s.clock().Add(sessionAge*time.Second).Unix(), 10)
	return payload + "." + sessionMAC(sessionKey(tok, by, a), payload)
}

// sessionOf is how the browser holding the cookie value signed in, if its
// session still holds. A cookie of before sessions were signed holds the
// token itself: it is taken as the token's session, and the answer to it
// replaces it with a signed one.
func (s *Server) sessionOf(value string) (how, bool) {
	tok := s.currentToken()
	if tok == "" || value == "" {
		return "", false
	}
	if !strings.HasPrefix(value, sessionVersion+".") {
		return byToken, subtle.ConstantTimeCompare([]byte(value), []byte(tok)) == 1
	}
	parts := strings.Split(value, ".")
	if len(parts) != 4 {
		return "", false
	}
	by := how(parts[1])
	var a *authenticator
	switch by {
	case byToken:
	case byCode:
		if a = s.currentAuthenticator(); a == nil {
			return "", false
		}
	default:
		return "", false
	}
	exp, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || s.clock().Unix() >= exp {
		return "", false
	}
	want := sessionMAC(sessionKey(tok, by, a), strings.Join(parts[:3], "."))
	if !hmac.Equal([]byte(parts[3]), []byte(want)) {
		return "", false
	}
	return by, true
}

type howKey struct{}

// howOf is how the browser of a request that passed requireAuth signed in;
// a bearer is the token's.
func howOf(r *http.Request) how {
	if by, ok := r.Context().Value(howKey{}).(how); ok {
		return by
	}
	return byToken
}

func withHow(r *http.Request, by how) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), howKey{}, by))
}

// currentAuthenticator is the authenticator set up in Settings, read again
// when its file changes, or nil.
func (s *Server) currentAuthenticator() *authenticator {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authLocked()
}

func (s *Server) authLocked() *authenticator {
	if s.TOTPFile == "" {
		return nil
	}
	st, err := os.Stat(s.TOTPFile)
	if err != nil {
		s.setAuthLocked(nil, time.Time{})
		return nil
	}
	if !st.ModTime().Equal(s.authMod) {
		a, err := readAuthenticator(s.TOTPFile)
		if err != nil {
			s.logf("web: no sign-in with codes: %v", err)
		}
		s.setAuthLocked(a, st.ModTime())
	}
	return s.auth
}

// setAuthLocked takes a as the authenticator; another secret than the one
// before starts the record of used codes again.
func (s *Server) setAuthLocked(a *authenticator, mod time.Time) {
	if a == nil || s.auth == nil || a.Secret != s.auth.Secret {
		s.usedStep = 0
	}
	s.auth, s.authMod = a, mod
}

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}
