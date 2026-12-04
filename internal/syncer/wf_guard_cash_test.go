package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/shopspring/decimal"

	"sure-sync/internal/domain"
	"sure-sync/internal/sure"
	"sure-sync/internal/wealthfolio"
)

// cashSure adds ListTransactions to guardSure.
type cashSure struct {
	*guardSure
	txs     map[string][]sure.Transaction
	txErr   error
	txListN int
}

func (c *cashSure) ListTransactions(_ context.Context, accountID string) ([]sure.Transaction, error) {
	c.txListN++
	if c.txErr != nil {
		return nil, c.txErr
	}
	return c.txs[accountID], nil
}

// decodedTrade decodes a Sure trade row as ListTrades does, so the guard sees
// exactly what the client produces from a display-string reply.
func decodedTrade(t *testing.T, body string) sure.Trade {
	t.Helper()
	var tr sure.Trade
	if err := json.Unmarshal([]byte(body), &tr); err != nil {
		t.Fatalf("decode trade: %v", err)
	}
	return tr
}

// wealthfolioTrade maps one activity to its domain trade.
func wealthfolioTrade(t *testing.T, a wealthfolio.Activity) domain.Trade {
	t.Helper()
	m, err := wealthfolio.MapActivities([]wealthfolio.Activity{a})
	if err != nil || len(m.Trades) != 1 {
		t.Fatalf("map activity: %v (trades=%d)", err, len(m.Trades))
	}
	return m.Trades[0]
}

func TestGuardMatchesActivityLabelAndSeedsSameHash(t *testing.T) {
	st := newWFStore()
	gs := newGuardSure()
	// Sure's shape: no "type" key, label "Buy", account nested, display money.
	gs.existing["sure-inv"] = []sure.Trade{decodedTrade(t, `{"id":"sure-old","date":"2026-12-03",
		"investment_activity_label":"Buy","qty":"2.0","price":"€10.00","amount":"€20.00","fee":"€1.00",
		"account":{"id":"sure-inv"},"security":{"ticker":"IWDA.AS"}}`)}
	buy := wfBuy("a-1", "wf-inv", "2026-12-03", "2", "10")
	deps := wfDeps(gs.wfSure, st, wfExport(), buy)
	deps.Sure = gs

	sum := runWF(t, deps, false)
	if len(gs.trades) != 0 || sum.Created != 0 {
		t.Fatalf("created=%d trades=%d, want the Sure trade adopted", sum.Created, len(gs.trades))
	}
	e, ok := st.entity(sourceWealthfolio, entityTrade, "a-1")
	if !ok || e.SureID != "sure-old" {
		t.Fatalf("state = %+v ok=%v, want seeded with sure-old", e, ok)
	}
	// The seeded hash is the hash the normal create path stores (case B).
	req, err := sure.MapTrade(wealthfolioTrade(t, buy), sure.Resolver{Accounts: map[string]string{"wf-inv": "sure-inv"}})
	if err != nil {
		t.Fatal(err)
	}
	want, err := sure.Hash(req)
	if err != nil {
		t.Fatal(err)
	}
	if e.PayloadHash != want {
		t.Fatal("seeded hash differs from the create-path hash")
	}
	sum = runWF(t, deps, false)
	if len(gs.trades) != 0 || sum.Created != 0 || sum.Updated != 0 || sum.Deleted != 0 {
		t.Fatalf("second run changed something: %+v", sum)
	}
}

func TestGuardTwoSameDayBuysOneExistingCreatesSecond(t *testing.T) {
	st := newWFStore()
	gs := newGuardSure()
	gs.existing["sure-inv"] = []sure.Trade{decodedTrade(t, `{"id":"sure-old","date":"2026-12-03",
		"investment_activity_label":"Buy","qty":"3.0","price":"€10.00","account":{"id":"sure-inv"},"security":{"ticker":"IWDA.AS"}}`)}
	deps := wfDeps(gs.wfSure, st, wfExport(),
		wfBuy("a-1", "wf-inv", "2026-12-03", "2", "10"),
		wfBuy("a-2", "wf-inv", "2026-12-03", "3", "10"))
	deps.Sure = gs

	sum := runWF(t, deps, false)
	if sum.Created != 1 || len(gs.trades) != 1 {
		t.Fatalf("created=%d trades=%d, want exactly one new trade", sum.Created, len(gs.trades))
	}
	// The existing Sure trade has qty 3, so it seeds a-2 even though a-1 is
	// processed first; a-1 (qty 2) is the one created.
	if !gs.trades[0].Qty.Equal(decimal.RequireFromString("2")) {
		t.Errorf("created qty = %s, want 2 (the unmatched buy)", gs.trades[0].Qty)
	}
	if e, _ := st.entity(sourceWealthfolio, entityTrade, "a-2"); e.SureID != "sure-old" {
		t.Errorf("a-2 seeded with %q, want sure-old", e.SureID)
	}
	if sum = runWF(t, deps, false); sum.Created != 0 || len(gs.trades) != 1 {
		t.Fatalf("second run created again: %+v", sum)
	}
}

