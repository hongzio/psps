package web

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strconv"
	"time"

	"rsc.io/qr"
)

// methods tells the sign-in page whether to ask for a code. Whether an
// authenticator is set up is all it gives away.
func (s *Server) methods(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]bool{"token": true, "totp": s.currentAuthenticator() != nil})
}

// signInWithCode signs a browser in with an authenticator's code, within
// codeLimit and each code once.
func (s *Server) signInWithCode(w http.ResponseWriter, r *http.Request, code string) {
	now := s.clock()
	s.mu.Lock()
	a := s.authLocked()
	if a == nil {
		s.mu.Unlock()
		jsonError(w, http.StatusUnauthorized, "no authenticator app is set up: sign in with the token")
		return
	}
	if d := s.limit.wait(now); d > 0 {
		s.mu.Unlock()
		w.Header().Set("Retry-After", strconv.Itoa(int((d+time.Second-1)/time.Second)))
		jsonError(w, http.StatusTooManyRequests, "Too many wrong codes. Try again in "+roughly(d)+", or sign in with the token.")
		return
	}
	step := matchCode(a.key, code, now)
	if step < 0 {
		d := s.limit.wrong(now)
		fails := s.limit.fails
		s.mu.Unlock()
		msg := "That code is not right."
		if d > 0 {
			msg += " Too many wrong codes: try again in " + roughly(d) + ", or sign in with the token."
			s.logf("web: wrong authenticator code from %s (%d in a row): code sign-in locked for %s", from(r), fails, d)
		} else {
			s.logf("web: wrong authenticator code from %s (%d in a row)", from(r), fails)
		}
		jsonError(w, http.StatusUnauthorized, msg)
		return
	}
	if step <= s.usedStep {
		s.mu.Unlock()
		jsonError(w, http.StatusUnauthorized, "That code was used already. Wait for the next one.")
		return
	}
	s.usedStep = step
	s.mu.Unlock()
	cookie := s.issue(byCode)
	if cookie == "" {
		jsonError(w, http.StatusUnauthorized, "no authenticator app is set up: sign in with the token")
		return
	}
	s.logf("web: signed in with an authenticator code from %s", from(r))
	s.setCookie(w, r, cookie, sessionAge)
	writeJSON(w, map[string]bool{"ok": true})
}

// from says where a request came from, for the log: through tailscale
// serve, the address it forwarded for and the tailnet login it names.
func from(r *http.Request) string {
	out := r.RemoteAddr
	if f := r.Header.Get("X-Forwarded-For"); f != "" {
		out = f + " via " + out
	}
	if u := r.Header.Get("Tailscale-User-Login"); u != "" {
		out += " (" + u + ")"
	}
	return out
}

type totpState struct {
	Enabled bool       `json:"enabled"`
	Created *time.Time `json:"created,omitempty"`
	// By is how this browser signed in: token or code. Removing or
	// replacing the authenticator signs a code's browsers out.
	By how `json:"by"`
}

func (s *Server) state(r *http.Request) totpState {
	st := totpState{By: howOf(r)}
	if a := s.currentAuthenticator(); a != nil {
		st.Enabled, st.Created = true, &a.Created
	}
	return st
}

func (s *Server) totpStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.state(r))
}

// totpNew makes a secret for an app to be set up with. Nothing is kept:
// the secret comes back with a code from the app (totpSet), so one never
// scanned, or scanned wrong, never locks anyone out.
func (s *Server) totpNew(w http.ResponseWriter, r *http.Request) {
	if s.TOTPFile == "" {
		jsonError(w, http.StatusNotFound, "this daemon signs no one in with codes")
		return
	}
	secret, err := newSecret()
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	uri := otpauthURI(secret, codeAccount())
	code, err := qr.Encode(uri, qr.M)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	code.Scale = 6
	writeJSON(w, map[string]string{
		"secret": secret, "uri": uri, "account": codeAccount(),
		"qr": "data:image/png;base64," + base64.StdEncoding.EncodeToString(code.PNG()),
	})
}

// totpSet sets up the authenticator whose secret totpNew made, once a code
// from the app matches it; it replaces one there was, which signs its
// browsers out, but not this one.
func (s *Server) totpSet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Secret string `json:"secret"`
		Code   string `json:"code"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)
	if s.TOTPFile == "" {
		jsonError(w, http.StatusNotFound, "this daemon signs no one in with codes")
		return
	}
	key, err := decodeSecret(req.Secret)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "That is not a secret psps made: start the setup again.")
		return
	}
	now := s.clock()
	step := matchCode(key, req.Code, now)
	if step < 0 {
		jsonError(w, http.StatusBadRequest, "That code does not match. Check that the app added this key, and that the phone's clock is right.")
		return
	}
	a := &authenticator{Secret: b32.EncodeToString(key), Created: now.UTC().Truncate(time.Second), key: key}
	s.mu.Lock()
	err = writeAuthenticator(s.TOTPFile, a)
	if err == nil {
		var st os.FileInfo
		if st, err = os.Stat(s.TOTPFile); err == nil {
			s.setAuthLocked(a, st.ModTime())
			// The code that confirmed it does not sign anyone in.
			s.usedStep = step
		}
	}
	s.mu.Unlock()
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.logf("web: an authenticator app was set up for signing in")
	if howOf(r) == byCode {
		s.setCookie(w, r, s.issue(byCode), sessionAge)
	}
	writeJSON(w, s.state(r))
}

// totpRemove ends sign-in with codes, and with it every session a code
// began, this browser's too if it was one.
func (s *Server) totpRemove(w http.ResponseWriter, r *http.Request) {
	if s.TOTPFile == "" {
		writeJSON(w, s.state(r))
		return
	}
	s.mu.Lock()
	err := os.Remove(s.TOTPFile)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		err = nil
		s.setAuthLocked(nil, time.Time{})
	}
	s.mu.Unlock()
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.logf("web: the authenticator app was removed; codes no longer sign in")
	st := s.state(r)
	if st.By == byCode {
		s.setCookie(w, r, "", -1)
	}
	writeJSON(w, st)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
