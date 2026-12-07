package kisproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hongzio/psps/internal/creds"
	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/store"
)

// What actually leaves the Mac, on live sockets: the workspace token is
// swapped for the real app key, secret and access token and never
// forwarded, refusals happen before KIS is dialled, and the access token
// is issued only when the stored one will not do.

type sent struct {
	URL    string
	Method string
	Header http.Header // as the proxy keyed it, lower case included
	Body   string
}

// fakeKIS answers as KIS does, in process: /oauth2/tokenP issues
// REAL-TOKEN-<n>, a token on reject is refused EGW00123, and any other
// path answers rt_cd 0 or what answer returns.
type fakeKIS struct {
	t      *testing.T
	appKey string

	mu      sync.Mutex
	reqs    []sent
	issued  int
	reject  map[string]bool
	answer  func(path string) (int, string)
	onIssue func()
}

func (f *fakeKIS) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	f.mu.Lock()
	f.reqs = append(f.reqs, sent{URL: r.URL.String(), Method: r.Method, Header: r.Header.Clone(), Body: string(body)})
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json; charset=UTF-8")
	switch {
	case r.URL.Path == "/oauth2/tokenP":
		var req map[string]string
		json.Unmarshal(body, &req)
		if req["appkey"] != f.appKey || req["appsecret"] != "REAL-SECRET" {
			rec.WriteHeader(403)
			io.WriteString(rec, `{"error_description":"유효하지 않은 AppKey입니다.","error_code":"EGW00103"}`)
			break
		}
		f.issued++
		fmt.Fprintf(rec, `{"access_token":"REAL-TOKEN-%d","token_type":"Bearer","expires_in":86400,"access_token_token_expired":"2026-12-08 12:00:00"}`, f.issued)
		if f.onIssue != nil {
			f.mu.Unlock()
			f.onIssue()
			f.mu.Lock()
		}
	case f.reject[strings.TrimPrefix(strings.Join(r.Header["authorization"], ""), "Bearer ")]:
		rec.WriteHeader(500)
		io.WriteString(rec, `{"rt_cd":"1","msg_cd":"EGW00123","msg1":"기간이 만료된 token 입니다."}`)
	case f.answer != nil:
		status, b := f.answer(r.URL.Path)
		rec.WriteHeader(status)
		io.WriteString(rec, b)
	default:
		rec.Header().Set("tr_cont", "M")
		io.WriteString(rec, `{"rt_cd":"0","msg_cd":"MCA00000","msg1":"정상처리 되었습니다.","output":{}}`)
	}
	f.mu.Unlock()
	return rec.Result(), nil
}

func (f *fakeKIS) all() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sent(nil), f.reqs...)
}

func (f *fakeKIS) paths() string {
	var p []string
	for _, s := range f.all() {
		p = append(p, strings.SplitN(strings.SplitN(s.URL, "://", 2)[1], "/", 2)[1])
	}
	return strings.Join(p, " ")
}

const wsToken = "WORKSPACE-TOKEN"

type harness struct {
	t     *testing.T
	kis   *fakeKIS
	creds *creds.Store
	svc   Service
	base  string
	log   *bytes.Buffer

	mu    sync.Mutex
	view  proxy.View
	clock time.Time
}

func newHarness(t *testing.T, e Env) *harness {
	t.Helper()
	h := &harness{t: t, log: &bytes.Buffer{}, clock: time.Date(2026, 12, 7, 9, 0, 0, 0, kst)}
	// Rate buckets are per app key for the process's life: each test has
	// its own key.
	h.kis = &fakeKIS{t: t, appKey: "REAL-APP-" + t.Name(), reject: map[string]bool{}}
	h.creds = creds.TestStore(t.TempDir() + "/credentials")
	if err := h.creds.Write("kis", "prod", map[string]string{"appkey": h.kis.appKey, "appsecret": "REAL-SECRET"}); err != nil {
		t.Fatal(err)
	}
	h.view = proxy.View{Isolation: "work", Enabled: true, Envs: map[string]json.RawMessage{}, Tokens: map[string]string{}}
	h.view.Exposure = store.Exposure{IsolationID: "work", Service: "kis", Default: "prod"}
	h.setEnv("prod", e, wsToken)
	h.svc = Service{Transport: h.kis, Now: h.now}
	h.base = h.start()
	return h
}

