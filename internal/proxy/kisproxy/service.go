// Package kisproxy is 한국투자증권 (Korea Investment & Securities) Open
// API's REST side, behind a table of every endpoint KIS's official
// examples call: an env opens markets and families (quotes, account reads,
// orders) and names the accounts requests may touch, and the app key, its
// secret and the access token stay on the Mac.
package kisproxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hongzio/psps/internal/creds"
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/store"
)

const (
	Port = 3031
	// maxBody caps a request body: an order is a few hundred bytes.
	maxBody = 64 << 10
	// inspect is how much of an answer is held to see whether KIS refused
	// the token; KIS's answers to one page are well under it.
	inspect     = 1 << 20
	hashkeyPath = "/uapi/hashkey"
)

// Rates are the default calls a second per app key, a little under KIS's
// documented limits: 20 on the real server and 2 on paper (the official
// examples' own pacing). A key's real limit can be lower, so an env sets
// its own (rate). Either is kept per app key across every isolation,
// since KIS counts the key, not who used it.
var Rates = map[string]float64{Real: 18, Paper: 2}

type Service struct {
	// Transport defaults to a TLS-verifying one; tests point it at a tap.
	Transport http.RoundTripper
	// Now defaults to time.Now.
	Now func() time.Time
}

func (Service) Name() string { return "kis" }
func (Service) Ports() []int { return []int{Port} }
func (Service) Summary() string {
	return "한국투자증권 Open API (REST); markets and quote/account/order families per env, an account allowlist, the app key and token kept on the Mac"
}

func (Service) Fields() []proxy.Field {
	return []proxy.Field{
		{Key: "mode", Kind: proxy.String, Flag: "mode", Metavar: "MODE", Choices: Modes,
			Help: "real (default) or paper (모의투자): which server, and whose keys; paper keys are separate"},
		{Key: "markets", Kind: proxy.List, Flag: "allow-market", Clear: "clear-markets", Metavar: "MARKET", Choices: Markets,
			Help: "a market that opens (repeat; replaces the list; default all)"},
		{Key: "families", Kind: proxy.List, Flag: "allow-api", Clear: "clear-apis", Metavar: "FAMILY", Choices: Families,
			Help: "quote (시세), account (잔고·체결·예수금 조회) or order (주문·정정·취소); repeat; replaces the list; default quote and account"},
		{Key: "rate", Kind: proxy.Int, Flag: "rate", Metavar: "N",
			Help: "calls a second through the app key, across every isolation (0 for the default: 18 real, 2 paper); lower it when KIS answers EGW00201 below the default"},
		{Key: "accounts", Kind: proxy.List, Flag: "allow-account", Clear: "clear-accounts", Metavar: "CANO-PRDT[=CAPS]",
			Caps: []proxy.Cap{{Name: Account, Help: "read the account"}, {Name: Order, Help: "order on it (needs account)"}},
			Help: "an account the app key opens, 12345678-01; =account reads it but never orders (repeat; replaces the list)"},
	}
}

func (Service) Settings() []proxy.Field                { return nil }
func (Service) NormalizeSettings(map[string]any) error { return nil }