func TestGuardPrefersSameSizeAmongSameKey(t *testing.T) {
	st := newWFStore()
	gs := newGuardSure()
	row := func(id, qty string) sure.Trade {
		return decodedTrade(t, `{"id":"`+id+`","date":"2026-12-03","investment_activity_label":"Buy","qty":"`+qty+
			`","price":"€10.00","account":{"id":"sure-inv"},"security":{"ticker":"IWDA.AS"}}`)
	}
	gs.existing["sure-inv"] = []sure.Trade{row("sure-q3", "3"), row("sure-q2", "2")}
	deps := wfDeps(gs.wfSure, st, wfExport(),
		wfBuy("a-1", "wf-inv", "2026-12-03", "2", "10"),
		wfBuy("a-2", "wf-inv", "2026-12-03", "3", "10"))
	deps.Sure = gs

	if sum := runWF(t, deps, false); sum.Created != 0 {
		t.Fatalf("created = %d, want both adopted", sum.Created)
	}
	if e, _ := st.entity(sourceWealthfolio, entityTrade, "a-1"); e.SureID != "sure-q2" {
		t.Errorf("a-1 (qty 2) seeded with %q, want sure-q2", e.SureID)
	}
	if e, _ := st.entity(sourceWealthfolio, entityTrade, "a-2"); e.SureID != "sure-q3" {
		t.Errorf("a-2 (qty 3) seeded with %q, want sure-q3", e.SureID)
	}
}

func cashDeps() (*wfStore, *cashSure, Deps) {
	st := newWFStore()
	cs := &cashSure{guardSure: newGuardSure(), txs: map[string][]sure.Transaction{}}
	deps := wfDeps(cs.wfSure, st, wfExport(),
		wfTransfer("d-1", "wf-inv", "DEPOSIT", "2026-12-03", "100"),
		wfTransfer("w-1", "wf-inv", "WITHDRAWAL", "2026-12-04", "40"))
	deps.Sure = cs
	return st, cs, deps
}

func cashTx(id, date, class, amount string) sure.Transaction {
	return sure.Transaction{
		ID: id, Date: date, Classification: class,
		Amount: decimal.RequireFromString(amount), Account: &sure.Ref{ID: "sure-inv"},
	}
}

func TestGuardAdoptsDepositAndWithdrawalFromTransactions(t *testing.T) {
	st, cs, deps := cashDeps()
	// Sure returns the deposit with a negative amount; the guard compares
	// magnitudes and uses classification, never the sign.
	cs.txs["sure-inv"] = []sure.Transaction{
		cashTx("sure-dep", "2026-12-03", "income", "-100.00"),
		cashTx("sure-wd", "2026-12-04", "expense", "40.00"),
	}
	sum := runWF(t, deps, false)
	if len(cs.trades) != 0 || sum.Created != 0 {
		t.Fatalf("created=%d trades=%d, want both adopted", sum.Created, len(cs.trades))
	}
	if e, _ := st.entity(sourceWealthfolio, entityCashTrade, "d-1"); e.SureID != "sure-dep" {
		t.Errorf("deposit seeded with %q", e.SureID)
	}
	if e, _ := st.entity(sourceWealthfolio, entityCashTrade, "w-1"); e.SureID != "sure-wd" {
		t.Errorf("withdrawal seeded with %q", e.SureID)
	}
	if sum = runWF(t, deps, false); sum.Created != 0 || sum.Updated != 0 || len(cs.trades) != 0 {
		t.Fatalf("second run changed something: %+v", sum)
	}
}

func TestGuardCashNoMatchCreates(t *testing.T) {
	_, cs, deps := cashDeps()
	ours := cashTx("ours", "2026-12-03", "income", "100.00")
	ours.ExternalID = "actual:x" // a transaction sure-sync created directly
	cs.txs["sure-inv"] = []sure.Transaction{
		cashTx("other-amount", "2026-12-03", "income", "99.99"),
		cashTx("wrong-class", "2026-12-04", "income", "40.00"),
		ours,
	}
	sum := runWF(t, deps, false)
	if sum.Created != 2 || len(cs.trades) != 2 {
		t.Fatalf("created=%d trades=%d, want both created", sum.Created, len(cs.trades))
	}
}

func TestGuardCashListErrorFailsClosed(t *testing.T) {
	st, cs, deps := cashDeps()
	cs.txErr = errors.New("boom")
	sum := runWF(t, deps, false)
	if len(cs.trades) != 0 || sum.Created != 0 {
		t.Fatalf("created=%d, want none when the transaction list fails", sum.Created)
	}
	if sum.Errors != 1 || st.dataWrites() != 0 {
		t.Fatalf("errors=%d writes=%d, want 1 and 0", sum.Errors, st.dataWrites())
	}
}

func TestGuardCashWithoutListerFailsClosed(t *testing.T) {
	st := newWFStore()
	gs := newGuardSure() // ListTrades only, no ListTransactions
	deps := wfDeps(gs.wfSure, st, wfExport(),
		wfTransfer("d-1", "wf-inv", "DEPOSIT", "2026-12-03", "100"),
		wfBuy("a-1", "wf-inv", "2026-12-03", "2", "10"))
	deps.Sure = gs
	sum := runWF(t, deps, false)
	if len(gs.trades) != 1 || gs.trades[0].Type != sure.TradeBuy {
		t.Fatalf("trades = %+v, want only the buy created", gs.trades)
	}
	if sum.Errors != 1 {
		t.Fatalf("errors = %d, want 1 for the unchecked deposit", sum.Errors)
	}
}

func TestGuardCashDryRunReadsOnly(t *testing.T) {
	st, cs, deps := cashDeps()
	cs.txs["sure-inv"] = []sure.Transaction{cashTx("sure-dep", "2026-12-03", "income", "100")}
	sum := runWF(t, deps, true)
	if cs.txListN == 0 {
		t.Error("dry-run did not read transactions")
	}
	if cs.writeCount() != 0 || st.dataWrites() != 0 {
		t.Fatalf("dry-run wrote: sure=%d state=%d", cs.writeCount(), st.dataWrites())
	}
	if sum.Created != 1 || sum.Skipped < 1 {
		t.Errorf("created=%d skipped=%d, want 1 would-create and 1 would-adopt", sum.Created, sum.Skipped)
	}
}