// start runs one more instance on the same configuration and credentials:
// another isolation, or the daemon after a restart.
func (h *harness) start() string {
	var mu sync.Mutex
	logger := log.New(writerFunc(func(b []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return h.log.Write(b)
	}), "", 0)
	in := h.svc.New(proxy.Host{Name: func() string { return "work" }, View: h.getView, Creds: h.creds, Log: logger})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { l.Close() })
	go in.Serve(Port, l)
	return "http://" + l.Addr().String()
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

func (h *harness) now() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.clock
}

func (h *harness) advance(d time.Duration) {
	h.mu.Lock()
	h.clock = h.clock.Add(d)
	h.mu.Unlock()
}

func (h *harness) setEnv(name string, e Env, tok string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	b, _ := json.Marshal(e)
	h.view.Envs[name] = b
	if !contains(h.view.Exposure.Envs, name) {
		h.view.Exposure.Envs = append(h.view.Exposure.Envs, name)
	}
	h.view.Tokens[name] = tok
}

func (h *harness) getView() (proxy.View, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	v := h.view
	v.Envs = map[string]json.RawMessage{}
	for k, x := range h.view.Envs {
		v.Envs[k] = x
	}
	return v, nil
}

type answer struct {
	Status int
	Header http.Header
	Body   string
	KIS    struct {
		RT   string `json:"rt_cd"`
		Code string `json:"msg_cd"`
		Msg  string `json:"msg1"`
	}
}

func (h *harness) do(base, method, target string, header map[string]string, body string) answer {
	h.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, base+target, rd)
	if err != nil {
		h.t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	a := answer{Status: resp.StatusCode, Header: resp.Header, Body: string(b)}
	json.Unmarshal(b, &a.KIS)
	return a
}

func (h *harness) price(base string) answer {
	return h.do(base, "GET", pricePath+"?FID_COND_MRKT_DIV_CODE=J&FID_INPUT_ISCD=005930",
		map[string]string{"appkey": wsToken, "tr_id": "FHKST01010100"}, "")
}

func (h *harness) stored(field string) string {
	f, err := h.creds.Read("kis", "prod")
	if err != nil {
		h.t.Fatal(err)
	}
	return f[field]
}

func TestAQuoteGoesOutWithTheRealKeysOnly(t *testing.T) {
	h := newHarness(t, openEnv())
	a := h.do(h.base, "GET", pricePath+"?FID_COND_MRKT_DIV_CODE=J&FID_INPUT_ISCD=005930",
		map[string]string{"appkey": wsToken, "appsecret": wsToken, "tr_id": "FHKST01010100", "custtype": "B",
			"Cookie": "psps=1", "personalseckey": "x"}, "")
	if a.Status != 200 || a.KIS.RT != "0" || a.Header.Get("tr_cont") != "M" {
		t.Fatalf("answer %d %s %v", a.Status, a.Body, a.Header)
	}
	if got := h.kis.paths(); got != "oauth2/tokenP uapi/domestic-stock/v1/quotations/inquire-price?FID_COND_MRKT_DIV_CODE=J&FID_INPUT_ISCD=005930" {
		t.Fatalf("KIS saw %s", got)
	}
	all := h.kis.all()
	if !strings.HasPrefix(all[1].URL, "https://openapi.koreainvestment.com:9443/") {
		t.Errorf("sent to %s", all[1].URL)
	}
	q := all[1].Header
	for k, want := range map[string]string{"authorization": "Bearer REAL-TOKEN-1", "appkey": h.kis.appKey, "appsecret": "REAL-SECRET", "tr_id": "FHKST01010100", "custtype": "P"} {
		// Spelled as KIS's examples spell them.
		if got := q[k]; len(got) != 1 || got[0] != want {
			t.Errorf("header %s = %v, want %s", k, got, want)
		}
	}
	for _, k := range []string{"Cookie", "Personalseckey"} {
		if q.Get(k) != "" {
			t.Errorf("%s was forwarded", k)
		}
	}
	for _, s := range all {
		if strings.Contains(fmt.Sprint(s.Header)+s.URL+s.Body, wsToken) {
			t.Errorf("the workspace token left the Mac: %+v", s)
		}
	}
}

