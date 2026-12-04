package syncer

import (
	"testing"

	"github.com/shopspring/decimal"

	"sure-sync/internal/state"
	"sure-sync/internal/sure"
)

// guardRow builds a decoded Sure buy row for the guard tests.
func guardRow(t *testing.T, id, account, date, qty string) sure.Trade {
	t.Helper()
	acct := ""
	if account != "" {
		acct = `"account":{"id":"` + account + `"},`
	}
	qtyField := `"qty":"` + qty + `",`
	if qty == "null" {
		qtyField = `"qty":null,`
	}
	return decodedTrade(t, `{"id":"`+id+`","date":"`+date+`",`+acct+qtyField+
		`"investment_activity_label":"Buy","price":"€10.00","security":{"ticker":"IWDA.AS"}}`)
}

// Finding 1: a valuation on another account, with the same date, note and
// amount, is never adopted; nor is one with no account id.
func TestValuationOtherAccountNotAdopted(t *testing.T) {
	for _, acct := range []string{"sure-other", ""} {
		ls := newListingSure(sure.Valuation{ID: "foreign", AccountID: acct, Date: "2026-12-01",
			Amount: decimal.RequireFromString("-10"), Notes: valuationNotesForTest})
		ms := newMemStore()
		runEngine(t, balanceExport(-1000), ls, ms, valAccountMap, false)
		if n := ls.count("CreateValuation"); n != 1 {
			t.Fatalf("account %q: CreateValuation = %d, want 1 (not adopted)", acct, n)
		}
		if e, _, _ := ms.GetEntity(sourceActual, entityValuation, "acc-mapped"); e.SureID == "foreign" {
			t.Fatalf("account %q: adopted a valuation that is not ours", acct)
		}
	}
}

// Finding 2: a same-key trade on another account is not claimed.
func TestGuardIgnoresOtherAccountTrade(t *testing.T) {
	st := newWFStore()
	gs := newGuardSure()
	gs.existing["sure-inv"] = []sure.Trade{guardRow(t, "foreign", "sure-other", "2026-12-03", "2")}
	deps := wfDeps(gs.wfSure, st, wfExport(), wfBuy("a-1", "wf-inv", "2026-12-03", "2", "10"))
	deps.Sure = gs
	sum := runWF(t, deps, false)
	if sum.Created != 1 || len(gs.trades) != 1 {
		t.Fatalf("created=%d, want 1 (the other account's trade is not ours)", sum.Created)
	}
	if e, _ := st.entity(sourceWealthfolio, entityTrade, "a-1"); e.SureID == "foreign" {
		t.Fatal("claimed a trade from another account")
	}
}

// Finding 3a: Sure holds same-day buys with qty 2.2 and 2.2113. A Wealthfolio
// buy of 2.2113 maps to the 2.2113 row, whatever the list order.
func TestGuardExactBeforeRounded(t *testing.T) {
	for _, order := range [][]string{{"2.2", "2.2113"}, {"2.2113", "2.2"}} {
		st := newWFStore()
		gs := newGuardSure()
		gs.existing["sure-inv"] = []sure.Trade{
			guardRow(t, "sure-"+order[0], "sure-inv", "2026-12-03", order[0]),
			guardRow(t, "sure-"+order[1], "sure-inv", "2026-12-03", order[1]),
		}
		deps := wfDeps(gs.wfSure, st, wfExport(), wfBuy("a-1", "wf-inv", "2026-12-03", "2.2113", "10"))
		deps.Sure = gs
		if sum := runWF(t, deps, false); sum.Created != 0 {
			t.Fatalf("order %v: created = %d, want 0", order, sum.Created)
		}
		if e, _ := st.entity(sourceWealthfolio, entityTrade, "a-1"); e.SureID != "sure-2.2113" {
			t.Fatalf("order %v: seeded %q, want sure-2.2113", order, e.SureID)
		}
	}
}

