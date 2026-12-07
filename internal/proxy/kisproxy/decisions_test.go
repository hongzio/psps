package kisproxy

import (
	"strings"
	"testing"
)

const (
	balancePath = "/uapi/domestic-stock/v1/trading/inquire-balance"
	pricePath   = "/uapi/domestic-stock/v1/quotations/inquire-price"
	orderPath   = "/uapi/domestic-stock/v1/trading/order-cash"
	balanceQ    = "AFHR_FLPR_YN=N&INQR_DVSN=02&UNPR_DVSN=01&PRCS_DVSN=00&CTX_AREA_FK100=&CTX_AREA_NK100="
)

func openEnv() Env {
	return Env{Mode: Real, Markets: Markets, Families: Families, Accounts: []string{"12345678-01", "87654321-01=account"}}
}

func balance(query string) Request {
	return Request{Method: "GET", Path: balancePath, TRID: "TTTC8434R", Query: query}
}

func order(body string) Request {
	return Request{Method: "POST", Path: orderPath, TRID: "TTTC0012U", Body: []byte(body)}
}

func wantRefused(t *testing.T, what string, e Env, req Request, status int, reason string) {
	t.Helper()
	_, err := Decide("prod", e, req)
	d, ok := err.(*Denied)
	if !ok {
		t.Errorf("%s: not refused (%v)", what, err)
		return
	}
	if d.Status != status || !strings.Contains(d.Reason, reason) {
		t.Errorf("%s: %d %q, want %d containing %q", what, d.Status, d.Reason, status, reason)
	}
}

func wantAllowed(t *testing.T, what string, e Env, req Request) Decision {
	t.Helper()
	d, err := Decide("prod", e, req)
	if err != nil {
		t.Errorf("%s: refused: %v", what, err)
	}
	return d
}

func TestPathsAreTheTablesExactly(t *testing.T) {
	e := openEnv()
	quote := func(path string) Request {
		return Request{Method: "GET", Path: path, TRID: "FHKST01010100", Query: "FID_COND_MRKT_DIV_CODE=J&FID_INPUT_ISCD=005930"}
	}
	wantAllowed(t, "the price", e, quote(pricePath))
	for _, p := range []string{
		pricePath + "/",
		"/uapi/domestic-stock/v1/quotations/inquire%2Dprice",
		"/uapi/domestic-stock/v1/quotations//inquire-price",
		"/uapi/domestic-stock/v1/quotations/../quotations/inquire-price",
		"/UAPI/domestic-stock/v1/quotations/inquire-price",
		"/uapi/domestic-stock/v1/trading/withdraw",
	} {
		wantRefused(t, p, e, quote(p), 404, "not in psps's table")
	}
	wantRefused(t, "POST to a GET", e, Request{Method: "POST", Path: pricePath, TRID: "FHKST01010100"}, 405, "takes GET")
	wantRefused(t, "a body on a quote", e, Request{Method: "GET", Path: pricePath, TRID: "FHKST01010100", Body: []byte("{}")}, 400, "GET with a body")
}

// The tr_id is what KIS acts on, so it is held to what the path takes: an
// order's TR ID sent to a read's path is refused, whatever KIS would have
// made of it.
func TestTheTRIDIsOneThePathTakes(t *testing.T) {
	e := openEnv()
	q := "CANO=12345678&ACNT_PRDT_CD=01&" + balanceQ
	wantAllowed(t, "balance", e, balance(q))
	r := balance(q)
	r.TRID = ""
	wantRefused(t, "no tr_id", e, r, 400, "no tr_id header")
	r.TRID = "TTTC0012U"
	wantRefused(t, "an order's TR on a read path", e, r, 403, "is not one")
	r.TRID = "tttc8434r"
	wantRefused(t, "lower case", e, r, 403, "is not one")
}

func TestPaperAndRealTRIDsAreNotMixed(t *testing.T) {
	e := openEnv()
	q := "CANO=12345678&ACNT_PRDT_CD=01&" + balanceQ
	r := balance(q)
	r.TRID = "VTTC8434R"
	wantRefused(t, "paper TR on real", e, r, 403, "real's is TTTC8434R")
	e.Mode = Paper
	r.TRID = "TTTC8434R"
	wantRefused(t, "real TR on paper", e, r, 403, "paper's is VTTC8434R")
	r.TRID = "VTTC8434R"
	wantAllowed(t, "paper TR on paper", e, r)
	// A quote's TR ID is the same on both.
	wantAllowed(t, "quote on paper", e, Request{Method: "GET", Path: pricePath, TRID: "FHKST01010100"})
}