func TestTheTokenIsKeptAcrossRequestsAndRestarts(t *testing.T) {
	h := newHarness(t, openEnv())
	h.price(h.base)
	h.price(h.base)
	if h.kis.issued != 1 {
		t.Fatalf("issued %d tokens for two requests", h.kis.issued)
	}
	if h.stored("access_token") != "REAL-TOKEN-1" || h.stored("expires_at") != strconv.FormatInt(h.now().Add(24*time.Hour).Unix(), 10) {
		t.Errorf("stored %q until %q", h.stored("access_token"), h.stored("expires_at"))
	}
	// Another isolation, or the daemon after a restart.
	other := h.start()
	if a := h.price(other); a.Status != 200 {
		t.Fatalf("%d %s", a.Status, a.Body)
	}
	if h.kis.issued != 1 {
		t.Errorf("a new instance issued another token")
	}
	// Close to its end it is replaced first.
	h.advance(24*time.Hour - refreshMargin + time.Minute)
	h.price(h.base)
	if h.kis.issued != 2 || h.stored("access_token") != "REAL-TOKEN-2" {
		t.Errorf("issued %d, stored %s", h.kis.issued, h.stored("access_token"))
	}
}

func TestTheIsolationsOwnLoginNeverReachesKIS(t *testing.T) {
	h := newHarness(t, openEnv())
	a := h.do(h.base, "POST", "/oauth2/tokenP", map[string]string{"Content-Type": "application/json"},
		`{"grant_type":"client_credentials","appkey":"`+wsToken+`","appsecret":"`+wsToken+`"}`)
	var tok struct {
		Token   string `json:"access_token"`
		Expired string `json:"access_token_token_expired"`
	}
	json.Unmarshal([]byte(a.Body), &tok)
	if a.Status != 200 || tok.Token != wsToken || tok.Expired != "2026-12-08 09:00:00" {
		t.Fatalf("tokenP %d %s", a.Status, a.Body)
	}
	if a := h.do(h.base, "POST", "/oauth2/tokenP", nil, `{"appkey":"nope"}`); a.Status != 403 {
		t.Errorf("a wrong app key got a token: %d", a.Status)
	}
	if a := h.do(h.base, "POST", "/oauth2/revokeP", nil, `{"appkey":"`+wsToken+`","token":"`+wsToken+`"}`); a.Status != 200 {
		t.Errorf("revokeP %d", a.Status)
	}
	if a := h.do(h.base, "POST", "/oauth2/Approval", nil, `{}`); a.Status != 501 || !strings.Contains(a.KIS.Msg, "WebSocket") {
		t.Errorf("Approval %d %s", a.Status, a.Body)
	}
	if got := h.kis.paths(); got != "" {
		t.Errorf("KIS saw %s", got)
	}
	// The token it handed out works as a bearer, the way the examples send it.
	a = h.do(h.base, "GET", pricePath, map[string]string{"authorization": "Bearer " + wsToken, "tr_id": "FHKST01010100"}, "")
	if a.Status != 200 {
		t.Errorf("bearer: %d %s", a.Status, a.Body)
	}
	a = h.do(h.base, "GET", pricePath, map[string]string{"authorization": "Bearer " + wsToken, "appkey": "OTHER", "tr_id": "FHKST01010100"}, "")
	if a.Status != 403 || !strings.Contains(a.KIS.Msg, "different workspace tokens") {
		t.Errorf("two tokens: %d %s", a.Status, a.Body)
	}
}

func TestRefusalsHappenBeforeKISIsAsked(t *testing.T) {
	e := openEnv()
	e.Families = []string{Quote, Account}
	h := newHarness(t, e)
	for _, c := range []struct {
		what, method, target string
		header               map[string]string
		body                 string
		status               int
		want                 string
	}{
		{"a wrong token", "GET", pricePath, map[string]string{"appkey": "nope", "tr_id": "FHKST01010100"}, "", 403, "per-environment workspace token"},
		{"no token", "GET", pricePath, map[string]string{"tr_id": "FHKST01010100"}, "", 403, "per-environment workspace token"},
		{"an order", "POST", orderPath, map[string]string{"appkey": wsToken, "tr_id": "TTTC0012U"}, `{"CANO":"12345678","ACNT_PRDT_CD":"01"}`, 403, "--allow-api order"},
		{"an unlisted account", "GET", balancePath + "?CANO=11112222&ACNT_PRDT_CD=01", map[string]string{"appkey": wsToken, "tr_id": "TTTC8434R"}, "", 403, "not on environment"},
		{"a path outside the table", "GET", "/uapi/domestic-stock/v1/trading/withdraw", map[string]string{"appkey": wsToken, "tr_id": "TTTC0000R"}, "", 404, "not in psps's table"},
		{"no tr_id", "GET", pricePath, map[string]string{"appkey": wsToken}, "", 400, "no tr_id"},
		{"the hash key without orders", "POST", "/uapi/hashkey", map[string]string{"appkey": wsToken}, `{}`, 403, "does not open"},
	} {
		a := h.do(h.base, c.method, c.target, c.header, c.body)
		if a.Status != c.status || a.KIS.RT != "1" || a.KIS.Code != "PSPS" || !strings.Contains(a.KIS.Msg, c.want) {
			t.Errorf("%s: %d %s", c.what, a.Status, a.Body)
		}
	}
	req, _ := http.NewRequest("GET", h.base+pricePath, nil)
	req.Header.Set("appkey", wsToken)
	req.Header.Add("tr_id", "FHKST01010100")
	req.Header.Add("tr_id", "TTTC0012U")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 400 {
		t.Errorf("two tr_ids: %v %v", resp, err)
	}
	if got := h.kis.paths(); got != "" {
		t.Errorf("KIS saw %s", got)
	}
	if !strings.Contains(h.log.String(), "DENY") {
		t.Errorf("refusals are not logged")
	}
}

