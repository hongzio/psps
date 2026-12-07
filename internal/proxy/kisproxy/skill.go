package kisproxy

import (
	"fmt"
	"sort"
	"strings"

	"github.com/hongzio/psps/internal/proxy"
	"github.com/hongzio/psps/internal/shimproto"
)

// The skill is what an agent reads before it touches a brokerage account,
// so the per-env list says plainly which envs order, on which accounts,
// and against which server.

const skillTemplate = `---
name: psps-kis
description: How 한국투자증권 (Korea Investment & Securities, KIS) Open API access
  works inside this psps isolation. Use before any KIS quote, balance or order
  request, when one is refused, or when deciding whether an order may be placed
  from here.
---

# KIS Open API in this isolation

There is no KIS app key here, and there is not meant to be one. KIS_APP_KEY
and KIS_APP_SECRET hold a workspace token that opens a proxy outside the
isolation; the proxy holds the real app key, its secret and the access token,
and attaches them on the way out. KIS_BASE_URL points at that proxy; use it in
place of https://openapi.koreainvestment.com:9443 (or the paper server).

Requests are KIS's own REST API, unchanged: the same paths, the same tr_id
header, the same parameters. apis.md, in this skill's folder, lists every
endpoint the proxy forwards, by market and family: its path, what KIS calls it
(정정취소, 잔고, 호가 ...), the tr_id values it takes, the parameters KIS's
official example sends, and that example's name. Search it before guessing a
path. Send the workspace token as the appkey header:

    curl -sS "$KIS_BASE_URL/uapi/domestic-stock/v1/quotations/inquire-price?FID_COND_MRKT_DIV_CODE=J&FID_INPUT_ISCD=005930" \
      -H "appkey: $KIS_APP_KEY" -H "tr_id: FHKST01010100"

No access token is needed. Code that asks /oauth2/tokenP for one anyway (KIS's
own examples do) is answered by the proxy, with the workspace token as the
access token; KIS is not asked, so it costs nothing. /oauth2/revokeP is
answered the same way and revokes nothing. Real-time WebSocket quotes
(/oauth2/Approval) are not available; poll the REST quotes.

Environments here:

%[1]s

The default is ` + "`%[2]s`" + `: KIS_APP_KEY is its token, KIS_MODE its server and
KIS_ACCOUNT its first account. Each env has KIS_APP_KEY_<ENV> and
KIS_MODE_<ENV>; using another env is sending its token as the appkey.

- real is the live market: an order there spends real money. paper is KIS's
  모의투자 server. Paper TR IDs are the real ones with V as their first letter
  (TTTC8434R real, VTTC8434R paper); the proxy refuses one sent to the other
  server's env and names the right one.
- An account request names its account as KIS expects: CANO (the 8 digits) and
  ACNT_PRDT_CD (the 2-digit product code), in the query of a GET and in the
  JSON body of a POST, each once, spelled in capitals.
- Each env's rate above is per app key and shared with every isolation; a
  burst past it is answered 429 with msg_cd EGW00201, which is KIS's own code
  for it, and KIS answers the same when its own limit is lower. Wait and
  retry; do not tighten the loop. List calls page with the tr_cont header
  (send N with the CTX_AREA_* keys the last answer gave).

## Orders

An env that lists order places real orders the moment the request arrives;
nobody confirms them. Before ordering: read the balance and the orders still
open, say what you will order and why, and use the account and env you were
told to. Never order to test something — use quotes, or a paper env. A refusal
is not an obstacle to reshape a request around.

## When a request is refused

The answer is KIS-shaped, rt_cd 1 with msg_cd PSPS, and msg1 says why and, for
a decision of the operator's, the exact command that would change it. A
refusal naming a market, a family (quote, account, order), or an account is the
operator's boundary: ask them, with what you need and why. A path that is not
in apis.md is outside the proxy's table of KIS's REST API; it is not
forwarded.

There is no other route to KIS from this isolation: the proxy is the only
thing the token in KIS_APP_KEY opens.
`