func (Service) Normalize(name string, env map[string]any) ([]string, error) {
	mode := proxy.StringOr(env, "mode", Real)
	if !contains(Modes, mode) {
		return nil, fmt.Errorf("--mode %q is not real or paper", mode)
	}
	env["mode"] = mode
	// Absent is a new env: the defaults. Empty is a list someone cleared.
	markets := Markets
	if _, ok := env["markets"]; ok {
		markets = proxy.Strings(env, "markets")
	}
	for _, m := range markets {
		if !contains(Markets, m) {
			return nil, fmt.Errorf("%q is not a market (have: %s)", m, strings.Join(Markets, ", "))
		}
	}
	families := []string{Quote, Account}
	if _, ok := env["families"]; ok {
		families = proxy.Strings(env, "families")
	}
	for _, f := range families {
		if !contains(Families, f) {
			return nil, fmt.Errorf("%q is not a family (have: %s)", f, strings.Join(Families, ", "))
		}
	}
	accounts, err := MergeAccounts(proxy.Strings(env, "accounts"))
	if err != nil {
		return nil, err
	}
	// Absent and 0 are the mode's default, which follows a change of mode.
	switch rate := proxy.IntOr(env, "rate", 0); {
	case rate < 0:
		return nil, fmt.Errorf("--rate %d: calls a second is 1 or more, or 0 for the default", rate)
	case rate == 0:
		delete(env, "rate")
	default:
		env["rate"] = rate
	}
	var warn []string
	// An order whose account cannot be read is a boundary nobody chose:
	// the order goes, and the operator hears which flags keep it.
	if contains(families, Order) && !contains(families, Account) {
		families = without(families, Order)
		warn = append(warn, fmt.Sprintf("env %q: order was dropped because account is not open; `psps env edit kis %s%s` keeps both",
			name, name, flags("allow-api", append(append([]string(nil), families...), Account, Order))))
	}
	env["markets"] = sortedSet(markets)
	env["families"] = sortedSet(families)
	env["accounts"] = accounts
	if len(markets) == 0 || len(families) == 0 {
		warn = append(warn, fmt.Sprintf("env %q opens no market or no family; every request is refused", name))
	}
	if len(accounts) == 0 && (contains(families, Account) || contains(families, Order)) {
		warn = append(warn, fmt.Sprintf("env %q lists no account; account reads and orders are refused until --allow-account", name))
	}
	if contains(families, Order) {
		var ordering []string
		e := Env{Accounts: accounts}
		for _, a := range e.AccountNames() {
			if caps, _ := e.accountCaps(a); caps[Order] {
				ordering = append(ordering, a)
			}
		}
		what := "real orders"
		if mode == Paper {
			what = "paper (모의투자) orders"
		}
		warn = append(warn, fmt.Sprintf("env %q opens orders: agents can place, change and cancel %s on %s, with no confirmation from you",
			name, what, orNone(ordering)))
	}
	return warn, nil
}

// TokenKeys: one per env, because the token is the env selector.
func (Service) TokenKeys(x store.Exposure) []string { return x.Envs }

func decodeEnvs(v proxy.View) (map[string]Env, error) {
	envs := map[string]Env{}
	for _, name := range v.Exposure.Envs {
		if _, ok := v.Envs[name]; !ok {
			continue
		}
		var e Env
		if err := v.Decode(name, &e); err != nil {
			return nil, fmt.Errorf("kis env %s: %w", name, err)
		}
		envs[name] = e
	}
	return envs, nil
}

// Workspace hands the isolation what KIS's own examples read: an app key
// and secret, which are the env's workspace token, and a base URL that is
// the proxy. KIS_APP_KEY_<ENV> picks another env.
func (Service) Workspace(v proxy.View) (proxy.Workspace, error) {
	envs, err := decodeEnvs(v)
	if err != nil {
		return proxy.Workspace{}, err
	}
	def := v.Exposure.Default
	tok := v.Tokens[def]
	ws := proxy.Workspace{Env: []string{
		fmt.Sprintf("KIS_BASE_URL=http://127.0.0.1:%d", Port),
		"KIS_APP_KEY=" + tok,
		"KIS_APP_SECRET=" + tok,
		"KIS_MODE=" + envs[def].mode(),
	}}
	if accts := envs[def].AccountNames(); len(accts) > 0 {
		ws.Env = append(ws.Env, "KIS_ACCOUNT="+accts[0])
	}
	names := append([]string(nil), v.Exposure.Envs...)
	sort.Strings(names)
	for _, n := range names {
		if t := v.Tokens[n]; t != "" {
			ws.Env = append(ws.Env, "KIS_APP_KEY_"+proxy.EnvSuffix(n)+"="+t, "KIS_MODE_"+proxy.EnvSuffix(n)+"="+envs[n].mode())
		}
	}
	ws.Files = proxy.SkillFiles("kis", skillBody(v, envs))
	return ws, nil
}

func (Service) Managed() []string { return proxy.SkillDirs("kis") }

func (s Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s Service) transport() http.RoundTripper {
	if s.Transport != nil {
		return s.Transport
	}
	return &http.Transport{
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	}
}

func (s Service) issuer() issuer {
	return issuer{transport: s.transport(), now: s.now, hosts: Hosts}
}