func TestAnOrderGoesOutAsSent(t *testing.T) {
	h := newHarness(t, openEnv())
	body := `{"CANO":"12345678","ACNT_PRDT_CD":"01","PDNO":"005930","ORD_DVSN":"00","ORD_QTY":"1","ORD_UNPR":"70000","EXCG_ID_DVSN_CD":"KRX"}`
	a := h.do(h.base, "POST", orderPath, map[string]string{"appkey": wsToken, "tr_id": "TTTC0012U", "hashkey": "H", "Content-Type": "application/json; charset=utf-8"}, body)
	if a.Status != 200 {
		t.Fatalf("%d %s", a.Status, a.Body)
	}
	all := h.kis.all()
	o := all[len(all)-1]
	if o.Method != "POST" || o.Body != body || o.Header["tr_id"][0] != "TTTC0012U" || o.Header["hashkey"][0] != "H" {
		t.Errorf("sent %+v", o)
	}
	logged := h.log.String()
	if !strings.Contains(logged, "ORDER tr_id=TTTC0012U env=prod acct=1234****-01] -> 200 rt_cd=0 msg_cd=MCA00000") || strings.Contains(logged, "12345678") {
		t.Errorf("log: %s", logged)
	}
	// The hash key opens with orders.
	if a := h.do(h.base, "POST", "/uapi/hashkey", map[string]string{"appkey": wsToken}, body); a.Status != 200 {
		t.Errorf("hashkey %d %s", a.Status, a.Body)
	}
}

// A token KIS refuses is replaced once and the request sent again; nothing
// ran the first time. A second refusal is the answer, not a loop.
func TestARejectedTokenIsReplacedOnce(t *testing.T) {
	h := newHarness(t, openEnv())
	exp := strconv.FormatInt(h.now().Add(12*time.Hour).Unix(), 10)
	h.creds.Write("kis", "prod", map[string]string{"appkey": h.kis.appKey, "appsecret": "REAL-SECRET", "access_token": "OLD", "expires_at": exp})
	h.kis.reject["OLD"] = true
	if a := h.price(h.base); a.Status != 200 || a.KIS.RT != "0" {
		t.Fatalf("%d %s", a.Status, a.Body)
	}
	if got := h.kis.paths(); strings.Count(got, "inquire-price") != 2 || h.kis.issued != 1 || h.stored("access_token") != "REAL-TOKEN-1" {
		t.Errorf("KIS saw %s; stored %s", got, h.stored("access_token"))
	}
	// KIS issues one a minute: a refusal right after an issue is answered,
	// not issued for again.
	h.kis.reject["REAL-TOKEN-1"] = true
	a := h.price(h.base)
	if a.Status != 503 || !strings.Contains(a.KIS.Msg, "one access token a minute") {
		t.Errorf("%d %s", a.Status, a.Body)
	}
	h.advance(issueGap)
	h.kis.reject["REAL-TOKEN-2"] = true
	a = h.price(h.base)
	if a.Status != 500 || a.KIS.Code != "EGW00123" || h.kis.issued != 2 {
		t.Errorf("a second rejection: %d %s, issued %d", a.Status, a.Body, h.kis.issued)
	}
}