func TestMarketsAndFamiliesOpenWhatTheyName(t *testing.T) {
	e := openEnv()
	e.Markets = []string{"overseas-stock"}
	wantRefused(t, "a closed market", e, Request{Method: "GET", Path: pricePath, TRID: "FHKST01010100"}, 403,
		"psps env edit kis prod --allow-market domestic-stock --allow-market overseas-stock")
	e = openEnv()
	e.Families = []string{Quote, Account}
	wantRefused(t, "orders closed", e, order(`{"CANO":"12345678","ACNT_PRDT_CD":"01","PDNO":"005930","ORD_DVSN":"00","ORD_QTY":"1","ORD_UNPR":"70000"}`), 403,
		"--allow-api account --allow-api order --allow-api quote")
	e.Families = []string{Quote}
	wantRefused(t, "account reads closed", e, balance("CANO=12345678&ACNT_PRDT_CD=01"), 403, "is an account read")
	e.Families = []string{Account}
	wantRefused(t, "quotes closed", e, Request{Method: "GET", Path: pricePath, TRID: "FHKST01010100"}, 403, "is a quote")
}

func TestTheAccountIsOneTheEnvLists(t *testing.T) {
	e := openEnv()
	wantRefused(t, "unlisted", e, balance("CANO=11112222&ACNT_PRDT_CD=01"), 403,
		"--allow-account 11112222-01=account --allow-account 12345678-01 --allow-account 87654321-01=account")
	wantRefused(t, "another product of a listed number", e, balance("CANO=12345678&ACNT_PRDT_CD=03"), 403, "not on environment")
	d := wantAllowed(t, "listed", e, balance("CANO=12345678&ACNT_PRDT_CD=01&"+balanceQ))
	if d.Account != "12345678-01" || d.Family != Account {
		t.Errorf("decision %+v", d)
	}
	wantAllowed(t, "a read-only account read", e, balance("CANO=87654321&ACNT_PRDT_CD=01"))
	wantRefused(t, "an order on a read-only account", e, order(`{"CANO":"87654321","ACNT_PRDT_CD":"01","PDNO":"005930"}`), 403,
		"--allow-account 12345678-01 --allow-account 87654321-01")
	wantRefused(t, "an unlisted order", e, order(`{"CANO":"11112222","ACNT_PRDT_CD":"01"}`), 403, "--allow-account 11112222-01 ")
}

// The query is read as KIS reads it: decoded, each name once, spelled in
// capitals. Anything that could make the proxy and KIS see different
// accounts is refused.
func TestTheQueryNamesOneAccountUnambiguously(t *testing.T) {
	e := openEnv()
	for _, c := range []struct{ what, query, reason string }{
		{"no account", balanceQ, "names its account"},
		{"no product code", "CANO=12345678", "names its account"},
		{"CANO twice", "CANO=12345678&CANO=11112222&ACNT_PRDT_CD=01", "each given once"},
		{"CANO twice, same value", "CANO=12345678&CANO=12345678&ACNT_PRDT_CD=01", "each given once"},
		{"encoded twin", "CANO=12345678&C%41NO=11112222&ACNT_PRDT_CD=01", "each given once"},
		{"lower case", "cano=11112222&CANO=12345678&ACNT_PRDT_CD=01", "is spelled CANO"},
		{"semicolon", "CANO=12345678;CANO=11112222&ACNT_PRDT_CD=01", "';'"},
		{"not digits", "CANO=1234567X&ACNT_PRDT_CD=01", "8-digit"},
		{"padded", "CANO=12345678%20&ACNT_PRDT_CD=01", "8-digit"},
		{"bad escape", "CANO=%ZZ&ACNT_PRDT_CD=01", "does not decode"},
	} {
		wantRefused(t, c.what, e, balance(c.query), 400, c.reason)
	}
	wantAllowed(t, "encoded but single", e, balance("C%41NO=1234567%38&ACNT_PRDT_CD=01"))
}

