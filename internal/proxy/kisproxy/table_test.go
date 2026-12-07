package kisproxy

import (
	"regexp"
	"strings"
	"testing"
)

// The table is generated from KIS's examples, and the proxy's whole
// classification rests on what is true of it: an order is exactly a POST,
// a POST is under trading/ and sends only TR IDs ending in U, a GET never
// sends one, and a request names an account exactly when it is under
// trading/. A regenerated table that breaks one fails here, not open.
func TestTheTableHoldsWhatClassificationAssumes(t *testing.T) {
	tr := regexp.MustCompile(`^[A-Z][A-Z0-9]{5,15}$`)
	seen := map[string]bool{}
	if len(table) < 250 {
		t.Fatalf("the table has %d entries; KIS's examples call more than 250", len(table))
	}
	for _, a := range table {
		if seen[a.Path] {
			t.Errorf("%s twice", a.Path)
		}
		seen[a.Path] = true
		r, err := Classify(a)
		if err != nil {
			t.Errorf("%v", err)
			continue
		}
		if _, ok := Lookup(a.Path); !ok {
			t.Errorf("%s is in the table but not served", a.Path)
		}
		trading := strings.Split(a.Path, "/")[4] == "trading"
		if a.Method != "GET" && a.Method != "POST" {
			t.Errorf("%s: method %s", a.Path, a.Method)
		}
		if len(a.TRs) == 0 {
			t.Errorf("%s: no TR ID", a.Path)
		}
		for _, id := range a.TRs {
			if !tr.MatchString(id) {
				t.Errorf("%s: %q is not a TR ID", a.Path, id)
			}
			if a.Method == "POST" && !strings.HasSuffix(id, "U") {
				t.Errorf("%s: a POST sending %s, which does not end in U", a.Path, id)
			}
			if a.Method == "GET" && strings.HasSuffix(id, "U") {
				t.Errorf("%s: a GET sending %s, which ends in U", a.Path, id)
			}
		}
		if a.Method == "POST" && !trading {
			t.Errorf("%s: a POST outside trading/", a.Path)
		}
		if a.Account != trading {
			t.Errorf("%s: names an account %v, under trading/ %v", a.Path, a.Account, trading)
		}
		if (r.Family == Order) != (a.Method == "POST") || (r.Family == Account) != (trading && a.Method == "GET") {
			t.Errorf("%s: classified %s", a.Path, r.Family)
		}
		if a.Title == "" {
			t.Errorf("%s: no title", a.Path)
		}
	}
}

// Every market has its quotes, its account reads and its orders.
func TestEveryMarketHasEveryFamily(t *testing.T) {
	have := map[string]map[string]int{}
	for _, a := range table {
		r, err := Classify(a)
		if err != nil {
			continue
		}
		if have[r.Market] == nil {
			have[r.Market] = map[string]int{}
		}
		have[r.Market][r.Family]++
	}
	for _, m := range Markets {
		for _, f := range Families {
			if have[m][f] == 0 {
				t.Errorf("%s has no %s", m, f)
			}
		}
	}
}

func TestKnownEntries(t *testing.T) {
	for _, c := range []struct {
		path, market, family string
		trs                  []string
	}{
		{"/uapi/domestic-stock/v1/trading/order-cash", "domestic-stock", Order, []string{"TTTC0011U", "TTTC0012U", "VTTC0011U", "VTTC0012U"}},
		{"/uapi/domestic-stock/v1/trading/inquire-balance", "domestic-stock", Account, []string{"TTTC8434R", "VTTC8434R"}},
		{"/uapi/domestic-stock/v1/quotations/inquire-price", "domestic-stock", Quote, []string{"FHKST01010100"}},
		{"/uapi/etfetn/v1/quotations/inquire-price", "domestic-stock", Quote, nil},
		{"/uapi/overseas-price/v1/quotations/price", "overseas-stock", Quote, nil},
		{"/uapi/overseas-stock/v1/trading/order", "overseas-stock", Order, []string{"TTTT1002U", "TTTT1006U", "VTTT1002U", "VTTT1001U"}},
		{"/uapi/domestic-futureoption/v1/trading/order", "domestic-futureoption", Order, nil},
		{"/uapi/domestic-bond/v1/trading/buy", "domestic-bond", Order, nil},
	} {
		r, ok := Lookup(c.path)
		if !ok {
			t.Errorf("%s not found", c.path)
			continue
		}
		if r.Market != c.market || r.Family != c.family {
			t.Errorf("%s: %s %s, want %s %s", c.path, r.Market, r.Family, c.market, c.family)
		}
		for _, id := range c.trs {
			if !contains(r.TRs, id) {
				t.Errorf("%s: %s missing from %v", c.path, id, r.TRs)
			}
		}
	}
}