// A secret replaced while KIS was issuing is not overwritten with the old
// key and a token for it.
func TestATokenForAReplacedSecretIsNotStored(t *testing.T) {
	h := newHarness(t, openEnv())
	h.kis.onIssue = func() {
		h.creds.Write("kis", "prod", map[string]string{"appkey": "NEW-APP", "appsecret": "NEW-SECRET"})
	}
	a := h.price(h.base)
	if a.Status != 503 || !strings.Contains(a.KIS.Msg, "changed while") {
		t.Errorf("%d %s", a.Status, a.Body)
	}
	if h.stored("appkey") != "NEW-APP" || h.stored("access_token") != "" {
		t.Errorf("stored %s %s", h.stored("appkey"), h.stored("access_token"))
	}
}

// The rate is KIS's per app key, so every isolation spends the same one,
// and the refusal is KIS's own code for it.
func TestTheRateIsPerAppKey(t *testing.T) {
	e := openEnv()
	e.Mode = Paper
	h := newHarness(t, e)
	other := h.start()
	for i, base := range []string{h.base, other} {
		if a := h.price(base); a.Status != 200 {
			t.Fatalf("call %d: %d %s", i, a.Status, a.Body)
		}
	}
	a := h.price(other)
	if a.Status != 429 || a.KIS.Code != "EGW00201" || a.Header.Get("Retry-After") == "" {
		t.Errorf("third call in a second on paper: %d %s", a.Status, a.Body)
	}
	if !strings.HasPrefix(h.kis.all()[1].URL, "https://openapivts.koreainvestment.com:29443/") {
		t.Errorf("paper went to %s", h.kis.all()[1].URL)
	}
}

// An env's own rate is the key's, set below the default for a key KIS
// holds lower; an edit takes effect on the next request.
func TestAnEnvSetsItsOwnRate(t *testing.T) {
	e := openEnv()
	e.Rate = 1
	h := newHarness(t, e)
	if a := h.price(h.base); a.Status != 200 {
		t.Fatalf("%d %s", a.Status, a.Body)
	}
	a := h.price(h.base)
	if a.Status != 429 || a.KIS.Code != "EGW00201" || !strings.Contains(a.KIS.Msg, "(1 calls a second") {
		t.Errorf("second call at 1 a second: %d %s", a.Status, a.Body)
	}
	// Raised, it fills at the new rate from what was left, not at once.
	e.Rate = 0
	h.setEnv("prod", e, wsToken)
	h.price(h.base)
	time.Sleep(1100 * time.Millisecond)
	for i := 0; i < 3; i++ {
		if a := h.price(h.base); a.Status != 200 {
			t.Errorf("at the default, call %d: %d %s", i, a.Status, a.Body)
		}
	}
}

func TestALargeAnswerStreamsWhole(t *testing.T) {
	h := newHarness(t, openEnv())
	big := `{"rt_cd":"0","output":"` + strings.Repeat("x", 3<<20) + `"}`
	h.kis.answer = func(string) (int, string) { return 200, big }
	a := h.price(h.base)
	if a.Status != 200 || a.Body != big {
		t.Errorf("%d, %d bytes of %d", a.Status, len(a.Body), len(big))
	}
}

// What `psps iso verify` sends is refused the way it expects.
func TestRefusalsAreWhatTheProxyAnswers(t *testing.T) {
	for _, e := range []Env{openEnv(), {Mode: Paper, Markets: []string{"overseas-stock"}, Families: []string{Quote}}} {
		h := newHarness(t, e)
		v, _ := h.getView()
		rs := Service{}.Refusals(v)
		if len(rs) != 2 {
			t.Fatalf("%d refusals", len(rs))
		}
		for _, r := range rs {
			a := h.do(h.base, r.Method, r.Path, r.Header, r.Body)
			if a.Status != r.Status || !strings.Contains(a.Body, r.Want) {
				t.Errorf("%s: %d %s, want %d %q", r.What, a.Status, a.Body, r.Status, r.Want)
			}
		}
		if got := h.kis.paths(); got != "" {
			t.Errorf("KIS saw %s", got)
		}
	}
}

