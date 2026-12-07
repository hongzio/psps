package kisproxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// API is one REST endpoint of KIS's, as its official examples call it.
type API struct {
	Path   string
	Method string
	// TRs are every tr_id the example sends to Path, real and paper.
	TRs []string
	// Account is whether the example names an account (CANO).
	Account bool
	Title   string
	// Example is the official example that calls it (market/function
	// under examples_llm), and Params the parameters it sends: a GET's
	// query, a POST's JSON body. Both are for people and agents to read;
	// nothing decides on them.
	Example string
	Params  []string
}

// Families are what an env opens: quotes and the market's other public
// data; the account's own state (balances, fills, deposits, what may be
// bought); and orders, which change it. An order is always a POST under
// trading/, an account read a GET there, and everything else a quote:
// table_test.go holds the table to that.
const (
	Quote   = "quote"
	Account = "account"
	Order   = "order"
)

var Families = []string{Quote, Account, Order}

// Markets are KIS's product lines, each its own path under /uapi. ETFs,
// ETNs and ELWs are listed on KRX and count as domestic stock; overseas
// prices are the overseas stock market's quotes.
var Markets = []string{"domestic-stock", "overseas-stock", "domestic-futureoption", "overseas-futureoption", "domestic-bond"}

var marketOf = map[string]string{
	"domestic-stock":        "domestic-stock",
	"etfetn":                "domestic-stock",
	"elw":                   "domestic-stock",
	"overseas-stock":        "overseas-stock",
	"overseas-price":        "overseas-stock",
	"domestic-futureoption": "domestic-futureoption",
	"overseas-futureoption": "overseas-futureoption",
	"domestic-bond":         "domestic-bond",
}

// Modes: real is the live market; paper is KIS's 모의투자, with keys,
// accounts and a server of its own.
const (
	Real  = "real"
	Paper = "paper"
)

var Modes = []string{Real, Paper}

// Route is a table entry and what it is.
type Route struct {
	API
	Market string
	Family string
}

// Classify is what a table entry opens, from its path and method alone.
func Classify(a API) (Route, error) {
	parts := strings.Split(a.Path, "/")
	if len(parts) < 6 || parts[0] != "" || parts[1] != "uapi" || parts[3] != "v1" {
		return Route{}, fmt.Errorf("%s is not /uapi/<market>/v1/<group>/...", a.Path)
	}
	market, ok := marketOf[parts[2]]
	if !ok {
		return Route{}, fmt.Errorf("%s: no market for %q", a.Path, parts[2])
	}
	r := Route{API: a, Market: market, Family: Quote}
	switch {
	case a.Method == "POST":
		r.Family = Order
	case parts[4] == "trading":
		r.Family = Account
	}
	return r, nil
}

var routes = func() map[string]Route {
	m := map[string]Route{}
	for _, a := range table {
		r, err := Classify(a)
		if err != nil {
			// table_test.go fails first; an entry that cannot be
			// classified is not served.
			continue
		}
		m[a.Path] = r
	}
	return m
}()

// Lookup is the route for a raw path, compared byte for byte: an encoded
// or doubled slash is not the path it decodes to.
func Lookup(path string) (Route, bool) {
	r, ok := routes[path]
	return r, ok
}

// Env is one KIS environment: which server (real or paper), which markets
// and families open, and the accounts requests may name.
type Env struct {
	Mode     string   `json:"mode"`
	Markets  []string `json:"markets"`
	Families []string `json:"families"`
	// Accounts are CANO-ACNT_PRDT_CD, optionally narrowed: =account reads
	// the account but never orders on it.
	Accounts []string `json:"accounts"`
	// Rate is calls a second through the app key; 0 is the mode's default.
	Rate int `json:"rate,omitempty"`
}

func (e Env) mode() string {
	if e.Mode == "" {
		return Real
	}
	return e.Mode
}

func (e Env) rate() float64 {
	if e.Rate > 0 {
		return float64(e.Rate)
	}
	return Rates[e.mode()]
}

// AccountCaps are what an entry of Accounts may narrow itself to.
var AccountCaps = []string{Account, Order}