// Finding 3a: a rounded match never takes the row another pending trade needs
// exactly. Wealthfolio has 2.2113 (sorted first by id) and 2.2; Sure shows
// 2.2113 as "2.21" (fewer places) and holds 2.2 exactly.
func TestGuardRoundedDoesNotStealExactRow(t *testing.T) {
	st := newWFStore()
	gs := newGuardSure()
	gs.existing["sure-inv"] = []sure.Trade{
		guardRow(t, "sure-2.2", "sure-inv", "2026-12-03", "2.2"),
		guardRow(t, "sure-2.21", "sure-inv", "2026-12-03", "2.21"),
	}
	deps := wfDeps(gs.wfSure, st, wfExport(),
		wfBuy("a-1", "wf-inv", "2026-12-03", "2.2113", "10"),
		wfBuy("a-2", "wf-inv", "2026-12-03", "2.2", "10"))
	deps.Sure = gs
	if sum := runWF(t, deps, false); sum.Created != 0 {
		t.Fatalf("created = %d, want both adopted", sum.Created)
	}
	if e, _ := st.entity(sourceWealthfolio, entityTrade, "a-1"); e.SureID != "sure-2.21" {
		t.Errorf("a-1 (2.2113) seeded %q, want sure-2.21", e.SureID)
	}
	if e, _ := st.entity(sourceWealthfolio, entityTrade, "a-2"); e.SureID != "sure-2.2" {
		t.Errorf("a-2 (2.2) seeded %q, want sure-2.2", e.SureID)
	}
}

// Finding 3b: a 0.4 request never matches a zero Sure row.
func TestGuardZeroRowNeverMatchesSmallRequest(t *testing.T) {
	st := newWFStore()
	gs := newGuardSure()
	gs.existing["sure-inv"] = []sure.Trade{guardRow(t, "sure-zero", "sure-inv", "2026-12-03", "0")}
	deps := wfDeps(gs.wfSure, st, wfExport(), wfBuy("a-1", "wf-inv", "2026-12-03", "0.4", "10"))
	deps.Sure = gs
	if sum := runWF(t, deps, false); sum.Created != 1 {
		t.Fatalf("created = %d, want 1 (zero row is not a 0.4 buy)", sum.Created)
	}
}

// Finding 3b: a null qty on a buy row blocks the account (fail closed); it is
// not read as zero and nothing is created.
func TestGuardNullQtyFailsClosed(t *testing.T) {
	st := newWFStore()
	gs := newGuardSure()
	gs.existing["sure-inv"] = []sure.Trade{guardRow(t, "sure-null", "sure-inv", "2026-12-03", "null")}
	deps := wfDeps(gs.wfSure, st, wfExport(), wfBuy("a-1", "wf-inv", "2026-12-03", "0.4", "10"))
	deps.Sure = gs
	sum := runWF(t, deps, false)
	if sum.Created != 0 || len(gs.trades) != 0 || sum.Errors != 1 || st.dataWrites() != 0 {
		t.Fatalf("created=%d errors=%d writes=%d, want 0, 1, 0", sum.Created, sum.Errors, st.dataWrites())
	}
}

func TestRoundedMatchZero(t *testing.T) {
	d := decimal.RequireFromString
	cases := []struct {
		want, got string
		ok        bool
	}{
		{"0.4", "0", false}, {"0", "0.4", false}, {"0", "0", false}, // zero is matched only by the exact pass
		{"2.2113", "2.21", true}, {"2.2113", "2.2", true}, {"2.26", "2.2", false},
	}
	for _, c := range cases {
		if got := roundedMatch(d(c.want), d(c.got)); got != c.ok {
			t.Errorf("roundedMatch(%s, %s) = %v, want %v", c.want, c.got, got, c.ok)
		}
	}
}

// A zero-amount request (an interest trade of 0) matches only a zero row, via
// the exact pass.
func TestGuardZeroMatchesOnlyZero(t *testing.T) {
	g := &wfGuard{avail: map[string]map[string][]guardTrade{}, cash: map[string]map[string][]guardTrade{}, reserved: map[string]map[string]int{}}
	k := guardKey(sure.TradeInterest, "2026-12-03", "X")
	g.avail["acc"] = map[string][]guardTrade{k: {{id: "small", amount: decimal.RequireFromString("0.4")}, {id: "zero", amount: decimal.Zero}}}
	id, ok, _ := g.take(sure.TradeRequest{AccountID: "acc", Type: sure.TradeInterest, Date: "2026-12-03", Ticker: "X"})
	if !ok || id != "zero" {
		t.Fatalf("take = %q, %v; want the zero row", id, ok)
	}
	if _, ok, _ := g.take(sure.TradeRequest{AccountID: "acc", Type: sure.TradeInterest, Date: "2026-12-03", Ticker: "X"}); ok {
		t.Fatal("a second zero request matched the 0.4 row")
	}
}