func TestWorkspace(t *testing.T) {
	h := newHarness(t, openEnv())
	h.setEnv("paper", Env{Mode: Paper, Markets: Markets, Families: []string{Quote}}, "PAPER-TOKEN")
	v, _ := h.getView()
	ws, err := Service{}.Workspace(v)
	if err != nil {
		t.Fatal(err)
	}
	env := strings.Join(ws.Env, "\n")
	for _, want := range []string{"KIS_BASE_URL=http://127.0.0.1:3031", "KIS_APP_KEY=" + wsToken, "KIS_APP_SECRET=" + wsToken,
		"KIS_MODE=real", "KIS_ACCOUNT=12345678-01", "KIS_APP_KEY_PAPER=PAPER-TOKEN", "KIS_MODE_PAPER=paper", "KIS_APP_KEY_PROD=" + wsToken} {
		if !strings.Contains(env+"\n", want+"\n") {
			t.Errorf("missing %s in\n%s", want, env)
		}
	}
	if len(ws.Files) != 4 {
		t.Fatalf("%d files", len(ws.Files))
	}
	skill := ws.Files[0].Content
	var apis []string
	for _, f := range ws.Files {
		if strings.HasSuffix(f.Path, "/psps-kis/apis.md") {
			apis = append(apis, f.Content)
		}
	}
	if len(apis) != 2 || apis[0] != apis[1] {
		t.Fatalf("apis.md beside each SKILL.md: %d", len(apis))
	}
	for _, a := range table {
		if !strings.Contains(apis[0], "- "+a.Method+" "+a.Path+" — ") {
			t.Errorf("apis.md lacks %s", a.Path)
		}
	}
	if !strings.Contains(apis[0], "### order — 주문·정정·취소·예약\n\n- POST /uapi/domestic-bond/v1/trading/buy") ||
		!strings.Contains(apis[0], "- POST /uapi/domestic-bond/v1/trading/order-rvsecncl — 주문/계좌: 장내채권 정정취소주문\n  tr_id: TTTC0953U\n  params: CANO, ACNT_PRDT_CD, PDNO, ORGN_ODNO,") ||
		!strings.Contains(apis[0], "  example: domestic_bond/order_rvsecncl\n") {
		t.Errorf("apis.md's bond orders:\n%s", apis[0][strings.Index(apis[0], "## domestic-bond"):])
	}
	if !strings.Contains(skill, "apis.md, in this skill's folder, lists every") {
		t.Error("SKILL.md does not point at apis.md")
	}
	for _, want := range []string{"`prod` (default) — real (live market)", "12345678-01 (reads and orders), 87654321-01 (reads); rate: 18 calls a second",
		"`paper` — paper (모의투자); markets: " + strings.Join(Markets, ", ") + "; opens: quote; accounts: none; rate: 2 calls a second"} {
		if !strings.Contains(skill, want) {
			t.Errorf("skill lacks %q", want)
		}
	}
	if strings.Contains(env+skill, h.kis.appKey) || strings.Contains(env+skill, "REAL-SECRET") {
		t.Error("a real key reached the workspace")
	}
}

func TestCheck(t *testing.T) {
	h := newHarness(t, openEnv())
	cfg, _ := json.Marshal(Env{Mode: Real, Markets: Markets, Families: []string{Quote, Account}, Accounts: []string{"12345678-01", "12345678-03", "12345678-21"}})
	out, err := h.svc.Check(context.Background(), "prod", cfg, h.creds)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"rate       18 calls a second", "token      issued now", "quote      005930 answered", "12345678-01  opens (주식잔고조회", "12345678-03  opens (선물옵션 잔고현황", "12345678-21  not probed"} {
		if !strings.Contains(out, want) {
			t.Errorf("check lacks %q:\n%s", want, out)
		}
	}
	for _, s := range h.kis.all() {
		if s.Method != "GET" && !strings.HasSuffix(s.URL, "/oauth2/tokenP") {
			t.Errorf("check sent %s %s", s.Method, s.URL)
		}
	}
	// An account the key does not open is a failed check, with KIS's words.
	h.kis.answer = func(path string) (int, string) {
		if strings.Contains(path, "trading") {
			return 200, `{"rt_cd":"1","msg_cd":"OPSQ2000","msg1":"ERROR : INPUT INVALID_CHECK_ACNO"}`
		}
		return 200, `{"rt_cd":"0","msg1":"ok"}`
	}
	out, err = h.svc.Check(context.Background(), "prod", cfg, h.creds)
	if err == nil || !strings.Contains(out, "token      stored") || !strings.Contains(out, "INVALID_CHECK_ACNO (OPSQ2000)") {
		t.Errorf("%v\n%s", err, out)
	}
}