var accountName = regexp.MustCompile(`^([0-9]{8})-?([0-9]{2})$`)

// ParseAccount reads NNNNNNNN-NN[=CAPS] (the dash optional) into its
// canonical name and capabilities; a bare name has them all.
func ParseAccount(entry string) (string, map[string]bool, error) {
	name, suffix, sep := strings.Cut(strings.TrimSpace(entry), "=")
	m := accountName.FindStringSubmatch(strings.TrimSpace(name))
	if m == nil {
		return "", nil, fmt.Errorf("%q is not an account: the 8-digit account number and the 2-digit product code, 12345678-01", name)
	}
	name = m[1] + "-" + m[2]
	caps := map[string]bool{}
	if !sep {
		for _, c := range AccountCaps {
			caps[c] = true
		}
		return name, caps, nil
	}
	for _, c := range strings.Split(suffix, ",") {
		if c = strings.TrimSpace(c); c == "" {
			continue
		}
		if !contains(AccountCaps, c) {
			return "", nil, fmt.Errorf("%q: %q is not an account capability (have: %s)", entry, c, strings.Join(AccountCaps, ", "))
		}
		caps[c] = true
	}
	if len(caps) == 0 {
		return "", nil, fmt.Errorf("%q names no capability; drop the '=' for both", entry)
	}
	if caps[Order] && !caps[Account] {
		return "", nil, fmt.Errorf("%q orders on an account it cannot read; =account,order or the bare account", entry)
	}
	return name, caps, nil
}

// MergeAccounts is the canonical list: one entry per account, capabilities
// unioned, sorted.
func MergeAccounts(entries []string) ([]string, error) {
	merged := map[string]map[string]bool{}
	for _, e := range entries {
		name, caps, err := ParseAccount(e)
		if err != nil {
			return nil, err
		}
		if merged[name] == nil {
			merged[name] = map[string]bool{}
		}
		for c := range caps {
			merged[name][c] = true
		}
	}
	out := []string{}
	for name, caps := range merged {
		out = append(out, spellAccount(name, caps))
	}
	sort.Strings(out)
	return out, nil
}

func spellAccount(name string, caps map[string]bool) string {
	if len(caps) == len(AccountCaps) {
		return name
	}
	var l []string
	for _, c := range AccountCaps {
		if caps[c] {
			l = append(l, c)
		}
	}
	return name + "=" + strings.Join(l, ",")
}

// accountCaps is what env e lets a request do on account name, if it lists
// it.
func (e Env) accountCaps(name string) (map[string]bool, bool) {
	for _, entry := range e.Accounts {
		n, caps, err := ParseAccount(entry)
		if err == nil && n == name {
			return caps, true
		}
	}
	return nil, false
}