// Finding 7: two identical Sure trades against one and two Wealthfolio trades.
func TestGuardIdenticalSureTrades(t *testing.T) {
	rows := func() []sure.Trade {
		return []sure.Trade{
			guardRow(t, "sure-x", "sure-inv", "2026-12-03", "2"),
			guardRow(t, "sure-y", "sure-inv", "2026-12-03", "2"),
		}
	}
	// One Wealthfolio trade claims one Sure row; nothing is created.
	st := newWFStore()
	gs := newGuardSure()
	gs.existing["sure-inv"] = rows()
	deps := wfDeps(gs.wfSure, st, wfExport(), wfBuy("a-1", "wf-inv", "2026-12-03", "2", "10"))
	deps.Sure = gs
	if sum := runWF(t, deps, false); sum.Created != 0 {
		t.Fatalf("one WF trade: created = %d, want 0", sum.Created)
	}
	// Two Wealthfolio trades claim both rows, each a different id.
	st = newWFStore()
	gs = newGuardSure()
	gs.existing["sure-inv"] = rows()
	deps = wfDeps(gs.wfSure, st, wfExport(),
		wfBuy("a-1", "wf-inv", "2026-12-03", "2", "10"),
		wfBuy("a-2", "wf-inv", "2026-12-03", "2", "10"))
	deps.Sure = gs
	if sum := runWF(t, deps, false); sum.Created != 0 {
		t.Fatalf("two WF trades: created = %d, want 0", sum.Created)
	}
	e1, _ := st.entity(sourceWealthfolio, entityTrade, "a-1")
	e2, _ := st.entity(sourceWealthfolio, entityTrade, "a-2")
	if e1.SureID == "" || e2.SureID == "" || e1.SureID == e2.SureID {
		t.Fatalf("seeded %q and %q, want two different Sure ids", e1.SureID, e2.SureID)
	}
}

// Finding 7: a deposit and a withdrawal on the same date each claim their own
// transaction by classification.
func TestGuardSameDateDepositAndWithdrawal(t *testing.T) {
	st := newWFStore()
	cs := &cashSure{guardSure: newGuardSure(), txs: map[string][]sure.Transaction{}}
	cs.txs["sure-inv"] = []sure.Transaction{
		cashTx("sure-wd", "2026-12-03", "expense", "100.00"),
		cashTx("sure-dep", "2026-12-03", "income", "-100.00"),
	}
	deps := wfDeps(cs.wfSure, st, wfExport(),
		wfTransfer("d-1", "wf-inv", "DEPOSIT", "2026-12-03", "100"),
		wfTransfer("w-1", "wf-inv", "WITHDRAWAL", "2026-12-03", "100"))
	deps.Sure = cs
	if sum := runWF(t, deps, false); sum.Created != 0 {
		t.Fatalf("created = %d, want both adopted", sum.Created)
	}
	if e, _ := st.entity(sourceWealthfolio, entityCashTrade, "d-1"); e.SureID != "sure-dep" {
		t.Errorf("deposit seeded %q, want sure-dep", e.SureID)
	}
	if e, _ := st.entity(sourceWealthfolio, entityCashTrade, "w-1"); e.SureID != "sure-wd" {
		t.Errorf("withdrawal seeded %q, want sure-wd", e.SureID)
	}
}

// Finding 7: a cash transaction on another account is ignored.
func TestGuardCashIgnoresOtherAccount(t *testing.T) {
	st := newWFStore()
	cs := &cashSure{guardSure: newGuardSure(), txs: map[string][]sure.Transaction{}}
	other := cashTx("foreign", "2026-12-03", "income", "100.00")
	other.Account = &sure.Ref{ID: "sure-other"}
	cs.txs["sure-inv"] = []sure.Transaction{other}
	deps := wfDeps(cs.wfSure, st, wfExport(), wfTransfer("d-1", "wf-inv", "DEPOSIT", "2026-12-03", "100"))
	deps.Sure = cs
	if sum := runWF(t, deps, false); sum.Created != 1 {
		t.Fatalf("created = %d, want 1", sum.Created)
	}
}