func (s Service) New(h proxy.Host) proxy.Instance {
	in := &instance{h: h, transport: s.transport(), issuer: s.issuer(), now: s.now}
	in.srv = &http.Server{Handler: in, ReadHeaderTimeout: 30 * time.Second}
	return in
}

// buckets are per app key and mode, for the daemon's life, shared by every
// isolation's instance. The rate is the env's at each request, so an edit
// takes effect on the next one without refilling the bucket; two envs on
// one key with different rates share what is left.
var buckets sync.Map

func bucketFor(appKey, mode string, rate float64) *proxy.TokenBucket {
	sum := sha256.Sum256([]byte(mode + "\x00" + appKey))
	key := hex.EncodeToString(sum[:8])
	b, ok := buckets.Load(key)
	if !ok {
		b, _ = buckets.LoadOrStore(key, proxy.NewTokenBucket(rate*60, rate, nil))
	}
	tb := b.(*proxy.TokenBucket)
	tb.SetRate(rate*60, rate)
	return tb
}

type instance struct {
	h         proxy.Host
	transport http.RoundTripper
	issuer    issuer
	now       func() time.Time
	srv       *http.Server
}

func (in *instance) Serve(port int, l net.Listener) error {
	if port != Port {
		return fmt.Errorf("kis proxy: no service on port %d", port)
	}
	return in.srv.Serve(l)
}

func (in *instance) logf(format string, a ...any) { in.h.Logf("kis", format, a...) }

// refuse answers in KIS's own error shape, so its examples and SDKs show
// the reason as msg1.
func (in *instance) refuse(w http.ResponseWriter, r *http.Request, status int, code, reason string, retry time.Duration) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.Encode(map[string]string{"rt_cd": "1", "msg_cd": code, "msg1": reason})
	if retry > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.Header().Set("Connection", "close")
	w.WriteHeader(status)
	w.Write(buf.Bytes())
	in.logf("DENY %s %s: %s", r.Method, r.URL.Path, firstLine(reason))
}

func (in *instance) refuseErr(w http.ResponseWriter, r *http.Request, err error) {
	status := 403
	if d, ok := err.(*Denied); ok {
		status = d.Status
	}
	in.refuse(w, r, status, "PSPS", err.Error(), 0)
}

// presented is the workspace token a request carries: as its app key,
// which is how KIS's examples send it, or as the bearer token the proxy's
// own /oauth2/tokenP handed out. Two that differ are refused.
func presented(r *http.Request) (string, error) {
	app := r.Header.Get("appkey")
	bearer := ""
	if a := r.Header.Get("Authorization"); len(a) > 7 && strings.EqualFold(a[:7], "bearer ") {
		bearer = strings.TrimSpace(a[7:])
	}
	if app != "" && bearer != "" && app != bearer {
		return "", deny(403, "kis: the appkey header and the bearer token are different workspace tokens; send one env's")
	}
	if app == "" {
		app = bearer
	}
	return app, nil
}

// ResolveEnv is which exposed env a workspace token names. Every candidate
// is compared, so a mismatch costs what a match does.
func ResolveEnv(tokens map[string]string, envs []string, token string) string {
	found := ""
	for _, name := range envs {
		want := tokens[name]
		if token != "" && want != "" && subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1 {
			found = name
		}
	}
	return found
}

const wrongToken = "kis: this proxy knows an isolation by its per-environment workspace token, sent as the appkey header (KIS_APP_KEY); KIS's real app key never enters the isolation"