func TestTheBodyNamesOneAccountUnambiguously(t *testing.T) {
	e := openEnv()
	for _, c := range []struct{ what, body, reason string }{
		{"not an object", `[1]`, "not one JSON object"},
		{"not JSON", `CANO=12345678`, "not one JSON object"},
		{"twice", `{"CANO":"12345678","CANO":"11112222","ACNT_PRDT_CD":"01"}`, "twice"},
		{"case twin", `{"CANO":"12345678","cano":"11112222","ACNT_PRDT_CD":"01"}`, "twice"},
		{"escaped twin", `{"CANO":"12345678","CANO":"11112222","ACNT_PRDT_CD":"01"}`, "twice"},
		{"lower case", `{"cano":"12345678","ACNT_PRDT_CD":"01"}`, "is spelled CANO"},
		{"a number", `{"CANO":12345678,"ACNT_PRDT_CD":"01"}`, "not a string"},
		{"nested", `{"CANO":"12345678","ACNT_PRDT_CD":"01","X":{"CANO":"11112222"}}`, "below the body's top level"},
		{"nested in an array", `{"CANO":"12345678","ACNT_PRDT_CD":"01","X":[{"cano":"11112222"}]}`, "below the body's top level"},
		{"trailing", `{"CANO":"12345678","ACNT_PRDT_CD":"01"}{"CANO":"11112222"}`, "more after"},
		{"missing", `{"PDNO":"005930"}`, "names its account"},
	} {
		wantRefused(t, c.what, e, order(c.body), 400, c.reason)
	}
	wantAllowed(t, "escaped but single", e, order(`{"CANO":"12345678","ACNT_PRDT_CD":"01"}`))
	r := order(`{"CANO":"12345678","ACNT_PRDT_CD":"01"}`)
	r.Query = "CANO=11112222"
	wantRefused(t, "a query on a POST", e, r, 400, "query string")
}

func TestAccountEntries(t *testing.T) {
	got, err := MergeAccounts([]string{"1234567801", "12345678-01=account", "87654321-03=account", "87654321-03=order,account"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, " ") != "12345678-01 87654321-03" {
		t.Errorf("merged %v", got)
	}
	got, _ = MergeAccounts([]string{"12345678-01=account"})
	if strings.Join(got, " ") != "12345678-01=account" {
		t.Errorf("narrowed %v", got)
	}
	for _, bad := range []string{"1234567-01", "12345678-1", "12345678-01=order", "12345678-01=", "12345678-01=write", "abc"} {
		if _, err := MergeAccounts([]string{bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestNormalize(t *testing.T) {
	s := Service{}
	env := map[string]any{"accounts": []string{"1234567801"}}
	warn, err := s.Normalize("prod", env)
	if err != nil {
		t.Fatal(err)
	}
	if env["mode"] != Real || strings.Join(env["families"].([]string), ",") != "account,quote" || len(env["markets"].([]string)) != len(Markets) {
		t.Errorf("defaults %v", env)
	}
	if strings.Join(env["accounts"].([]string), ",") != "12345678-01" {
		t.Errorf("accounts %v", env["accounts"])
	}
	if len(warn) != 0 {
		t.Errorf("warnings %v", warn)
	}

	env = map[string]any{"families": []string{"quote", "order"}, "accounts": []string{"12345678-01"}}
	warn, _ = s.Normalize("prod", env)
	if strings.Join(env["families"].([]string), ",") != "quote" || len(warn) != 1 || !strings.Contains(warn[0], "--allow-api account --allow-api order --allow-api quote") {
		t.Errorf("an order without account reads: %v %v", env["families"], warn)
	}

	env = map[string]any{"families": []string{"account", "order"}, "accounts": []string{"12345678-01", "87654321-01=account"}}
	warn, _ = s.Normalize("prod", env)
	if len(warn) != 1 || !strings.HasSuffix(warn[0], "real orders on 12345678-01, with no confirmation from you") {
		t.Errorf("orders open: %v", warn)
	}

	env = map[string]any{"families": []string{}, "markets": []string{}}
	warn, _ = s.Normalize("prod", env)
	if len(warn) != 1 || !strings.Contains(warn[0], "every request is refused") {
		t.Errorf("nothing open: %v", warn)
	}

	env = map[string]any{"rate": 3}
	s.Normalize("prod", env)
	if env["rate"] != 3 {
		t.Errorf("rate 3: %v", env["rate"])
	}
	env = map[string]any{"rate": float64(0)}
	s.Normalize("prod", env)
	if _, ok := env["rate"]; ok {
		t.Errorf("rate 0 is the default, stored as nothing: %v", env)
	}
	if _, err := s.Normalize("prod", map[string]any{"rate": -1}); err == nil {
		t.Error("rate -1 accepted")
	}
	if (Env{}).rate() != 18 || (Env{Mode: Paper}).rate() != 2 || (Env{Mode: Paper, Rate: 5}).rate() != 5 {
		t.Error("rate defaults")
	}
	if _, err := s.Normalize("prod", map[string]any{"mode": "live"}); err == nil {
		t.Error("mode live accepted")
	}
	if _, err := s.Normalize("prod", map[string]any{"markets": []string{"crypto"}}); err == nil {
		t.Error("market crypto accepted")
	}
}