// Finding 6: a removed or changed deposit deletes through the transactions
// endpoint, never DELETE /trades.
func TestCashTradeDeleteUsesTransactions(t *testing.T) {
	st := newWFStore()
	cs := &cashSure{guardSure: newGuardSure(), txs: map[string][]sure.Transaction{}}
	if err := st.UpsertEntity(state.Entity{Source: sourceWealthfolio, EntityType: entityCashTrade, SourceID: "d-gone", SureID: "sure-tx-gone", PayloadHash: "h"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertEntity(state.Entity{Source: sourceWealthfolio, EntityType: entityCashTrade, SourceID: "d-1", SureID: "sure-tx-old", PayloadHash: "stale"}); err != nil {
		t.Fatal(err)
	}
	// d-1 is present with a changed payload: delete and recreate. d-gone is
	// absent: delete.
	deps := wfDeps(cs.wfSure, st, wfExport(), wfTransfer("d-1", "wf-inv", "DEPOSIT", "2026-12-03", "100"))
	deps.Sure = cs
	sum := runWF(t, deps, false)
	if len(cs.tradeDeletes) != 0 {
		t.Fatalf("DELETE /trades called for %v, want none for cash trades", cs.tradeDeletes)
	}
	got := map[string]bool{}
	for _, id := range cs.txDeletes {
		got[id] = true
	}
	if !got["sure-tx-gone"] || !got["sure-tx-old"] {
		t.Fatalf("transaction deletes = %v, want sure-tx-gone and sure-tx-old", cs.txDeletes)
	}
	if sum.Deleted != 1 || sum.Updated != 1 {
		t.Errorf("deleted=%d updated=%d, want 1 and 1", sum.Deleted, sum.Updated)
	}
	if e, _ := st.entity(sourceWealthfolio, entityCashTrade, "d-gone"); !e.IsDeleted {
		t.Error("removed deposit not marked deleted")
	}
}

// Two rows both round to a request: the guard fails closed in either reply
// order, creates nothing for the account, and counts one item error.
func TestGuardAmbiguousRoundedMatchFailsClosed(t *testing.T) {
	for _, order := range [][]string{{"2.2", "2.21"}, {"2.21", "2.2"}} {
		st := newWFStore()
		gs := newGuardSure()
		gs.existing["sure-inv"] = []sure.Trade{
			guardRow(t, "sure-"+order[0], "sure-inv", "2026-12-03", order[0]),
			guardRow(t, "sure-"+order[1], "sure-inv", "2026-12-03", order[1]),
		}
		deps := wfDeps(gs.wfSure, st, wfExport(),
			wfBuy("a-1", "wf-inv", "2026-12-03", "2.2113", "10"),
			wfBuy("a-2", "wf-inv", "2026-12-03", "2.2049", "10"))
		deps.Sure = gs
		sum := runWF(t, deps, false)
		if sum.Created != 0 || len(gs.trades) != 0 || sum.Errors != 1 || st.dataWrites() != 0 {
			t.Fatalf("order %v: created=%d errors=%d writes=%d, want 0, 1, 0", order, sum.Created, sum.Errors, st.dataWrites())
		}
	}
}

// A single rounded candidate still matches as before.
func TestGuardSingleRoundedCandidateStillMatches(t *testing.T) {
	st := newWFStore()
	gs := newGuardSure()
	gs.existing["sure-inv"] = []sure.Trade{guardRow(t, "sure-2.21", "sure-inv", "2026-12-03", "2.21")}
	deps := wfDeps(gs.wfSure, st, wfExport(), wfBuy("a-1", "wf-inv", "2026-12-03", "2.2113", "10"))
	deps.Sure = gs
	if sum := runWF(t, deps, false); sum.Created != 0 || sum.Errors != 0 {
		t.Fatalf("created=%d errors=%d, want 0, 0", sum.Created, sum.Errors)
	}
	if e, _ := st.entity(sourceWealthfolio, entityTrade, "a-1"); e.SureID != "sure-2.21" {
		t.Fatalf("seeded %q, want sure-2.21", e.SureID)
	}
}

// An ambiguous request blocks its account before any create, so an earlier
// dated trade on the same account is not created either.
func TestGuardAmbiguousBlocksEarlierTrades(t *testing.T) {
	st := newWFStore()
	gs := newGuardSure()
	gs.existing["sure-inv"] = []sure.Trade{
		guardRow(t, "sure-2.2", "sure-inv", "2026-12-05", "2.2"),
		guardRow(t, "sure-2.21", "sure-inv", "2026-12-05", "2.21"),
	}
	deps := wfDeps(gs.wfSure, st, wfExport(),
		wfBuy("a-0", "wf-inv", "2026-12-03", "5", "10"),
		wfBuy("a-1", "wf-inv", "2026-12-05", "2.2113", "10"),
		wfBuy("a-2", "wf-inv", "2026-12-05", "2.2049", "10"))
	deps.Sure = gs
	sum := runWF(t, deps, false)
	if sum.Created != 0 || len(gs.trades) != 0 || sum.Errors != 1 || st.dataWrites() != 0 {
		t.Fatalf("created=%d errors=%d writes=%d, want 0, 1, 0", sum.Created, sum.Errors, st.dataWrites())
	}
}