func (in *instance) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rawPath, rawQuery := proxy.RawTarget(r)
	v, err := in.h.View()
	if err != nil {
		in.refuse(w, r, 503, "PSPS", err.Error(), 0)
		return
	}
	if !v.Enabled {
		in.refuse(w, r, 503, "PSPS", fmt.Sprintf("kis: the proxy is off for isolation %s; the operator turns it on with `psps iso expose %s kis <env>`", in.h.Name(), in.h.Name()), 0)
		return
	}
	switch rawPath {
	case "/oauth2/tokenP":
		in.answerToken(w, r, v)
		return
	case "/oauth2/revokeP":
		in.answerRevoke(w, r, v)
		return
	case "/oauth2/Approval":
		in.refuse(w, r, 501, "PSPS", "kis: real-time (WebSocket) quotes are not proxied; poll the REST quotes instead", 0)
		return
	}
	tok, err := presented(r)
	if err != nil {
		in.refuseErr(w, r, err)
		return
	}
	name := ResolveEnv(v.Tokens, v.Exposure.Envs, tok)
	if name == "" {
		in.refuse(w, r, 403, "PSPS", wrongToken, 0)
		return
	}
	envs, err := decodeEnvs(v)
	if err != nil {
		in.refuse(w, r, 503, "PSPS", err.Error(), 0)
		return
	}
	e, ok := envs[name]
	if !ok {
		in.refuse(w, r, 503, "PSPS", fmt.Sprintf("kis: environment %q was removed but is still exposed here; the operator re-exposes with `psps iso expose %s kis ...`", name, in.h.Name()), 0)
		return
	}
	if r.ContentLength < 0 {
		in.refuse(w, r, 411, "PSPS", "kis: chunked request bodies are not accepted; send a Content-Length", 0)
		return
	}
	if r.ContentLength > maxBody {
		in.refuse(w, r, 413, "PSPS", fmt.Sprintf("kis: a body over %d bytes is not accepted", maxBody), 0)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		in.refuse(w, r, 400, "PSPS", "kis: the request body could not be read", 0)
		return
	}
	trs := r.Header.Values("tr_id")
	if len(trs) > 1 {
		in.refuse(w, r, 400, "PSPS", "kis: one tr_id header, not several", 0)
		return
	}
	tr := ""
	if len(trs) == 1 {
		tr = strings.TrimSpace(trs[0])
	}
	var d Decision
	if rawPath == hashkeyPath {
		// A hash of an order body, for the hashkey header KIS takes but
		// no longer requires; it orders nothing, and opens with orders.
		if r.Method != "POST" || rawQuery != "" || !contains(e.Families, Order) {
			in.refuse(w, r, 403, "PSPS", fmt.Sprintf("kis: %s is a POST for orders, which environment %q does not open", hashkeyPath, name), 0)
			return
		}
		d.Family, d.Title = "hashkey", "hashkey"
	} else if d, err = Decide(name, e, Request{Method: r.Method, Path: rawPath, Query: rawQuery, TRID: tr, Body: body}); err != nil {
		in.refuseErr(w, r, err)
		return
	}
	k, _, err := in.issuer.Token(r.Context(), in.h.Creds, name, e.mode(), "")
	if err != nil {
		in.refuseErr(w, r, err)
		return
	}
	if ok, retry := bucketFor(k.appKey, e.mode(), e.rate()).Allow(); !ok {
		// KIS's own code for it, so code written for KIS backs off the
		// way it already does.
		in.refuse(w, r, 429, "EGW00201", fmt.Sprintf("kis: this app key's rate (%g calls a second, kept across every isolation) is spent; wait and retry", e.rate()), retry)
		return
	}
	target := Hosts[e.mode()] + rawPath
	if rawQuery != "" {
		target += "?" + rawQuery
	}
	resp, held, err := in.send(r, target, tr, body, k)
	if err == nil && held != nil && tokenRejected(held) {
		// KIS refused the token itself, so nothing ran: once more with a
		// new one.
		resp.Body.Close()
		if k, _, err = in.issuer.Token(r.Context(), in.h.Creds, name, e.mode(), k.token); err != nil {
			in.refuseErr(w, r, err)
			return
		}
		resp, held, err = in.send(r, target, tr, body, k)
	}
	if err != nil {
		in.logf("UPSTREAM-ERROR %s %s: %v", r.Method, rawPath, err)
		in.refuse(w, r, 502, "PSPS", "kis: upstream unavailable: "+err.Error(), 0)
		return
	}
	defer resp.Body.Close()
	mark := ""
	if d.Family == Order {
		mark = " ORDER"
	}
	acct := ""
	if d.Account != "" {
		acct = " acct=" + mask(d.Account)
	}
	in.logf("%s %s [%s %s%s tr_id=%s env=%s%s] -> %d%s", r.Method, rawPath, d.Market, d.Family, mark, tr, name, acct, resp.StatusCode, msgCode(held))
	if held != nil {
		proxy.CopyHeaders(w.Header(), resp.Header, "content-length")
		w.Header().Set("Content-Length", strconv.Itoa(len(held)))
		w.WriteHeader(resp.StatusCode)
		w.Write(held)
		return
	}
	proxy.Relay(w, resp)
}

