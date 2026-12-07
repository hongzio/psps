package kisproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/hongzio/psps/internal/creds"
)

// KIS's access token is the daemon's, never the isolation's. KIS sends the
// account holder a KakaoTalk message for every token it issues and issues
// one a minute at most; a token lasts a day, and asking again within six
// hours of one returns it. So the token is kept beside the key in the
// credentials file, survives daemon restarts, and is asked for only when
// it is missing, about to expire, or was just rejected. An isolation's own
// /oauth2/tokenP is answered by the proxy and never reaches KIS.

const (
	// refreshMargin is how long before its expiry a token is replaced.
	refreshMargin = 30 * time.Minute
	// issueGap is KIS's one token a minute, plus a second.
	issueGap = 61 * time.Second
)

// Hosts are KIS's REST servers, by mode.
var Hosts = map[string]string{
	Real:  "https://openapi.koreainvestment.com:9443",
	Paper: "https://openapivts.koreainvestment.com:29443",
}

type keys struct {
	appKey, appSecret string
	token             string
	expires           time.Time
}

func readKeys(c *creds.Store, env string) (keys, error) {
	if c == nil {
		return keys{}, deny(503, "kis: no credentials store is configured")
	}
	f, err := c.Read("kis", env)
	if err != nil {
		return keys{}, deny(503, "kis: %s", err.Error())
	}
	k := keys{appKey: f["appkey"], appSecret: f["appsecret"], token: f["access_token"]}
	if n, err := strconv.ParseInt(f["expires_at"], 10, 64); err == nil {
		k.expires = time.Unix(n, 0)
	}
	return k, nil
}

func (k keys) fresh(now time.Time, rejected string) bool {
	return k.token != "" && k.token != rejected && k.expires.Add(-refreshMargin).After(now)
}

// issuer hands out an env's access token, issuing one from KIS only when
// the stored one will not do.
type issuer struct {
	transport http.RoundTripper
	now       func() time.Time
	hosts     map[string]string
}

type issueState struct {
	mu   sync.Mutex
	last time.Time
}

// issueStates serialise issuing per credentials file and env, across every
// isolation's instance: two isolations sharing an env must not both ask.
var issueStates sync.Map

func issueStateFor(c *creds.Store, env string) *issueState {
	s, _ := issueStates.LoadOrStore(c.Path+"\x00"+env, &issueState{})
	return s.(*issueState)
}

// Token is env's access token and its keys. rejected is a token KIS just
// refused, which is not handed out again.
func (is issuer) Token(ctx context.Context, c *creds.Store, env, mode, rejected string) (keys, bool, error) {
	k, err := readKeys(c, env)
	if err != nil {
		return keys{}, false, err
	}
	if k.fresh(is.now(), rejected) {
		return k, false, nil
	}
	st := issueStateFor(c, env)
	st.mu.Lock()
	defer st.mu.Unlock()
	// Someone may have issued one while this waited.
	if k, err = readKeys(c, env); err != nil {
		return keys{}, false, err
	}
	if k.fresh(is.now(), rejected) {
		return k, false, nil
	}
	if wait := issueGap - is.now().Sub(st.last); !st.last.IsZero() && wait > 0 {
		return keys{}, false, deny(503, "kis: KIS issues one access token a minute and psps asked for one %ds ago; retry in %ds", int(is.now().Sub(st.last).Seconds()), int(wait.Seconds())+1)
	}
	st.last = is.now()
	token, expires, err := is.issue(ctx, k, mode)
	if err != nil {
		return keys{}, false, err
	}
	// The secret may have been replaced while KIS answered; a token for
	// the old key is not written over the new one.
	now, err := readKeys(c, env)
	if err != nil {
		return keys{}, false, err
	}
	if now.appKey != k.appKey || now.appSecret != k.appSecret {
		return keys{}, false, deny(503, "kis: the secret of environment %q changed while a token was being issued; retry", env)
	}
	k.token, k.expires = token, expires
	if err := c.Write("kis", env, map[string]string{
		"appkey": k.appKey, "appsecret": k.appSecret,
		"access_token": token, "expires_at": strconv.FormatInt(expires.Unix(), 10),
	}); err != nil {
		return keys{}, false, err
	}
	return k, true, nil
}

// issue asks KIS for a token: POST /oauth2/tokenP.
func (is issuer) issue(ctx context.Context, k keys, mode string) (string, time.Time, error) {
	body, _ := json.Marshal(map[string]string{"grant_type": "client_credentials", "appkey": k.appKey, "appsecret": k.appSecret})
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", is.hosts[mode]+"/oauth2/tokenP", bytes.NewReader(body))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	resp, err := is.transport.RoundTrip(req)
	if err != nil {
		return "", time.Time{}, deny(502, "kis: could not reach KIS for an access token: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var answer struct {
		Token     string `json:"access_token"`
		ExpiresIn int64  `json:"expires_in"`
		Expired   string `json:"access_token_token_expired"`
		Code      string `json:"error_code"`
		Message   string `json:"error_description"`
	}
	json.Unmarshal(raw, &answer)
	if resp.StatusCode != 200 || answer.Token == "" {
		if answer.Message != "" {
			return "", time.Time{}, deny(502, "kis: KIS issued no access token: %s (%s)", answer.Message, answer.Code)
		}
		return "", time.Time{}, deny(502, "kis: KIS issued no access token (HTTP %d)", resp.StatusCode)
	}
	expires := is.now().Add(time.Duration(answer.ExpiresIn) * time.Second)
	if answer.ExpiresIn <= 0 {
		t, err := time.ParseInLocation("2006-01-02 15:04:05", answer.Expired, kst)
		if err != nil {
			// Neither said when; a day is what KIS documents.
			t = is.now().Add(24 * time.Hour)
		}
		expires = t
	}
	return answer.Token, expires, nil
}

var kst = time.FixedZone("KST", 9*3600)

// tokenRejected is whether a KIS answer says the token itself was
// refused: expired (EGW00123) or not valid (EGW00121). Nothing ran, so
// the request may be sent again with a new one.
func tokenRejected(body []byte) bool {
	var a struct {
		Code string `json:"msg_cd"`
	}
	if json.Unmarshal(body, &a) != nil {
		return false
	}
	return a.Code == "EGW00121" || a.Code == "EGW00123"
}

// expiry is how a token's end is told: KIS's own format, in KST.
func expiry(t time.Time) string { return t.In(kst).Format("2006-01-02 15:04:05") }

// String never prints a secret, so a stray %v of keys leaks nothing.
func (k keys) String() string { return fmt.Sprintf("token until %s", expiry(k.expires)) }