// AccountNames are the env's accounts without their capabilities.
func (e Env) AccountNames() []string {
	var out []string
	for _, entry := range e.Accounts {
		if n, _, err := ParseAccount(entry); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// Denied is a refusal with the HTTP status it is answered with.
type Denied struct {
	Status int
	Reason string
}

func (d *Denied) Error() string { return d.Reason }

func deny(status int, format string, a ...any) *Denied {
	return &Denied{Status: status, Reason: fmt.Sprintf(format, a...)}
}

// Request is what a decision is made on: the raw path and query as sent,
// the one tr_id header, and the body as read.
type Request struct {
	Method string
	Path   string
	Query  string
	TRID   string
	Body   []byte
}

// Decision is what an approved request is, for the log.
type Decision struct {
	Route
	// Account is the account it names, for an account read or an order.
	Account string
}

// Decide is env name's verdict on req, before a credential is read: the
// path must be in the table, the tr_id one the path takes, the market and
// family open, and an account it names on the list with the capability.
func Decide(name string, e Env, req Request) (Decision, error) {
	r, ok := Lookup(req.Path)
	if !ok {
		return Decision{}, deny(404, "kis: %s is not in psps's table of KIS's REST API (read from KIS's official examples, %s); a path outside it is not forwarded", req.Path, TableSource)
	}
	if req.Method != r.Method {
		return Decision{}, deny(405, "kis: %s takes %s, not %s", req.Path, r.Method, req.Method)
	}
	if req.TRID == "" {
		return Decision{}, deny(400, "kis: no tr_id header; %s takes %s", req.Path, strings.Join(r.TRs, ", "))
	}
	if !contains(r.TRs, req.TRID) {
		return Decision{}, deny(403, "kis: tr_id %s is not one %s takes (%s: %s)", req.TRID, req.Path, r.Title, strings.Join(r.TRs, ", "))
	}
	if err := modeMatches(name, e, r, req.TRID); err != nil {
		return Decision{}, err
	}
	if !contains(e.Markets, r.Market) {
		return Decision{}, deny(403, "kis: the %s market is not open in environment %q. Ask the operator to run:\n  psps env edit kis %s%s",
			r.Market, name, name, flags("allow-market", append(append([]string(nil), e.Markets...), r.Market)))
	}
	if !contains(e.Families, r.Family) {
		return Decision{}, deny(403, "kis: %s (%s) is %s, which environment %q does not open. Ask the operator to run:\n  psps env edit kis %s%s",
			req.Path, r.Title, familyWords[r.Family], name, name, flags("allow-api", append(append([]string(nil), e.Families...), r.Family)))
	}
	d := Decision{Route: r}
	if r.Family == Quote {
		if req.Method == "GET" && len(req.Body) > 0 {
			return Decision{}, deny(400, "kis: a GET with a body is not forwarded")
		}
		return d, nil
	}
	var cano, prdt string
	var err error
	if req.Method == "GET" {
		if len(req.Body) > 0 {
			return Decision{}, deny(400, "kis: a GET with a body is not forwarded")
		}
		cano, prdt, err = queryAccount(req.Query)
	} else {
		if req.Query != "" {
			return Decision{}, deny(400, "kis: %s takes its parameters in the JSON body; a query string on it is not forwarded", req.Path)
		}
		cano, prdt, err = bodyAccount(req.Body)
	}
	if err != nil {
		return Decision{}, err
	}
	d.Account = cano + "-" + prdt
	caps, ok := e.accountCaps(d.Account)
	if !ok {
		// What the fix opens is what was asked: a read, or orders too.
		add := d.Account + "=account"
		if r.Family == Order {
			add = d.Account
		}
		return Decision{}, deny(403, "kis: account %s is not on environment %q's account list (%s). Ask the operator to run:\n  psps env edit kis %s%s",
			d.Account, name, orNone(e.Accounts), name, flags("allow-account", append(append([]string(nil), e.Accounts...), add)))
	}
	if !caps[r.Family] {
		return Decision{}, deny(403, "kis: environment %q lets account %s be read, not ordered on; the operator drops its =account to open orders:\n  psps env edit kis %s%s",
			name, d.Account, name, flags("allow-account", widen(e.Accounts, d.Account)))
	}
	return d, nil
}

var familyWords = map[string]string{
	Quote:   "a quote",
	Account: "an account read",
	Order:   "an order",
}

// modeMatches refuses the other server's TR ID by name: paper's are real
// ones with V for their first letter, and an example that has both lists
// both.
func modeMatches(name string, e Env, r Route, tr string) error {
	if len(tr) < 2 {
		return nil
	}
	switch e.mode() {
	case Real:
		if tr[0] == 'V' {
			for _, p := range "TJC" {
				if real := string(p) + tr[1:]; contains(r.TRs, real) {
					return deny(403, "kis: %s is a paper (모의투자) TR ID and environment %q is real; real's is %s", tr, name, real)
				}
			}
		}
	case Paper:
		if strings.ContainsRune("TJC", rune(tr[0])) {
			if paper := "V" + tr[1:]; contains(r.TRs, paper) {
				return deny(403, "kis: %s is a real TR ID and environment %q is paper (모의투자); paper's is %s", tr, name, paper)
			}
		}
	}
	return nil
}

// queryAccount is the one account a query names. The decision is made on
// what KIS will read: keys and values decoded, each name once, spelled as
// KIS spells it.
func queryAccount(raw string) (cano, prdt string, err error) {
	if strings.Contains(raw, ";") {
		return "", "", deny(400, "kis: a query with ';' is not forwarded")
	}
	found := map[string][]string{}
	for _, pair := range strings.Split(raw, "&") {
		if pair == "" {
			continue
		}
		k, v, _ := strings.Cut(pair, "=")
		key, err1 := url.QueryUnescape(k)
		val, err2 := url.QueryUnescape(v)
		if err1 != nil || err2 != nil {
			return "", "", deny(400, "kis: the query does not decode")
		}
		if err := accountKey(key); err != nil {
			return "", "", err
		}
		found[key] = append(found[key], val)
	}
	return accountFrom(found)
}

// bodyAccount is the one account a JSON body names, at its top level,
// where KIS reads it. A key that is there twice, in any case, or an
// account key deeper down, is refused: what KIS makes of either is not
// written down.
func bodyAccount(body []byte) (cano, prdt string, err error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	bad := deny(400, "kis: the body is not one JSON object")
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return "", "", bad
	}
	found := map[string][]string{}
	seen := map[string]bool{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return "", "", bad
		}
		key, _ := t.(string)
		if seen[strings.ToUpper(key)] {
			return "", "", deny(400, "kis: the body has %q twice", key)
		}
		seen[strings.ToUpper(key)] = true
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return "", "", bad
		}
		if err := accountKey(key); err != nil {
			return "", "", err
		}
		if key == "CANO" || key == "ACNT_PRDT_CD" {
			var s string
			if json.Unmarshal(raw, &s) != nil {
				return "", "", deny(400, "kis: %s is not a string", key)
			}
			found[key] = append(found[key], s)
		} else if nestedAccountKey(raw) {
			return "", "", deny(400, "kis: an account key below the body's top level is not forwarded")
		}
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return "", "", bad
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", "", deny(400, "kis: the body has more after its JSON object")
	}
	return accountFrom(found)
}