func skillBody(v proxy.View, envs map[string]Env) string {
	names := make([]string, 0, len(envs))
	for n := range envs {
		names = append(names, n)
	}
	sort.Strings(names)
	var lines []string
	for _, n := range names {
		e := envs[n]
		def := ""
		if n == v.Exposure.Default {
			def = " (default)"
		}
		server := "real (live market)"
		if e.mode() == Paper {
			server = "paper (모의투자)"
		}
		var accts []string
		for _, a := range e.Accounts {
			name, caps, err := ParseAccount(a)
			if err != nil {
				continue
			}
			switch {
			case caps[Order] && contains(e.Families, Order):
				accts = append(accts, name+" (reads and orders)")
			case contains(e.Families, Account) || contains(e.Families, Order):
				accts = append(accts, name+" (reads)")
			}
		}
		lines = append(lines, fmt.Sprintf("- `%s`%s — %s; markets: %s; opens: %s; accounts: %s; rate: %g calls a second",
			n, def, server, orNone(e.Markets), orNone(e.Families), orNone(accts), e.rate()))
	}
	list := strings.Join(lines, "\n")
	if list == "" {
		list = "(none exposed yet)"
	}
	def := v.Exposure.Default
	if def == "" {
		def = "(none)"
	}
	return fmt.Sprintf(skillTemplate, list, def)
}

// skillFiles are SKILL.md and, beside it, apis.md in each agent CLI's
// skill folder.
func skillFiles(v proxy.View, envs map[string]Env) []shimproto.SyncFile {
	files := proxy.SkillFiles("kis", skillBody(v, envs))
	apis := apisDoc()
	for _, dir := range proxy.SkillDirs("kis") {
		files = append(files, shimproto.SyncFile{Path: dir + "/apis.md", Mode: 0o644, Agent: true, Content: apis})
	}
	return files
}

var familyKorean = map[string]string{
	Quote:   "시세·순위·종목정보",
	Account: "잔고·체결·예수금·매수가능 조회",
	Order:   "주문·정정·취소·예약",
}

// exampleBase is where KIS keeps the examples the table was read from.
const exampleBase = "https://github.com/koreainvestment/open-trading-api/tree/main/examples_llm/"

// apisDoc is the table as an agent reads it: every endpoint the proxy
// forwards, by market and family. It is the same for every env; SKILL.md
// says which markets and families each opens.
func apisDoc() string {
	var b strings.Builder
	fmt.Fprintf(&b, `# KIS REST API through the psps proxy

Every endpoint the proxy forwards, read from KIS's official examples
(koreainvestment/open-trading-api, examples_llm, at %s). A path that
is not here is refused. Whether an env opens one is SKILL.md's list: the
market and family each entry is under.

Each entry: the method and path, what KIS calls it, the tr_id values it takes
(a paper one starts with V; where an example has several, they differ by
side, exchange or server), the parameters KIS's example sends (a GET's query,
a POST's JSON body; CANO and ACNT_PRDT_CD name the account), and the example
itself, at %s<example>.
`, TableSource, exampleBase)
	byGroup := map[string][]Route{}
	for _, a := range table {
		r, ok := Lookup(a.Path)
		if !ok {
			continue
		}
		byGroup[r.Market+" "+r.Family] = append(byGroup[r.Market+" "+r.Family], r)
	}
	for _, m := range Markets {
		fmt.Fprintf(&b, "\n## %s\n", m)
		for _, f := range Families {
			rs := byGroup[m+" "+f]
			if len(rs) == 0 {
				continue
			}
			fmt.Fprintf(&b, "\n### %s — %s\n\n", f, familyKorean[f])
			for _, r := range rs {
				fmt.Fprintf(&b, "- %s %s — %s\n  tr_id: %s\n", r.Method, r.Path, r.Title, strings.Join(r.TRs, ", "))
				if len(r.Params) > 0 {
					fmt.Fprintf(&b, "  params: %s\n", strings.Join(r.Params, ", "))
				}
				fmt.Fprintf(&b, "  example: %s\n", r.Example)
			}
		}
	}
	return b.String()
}