// send makes one request to KIS with the real keys and token. An answer
// small enough to be a refusal of the token is read whole and returned as
// held; a larger one is left to stream.
func (in *instance) send(r *http.Request, target, tr string, body []byte, k keys) (*http.Response, []byte, error) {
	var rd io.Reader
	if len(body) > 0 {
		rd = bytes.NewReader(body)
	}
	up, err := http.NewRequestWithContext(r.Context(), r.Method, target, rd)
	if err != nil {
		return nil, nil, err
	}
	up.ContentLength = int64(len(body))
	if ct := r.Header.Get("Content-Type"); ct != "" {
		up.Header.Set("Content-Type", ct)
	} else if r.Method == "POST" {
		up.Header.Set("Content-Type", "application/json; charset=UTF-8")
	}
	if a := r.Header.Get("Accept"); a != "" {
		up.Header.Set("Accept", a)
	}
	// KIS's own headers, spelled as its examples spell them. The
	// credentials are the proxy's; custtype is P, a customer's own (B is
	// a partner firm's, which needs keys this proxy does not hold).
	set := func(k, v string) { up.Header[k] = []string{v} }
	set("authorization", "Bearer "+k.token)
	set("appkey", k.appKey)
	set("appsecret", k.appSecret)
	set("custtype", "P")
	if tr != "" {
		set("tr_id", tr)
	}
	for _, h := range []string{"tr_cont", "hashkey", "gt_uid", "seq_no", "mac_address", "phone_number", "ip_addr"} {
		if v := r.Header.Get(h); v != "" {
			set(h, v)
		}
	}
	resp, err := in.transport.RoundTrip(up)
	if err != nil {
		return nil, nil, err
	}
	if resp.ContentLength > inspect {
		return resp, nil, nil
	}
	held, err := io.ReadAll(io.LimitReader(resp.Body, inspect+1))
	if err != nil {
		resp.Body.Close()
		return nil, nil, err
	}
	if len(held) > inspect {
		// Bigger than any refusal: stream the rest behind what was read.
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(held), resp.Body), resp.Body}
		return resp, nil, nil
	}
	return resp, held, nil
}

// answerToken is KIS's /oauth2/tokenP, answered here: the workspace token
// is the access token, since it already names the env. KIS is not asked,
// so a script that logs in every run costs no KakaoTalk message.
func (in *instance) answerToken(w http.ResponseWriter, r *http.Request, v proxy.View) {
	var req struct {
		AppKey string `json:"appkey"`
	}
	json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&req)
	if ResolveEnv(v.Tokens, v.Exposure.Envs, req.AppKey) == "" {
		in.refuse(w, r, 403, "PSPS", wrongToken, 0)
		return
	}
	// A day, as KIS's are; the token itself never expires before the
	// exposure does.
	exp := in.now().Add(24 * time.Hour)
	b, _ := json.Marshal(map[string]any{
		"access_token": req.AppKey, "token_type": "Bearer", "expires_in": 86400,
		"access_token_token_expired": expiry(exp),
	})
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Write(b)
}

// answerRevoke is /oauth2/revokeP, answered here: the daemon's token is
// shared by every isolation the env is exposed to, and revoking it would
// cost another KakaoTalk message.
func (in *instance) answerRevoke(w http.ResponseWriter, r *http.Request, v proxy.View) {
	var req struct {
		AppKey string `json:"appkey"`
	}
	json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&req)
	if ResolveEnv(v.Tokens, v.Exposure.Envs, req.AppKey) == "" {
		in.refuse(w, r, 403, "PSPS", wrongToken, 0)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	io.WriteString(w, `{"code":200,"message":"psps keeps KIS's access token; nothing was revoked"}`+"\n")
}

func msgCode(held []byte) string {
	var a struct {
		RT  string `json:"rt_cd"`
		Msg string `json:"msg_cd"`
	}
	if held == nil || json.Unmarshal(held, &a) != nil || a.Msg == "" {
		return ""
	}
	return fmt.Sprintf(" rt_cd=%s msg_cd=%s", a.RT, a.Msg)
}