func accountKey(key string) error {
	for _, k := range []string{"CANO", "ACNT_PRDT_CD"} {
		if strings.EqualFold(key, k) && key != k {
			return deny(400, "kis: %q is spelled %s", key, k)
		}
	}
	return nil
}

func nestedAccountKey(raw json.RawMessage) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	for {
		t, err := dec.Token()
		if err != nil {
			return false
		}
		if s, ok := t.(string); ok && (strings.EqualFold(s, "CANO") || strings.EqualFold(s, "ACNT_PRDT_CD")) {
			return true
		}
	}
}

var (
	canoRE = regexp.MustCompile(`^[0-9]{8}$`)
	prdtRE = regexp.MustCompile(`^[0-9]{2}$`)
)

func accountFrom(found map[string][]string) (string, string, error) {
	c, p := found["CANO"], found["ACNT_PRDT_CD"]
	if len(c) == 0 || len(p) == 0 {
		return "", "", deny(400, "kis: an account request names its account in CANO and ACNT_PRDT_CD")
	}
	if len(c) > 1 || len(p) > 1 {
		return "", "", deny(400, "kis: CANO and ACNT_PRDT_CD are each given once")
	}
	if !canoRE.MatchString(c[0]) || !prdtRE.MatchString(p[0]) {
		return "", "", deny(400, "kis: CANO is the 8-digit account number and ACNT_PRDT_CD the 2-digit product code")
	}
	return c[0], p[0], nil
}

// flags spells the edit that keeps a list and adds to it: a list flag
// replaces the stored list, so what is there is named again.
func flags(flag string, values []string) string {
	var b strings.Builder
	for _, v := range sortedSet(values) {
		fmt.Fprintf(&b, " --%s %s", flag, v)
	}
	return b.String()
}

// widen is accounts with name's entry opened in full.
func widen(accounts []string, name string) []string {
	var out []string
	for _, a := range accounts {
		if n, _, err := ParseAccount(a); err == nil && n == name {
			out = append(out, name)
		} else {
			out = append(out, a)
		}
	}
	return out
}

func orNone(l []string) string {
	if len(l) == 0 {
		return "none"
	}
	return strings.Join(l, ", ")
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func sortedSet(l []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range l {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}
