package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

// An authenticator app signs a browser in as the token does: a phone with
// one has no token to paste. Its codes are RFC 6238's with the parameters
// every app reads (SHA-1, six digits, 30 seconds). A code is one of a
// million, and the web UI can run anything on this Mac (admin mode), so
// wrong codes lock code sign-in for longer and longer (codeLimit); the
// token works throughout.

const (
	codeDigits = 6
	codePeriod = 30 // seconds
	// codeSkew is how many periods either side of now a code is good for:
	// a phone's clock a little off, a code typed as it turns.
	codeSkew = 1
	// secretBytes is RFC 4226's recommended key length.
	secretBytes = 20
	// codeIssuer names psps in the app.
	codeIssuer = "psps"
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// authenticator is what the TOTP file holds: the secret an app was set up
// with, as the app was given it.
type authenticator struct {
	Secret  string    `json:"secret"`
	Created time.Time `json:"created"`

	key []byte
}

func newSecret() (string, error) {
	var b [secretBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return b32.EncodeToString(b[:]), nil
}

// decodeSecret reads a base32 secret as an app shows it: any case, spaces
// and padding allowed. One shorter than 128 bits is refused.
func decodeSecret(s string) ([]byte, error) {
	s = strings.TrimRight(strings.ToUpper(strings.Join(strings.Fields(s), "")), "=")
	key, err := b32.DecodeString(s)
	if err != nil || len(key) < 16 {
		return nil, errors.New("not an authenticator secret")
	}
	return key, nil
}

// hotp is RFC 4226's code for counter.
func hotp(key []byte, counter uint64) string {
	m := hmac.New(sha1.New, key)
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], counter)
	m.Write(b[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", codeDigits, v%1_000_000)
}

// normalCode is code without the spaces or dashes an app shows in it, or ""
// unless that is six digits.
func normalCode(code string) string {
	code = strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' {
			return -1
		}
		return r
	}, code)
	if len(code) != codeDigits {
		return ""
	}
	for _, r := range code {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return code
}

// matchCode is the period within codeSkew of now whose code is code, or -1.
// Every period is compared, so the time taken says nothing of which.
func matchCode(key []byte, code string, now time.Time) int64 {
	code = normalCode(code)
	if code == "" {
		return -1
	}
	cur := now.Unix() / codePeriod
	found := int64(-1)
	for s := cur - codeSkew; s <= cur+codeSkew; s++ {
		if subtle.ConstantTimeCompare([]byte(hotp(key, uint64(s))), []byte(code)) == 1 {
			found = s
		}
	}
	return found
}

// otpauthURI is what an app is given to scan: Google's Key Uri Format, the
// one every app reads.
func otpauthURI(secret, account string) string {
	q := url.Values{
		"secret": {secret}, "issuer": {codeIssuer},
		"algorithm": {"SHA1"}, "digits": {fmt.Sprint(codeDigits)}, "period": {fmt.Sprint(codePeriod)},
	}
	return "otpauth://totp/" + url.PathEscape(codeIssuer) + ":" + url.PathEscape(account) + "?" + q.Encode()
}

// codeAccount names this Mac in the app, next to psps.
func codeAccount() string {
	h, err := os.Hostname()
	if h = strings.TrimSuffix(h, ".local"); err != nil || h == "" {
		return "this Mac"
	}
	return h
}

// readAuthenticator reads the TOTP file; one that does not parse counts as
// none (and says why).
func readAuthenticator(path string) (*authenticator, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var a authenticator
	if err := json.Unmarshal(b, &a); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if a.key, err = decodeSecret(a.Secret); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &a, nil
}

func writeAuthenticator(path string, a *authenticator) error {
	b, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return err
	}
	// The temporary file is made new, so it is the owner's alone whatever
	// one of a crashed write was left with.
	tmp := path + ".tmp"
	os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// Code sign-in's lock: codeFree wrong codes are free, and each one after
// locks code sign-in for twice as long as the one before, from codeLock up
// to codeMaxLock, until codeForget passes without one. At the most that is
// about 30 guesses a day, so a one-in-a-hundred chance of a right one takes
// over three months. It is one count for everyone: through tailscale serve
// every request comes from 127.0.0.1. A right code does not reset it, so
// the operator signing in meanwhile gives a guesser no fresh start.
const (
	codeFree    = 5
	codeLock    = 30 * time.Second
	codeMaxLock = time.Hour
	codeForget  = 24 * time.Hour
)

type codeLimit struct {
	fails       int
	last, until time.Time
}

// wait is how long code sign-in stays locked.
func (l *codeLimit) wait(now time.Time) time.Duration {
	if now.Before(l.until) {
		return l.until.Sub(now)
	}
	return 0
}

// wrong counts a wrong code and is how long it locks code sign-in for.
func (l *codeLimit) wrong(now time.Time) time.Duration {
	if now.Sub(l.last) >= codeForget {
		l.fails = 0
	}
	l.fails++
	l.last = now
	if l.fails <= codeFree {
		return 0
	}
	d := min(codeLock<<min(l.fails-codeFree-1, 10), codeMaxLock)
	l.until = now.Add(d)
	return d
}

// roughly says a lock's length the way a person would: "40s", "4m", "1h".
func roughly(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int((d+time.Second-1)/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int((d+time.Minute-1)/time.Minute))
	}
	return fmt.Sprintf("%dh", int((d+time.Hour-1)/time.Hour))
}