// mask keeps an account number out of the log but recognisable to its
// owner: 1234****-01.
func mask(account string) string {
	if len(account) != 11 {
		return "?"
	}
	return account[:4] + "****" + account[8:]
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}

func without(l []string, s string) []string {
	var out []string
	for _, x := range l {
		if x != s {
			out = append(out, x)
		}
	}
	return out
}

// Refusals: a wrong workspace token, before anything is read; and, with
// the default env's own token, an account no env lists, refused before a
// credential is read whatever the env opens.
func (Service) Refusals(v proxy.View) []proxy.Refusal {
	out := []proxy.Refusal{{What: "a wrong workspace token", Port: Port, Method: "GET",
		Path:   "/uapi/domestic-stock/v1/quotations/inquire-price?FID_COND_MRKT_DIV_CODE=J&FID_INPUT_ISCD=005930",
		Header: map[string]string{"appkey": proxy.WrongToken, "tr_id": "FHKST01010100"}, Status: 403, Want: "per-environment workspace token"}}
	def := v.Exposure.Default
	tok := v.Tokens[def]
	envs, err := decodeEnvs(v)
	if err != nil || tok == "" {
		return out
	}
	e, ok := envs[def]
	if !ok {
		return out
	}
	tr := "TTTC8434R"
	if e.mode() == Paper {
		tr = "VTTC8434R"
	}
	req := Request{Method: "GET", Path: "/uapi/domestic-stock/v1/trading/inquire-balance", TRID: tr,
		Query: "CANO=00000000&ACNT_PRDT_CD=01&AFHR_FLPR_YN=N&OFL_YN=&INQR_DVSN=02&UNPR_DVSN=01&FUND_STTL_ICLD_YN=N&FNCG_AMT_AUTO_RDPT_YN=N&PRCS_DVSN=00&CTX_AREA_FK100=&CTX_AREA_NK100="}
	_, err = Decide(def, e, req)
	d, refused := err.(*Denied)
	if !refused {
		return out
	}
	// Up to the first character JSON escapes, which the answer carries
	// escaped.
	want := firstLine(d.Reason)
	if i := strings.IndexAny(want, "\"\\"); i > 0 {
		want = want[:i]
	}
	return append(out, proxy.Refusal{What: "an account the env does not list", Port: Port, Method: "GET",
		Path: req.Path + "?" + req.Query, Header: map[string]string{"appkey": tok, "tr_id": tr},
		Status: d.Status, Want: want})
}

// Check asks KIS, from the Mac, now: an access token (issued only if the
// stored one will not do, which costs a KakaoTalk message), a quote if
// quotes open, and a balance read of every account, so an account the app
// key does not open is found at the terminal. Nothing is ordered.
func (s Service) Check(ctx context.Context, name string, cfg json.RawMessage, c *creds.Store) (string, error) {
	var e Env
	if err := json.Unmarshal(cfg, &e); err != nil {
		return "", err
	}
	mode := e.mode()
	is := s.issuer()
	k, issued, err := is.Token(ctx, c, name, mode, "")
	if err != nil {
		return "", err
	}
	var out strings.Builder
	fmt.Fprintf(&out, "server     %s (%s)\n", Hosts[mode], mode)
	fmt.Fprintf(&out, "rate       %g calls a second\n", e.rate())
	if issued {
		fmt.Fprintf(&out, "token      issued now, until %s KST (KIS sends a KakaoTalk message for each)\n", expiry(k.expires))
	} else {
		fmt.Fprintf(&out, "token      stored, until %s KST\n", expiry(k.expires))
	}
	rt := s.transport()
	get := func(path, tr, query string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, "GET", Hosts[mode]+path+"?"+query, nil)
		if err != nil {
			return "", err
		}
		for h, v := range map[string]string{"authorization": "Bearer " + k.token, "appkey": k.appKey, "appsecret": k.appSecret, "tr_id": tr, "custtype": "P"} {
			req.Header[h] = []string{v}
		}
		req.Header.Set("Content-Type", "application/json; charset=UTF-8")
		resp, err := rt.RoundTrip(req)
		if err != nil {
			return "", fmt.Errorf("could not reach KIS: %w", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, inspect))
		var a struct {
			RT  string `json:"rt_cd"`
			Msg string `json:"msg1"`
			Cd  string `json:"msg_cd"`
		}
		json.Unmarshal(raw, &a)
		if resp.StatusCode != 200 || a.RT != "0" {
			return "", fmt.Errorf("KIS answered %d: %s (%s)", resp.StatusCode, strings.TrimSpace(a.Msg), a.Cd)
		}
		return strings.TrimSpace(a.Msg), nil
	}
	failed := 0
	if contains(e.Families, Quote) && contains(e.Markets, "domestic-stock") {
		if _, err := get("/uapi/domestic-stock/v1/quotations/inquire-price", "FHKST01010100", "FID_COND_MRKT_DIV_CODE=J&FID_INPUT_ISCD=005930"); err != nil {
			fmt.Fprintf(&out, "quote      %v\n", err)
			failed++
		} else {
			fmt.Fprintf(&out, "quote      005930 answered\n")
		}
	}
	for _, a := range e.AccountNames() {
		p := accountProbe(a, mode, s.now())
		if p.path == "" {
			fmt.Fprintf(&out, "%s  not probed (product code %s has no balance read psps knows)\n", a, a[9:])
			continue
		}
		if msg, err := get(p.path, p.tr, p.query); err != nil {
			fmt.Fprintf(&out, "%s  %v\n", a, err)
			failed++
		} else {
			fmt.Fprintf(&out, "%s  opens (%s: %s)\n", a, p.what, msg)
		}
	}
	if len(e.Accounts) == 0 {
		out.WriteString("(no accounts listed)\n")
	}
	if failed > 0 {
		return out.String(), fmt.Errorf("%d check(s) failed with the keys in [kis %s]", failed, name)
	}
	return out.String(), nil
}

type probe struct{ path, tr, query, what string }

// accountProbe is one balance read for an account, by its product code:
// 01 종합, 03 국내선물옵션, 08 해외선물옵션, 22/29 연금.
func accountProbe(account, mode string, now time.Time) probe {
	cano, prdt := account[:8], account[9:]
	acct := url.Values{"CANO": {cano}, "ACNT_PRDT_CD": {prdt}}
	paper := mode == Paper
	pick := func(real, papr string) string {
		if paper {
			return papr
		}
		return real
	}
	q := func(extra map[string]string) string {
		v := url.Values{}
		for k, x := range acct {
			v[k] = x
		}
		for k, x := range extra {
			v.Set(k, x)
		}
		return v.Encode()
	}
	switch prdt {
	case "01":
		return probe{"/uapi/domestic-stock/v1/trading/inquire-balance", pick("TTTC8434R", "VTTC8434R"),
			q(map[string]string{"AFHR_FLPR_YN": "N", "OFL_YN": "", "INQR_DVSN": "02", "UNPR_DVSN": "01", "FUND_STTL_ICLD_YN": "N",
				"FNCG_AMT_AUTO_RDPT_YN": "N", "PRCS_DVSN": "00", "CTX_AREA_FK100": "", "CTX_AREA_NK100": ""}), "주식잔고조회"}
	case "03":
		return probe{"/uapi/domestic-futureoption/v1/trading/inquire-balance", pick("CTFO6118R", "VTFO6118R"),
			q(map[string]string{"MGNA_DVSN": "01", "EXCC_STAT_CD": "1", "CTX_AREA_FK200": "", "CTX_AREA_NK200": ""}), "선물옵션 잔고현황"}
	case "08":
		if paper {
			return probe{}
		}
		return probe{"/uapi/overseas-futureoption/v1/trading/inquire-deposit", "OTFM1411R",
			q(map[string]string{"CRCY_CD": "TUS", "INQR_DT": now.In(kst).Format("20060102")}), "해외선물옵션 예수금현황"}
	case "29":
		if paper {
			return probe{}
		}
		return probe{"/uapi/domestic-stock/v1/trading/pension/inquire-balance", "TTTC2208R",
			q(map[string]string{"ACCA_DVSN_CD": "00", "INQR_DVSN": "00", "CTX_AREA_FK100": "", "CTX_AREA_NK100": ""}), "퇴직연금 잔고조회"}
	}
	return probe{}
}
