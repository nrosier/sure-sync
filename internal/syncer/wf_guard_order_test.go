package syncer

import (
	"strings"
	"testing"

	"sure-sync/internal/sure"
)

// guardRows builds same-day Sure buy rows with ids "sure-<qty>-<a,b,c...>".
func guardRows(t *testing.T, date string, qtys ...string) []sure.Trade {
	t.Helper()
	var out []sure.Trade
	for i, q := range qtys {
		out = append(out, guardRow(t, "sure-"+q+"-"+string(rune('a'+i)), "sure-inv", date, q))
	}
	return out
}

func reverseTrades(in []sure.Trade) []sure.Trade {
	out := make([]sure.Trade, len(in))
	for i, r := range in {
		out[len(in)-1-i] = r
	}
	return out
}

func bothOrders(rows []sure.Trade) map[string][]sure.Trade {
	return map[string][]sure.Trade{"forward": rows, "reverse": reverseTrades(rows)}
}

// Scenario A: the early check and take must agree. Rows 2.2, 2, 2; a-1 and
// a-2 both want 2.2. a-1 takes the exact row, a-2 is ambiguous (2 and 2), so
// the account blocks before any create, including the earlier a-0.
func TestGuardScenarioANoCreateAtAll(t *testing.T) {
	for name, list := range bothOrders(guardRows(t, "2026-12-05", "2.2", "2", "2")) {
		st := newWFStore()
		gs := newGuardSure()
		gs.existing["sure-inv"] = list
		deps := wfDeps(gs.wfSure, st, wfExport(),
			wfBuy("a-0", "wf-inv", "2026-12-03", "5", "10"),
			wfBuy("a-1", "wf-inv", "2026-12-05", "2.2", "10"),
			wfBuy("a-2", "wf-inv", "2026-12-05", "2.2", "10"))
		deps.Sure = gs
		sum := runWF(t, deps, false)
		if sum.Errors != 1 || sum.Created != 0 || len(gs.trades) != 0 || gs.writeCount() != 0 || st.dataWrites() != 0 {
			t.Fatalf("%s: errors=%d created=%d creates=%d sureWrites=%d stateWrites=%d, want 1,0,0,0,0",
				name, sum.Errors, sum.Created, len(gs.trades), gs.writeCount(), st.dataWrites())
		}
	}
}

// Scenario A in dry-run: the same single error, and no Sure or state writes.
func TestGuardScenarioADryRun(t *testing.T) {
	st := newWFStore()
	gs := newGuardSure()
	gs.existing["sure-inv"] = guardRows(t, "2026-12-05", "2.2", "2", "2")
	deps := wfDeps(gs.wfSure, st, wfExport(),
		wfBuy("a-0", "wf-inv", "2026-12-03", "5", "10"),
		wfBuy("a-1", "wf-inv", "2026-12-05", "2.2", "10"),
		wfBuy("a-2", "wf-inv", "2026-12-05", "2.2", "10"))
	deps.Sure = gs
	sum := runWF(t, deps, true)
	if sum.Errors != 1 || sum.Created != 0 || gs.writeCount() != 0 || st.dataWrites() != 0 {
		t.Fatalf("errors=%d created=%d sureWrites=%d stateWrites=%d, want 1,0,0,0", sum.Errors, sum.Created, gs.writeCount(), st.dataWrites())
	}
}

// Scenario B: Sure rows 2.2, 2.2, 2.21 with an exact 2.2 trade and a 2.4413
// trade. The result depends only on the processing order (date, source id),
// and the early check and the real run use the same order, so they agree.
//
// a-1 = 2.2, a-2 = 2.4413: a-1 takes one 2.2 row; 2.4413 then rounds to the
// other 2.2 and to 2.21, which is ambiguous. The account blocks before any
// create, in both reply orders.
//
// a-1 = 2.4413, a-2 = 2.2: the pending exact 2.2 reserves the 2.2 rows, so
// 2.4413 takes 2.21 and 2.2 takes a 2.2 row. No error, in both reply orders.
func TestGuardScenarioBOrderIsDeterministic(t *testing.T) {
	rows := guardRows(t, "2026-12-05", "2.2", "2.2", "2.21")
	for name, list := range bothOrders(rows) {
		st := newWFStore()
		gs := newGuardSure()
		gs.existing["sure-inv"] = list
		deps := wfDeps(gs.wfSure, st, wfExport(),
			wfBuy("a-0", "wf-inv", "2026-12-03", "5", "10"),
			wfBuy("a-1", "wf-inv", "2026-12-05", "2.2", "10"),
			wfBuy("a-2", "wf-inv", "2026-12-05", "2.4413", "10"))
		deps.Sure = gs
		sum := runWF(t, deps, false)
		if sum.Errors != 1 || len(gs.trades) != 0 || st.dataWrites() != 0 {
			t.Fatalf("%s exact-first: errors=%d creates=%d stateWrites=%d, want 1,0,0", name, sum.Errors, len(gs.trades), st.dataWrites())
		}
	}
	for name, list := range bothOrders(rows) {
		st := newWFStore()
		gs := newGuardSure()
		gs.existing["sure-inv"] = list
		deps := wfDeps(gs.wfSure, st, wfExport(),
			wfBuy("a-1", "wf-inv", "2026-12-05", "2.4413", "10"),
			wfBuy("a-2", "wf-inv", "2026-12-05", "2.2", "10"))
		deps.Sure = gs
		sum := runWF(t, deps, false)
		if sum.Errors != 0 || sum.Created != 0 {
			t.Fatalf("%s rounded-first: errors=%d created=%d, want 0,0", name, sum.Errors, sum.Created)
		}
		if e, _ := st.entity(sourceWealthfolio, entityTrade, "a-1"); e.SureID != "sure-2.21-c" {
			t.Errorf("%s: a-1 (2.4413) seeded %q, want the 2.21 row", name, e.SureID)
		}
	}
}

// The case the old early check blocked wrongly: rows 2.2 and 2.21, requests
// 2.2001 and 2.4413. take gives a unique correct assignment, so nothing blocks.
func TestGuardUniqueAssignmentNotBlocked(t *testing.T) {
	st := newWFStore()
	gs := newGuardSure()
	gs.existing["sure-inv"] = guardRows(t, "2026-12-05", "2.2", "2.21")
	deps := wfDeps(gs.wfSure, st, wfExport(),
		wfBuy("a-1", "wf-inv", "2026-12-05", "2.2001", "10"),
		wfBuy("a-2", "wf-inv", "2026-12-05", "2.4413", "10"))
	deps.Sure = gs
	sum := runWF(t, deps, false)
	if sum.Errors != 0 || sum.Created != 0 {
		t.Fatalf("errors=%d created=%d, want 0,0", sum.Errors, sum.Created)
	}
	if e, _ := st.entity(sourceWealthfolio, entityTrade, "a-1"); e.SureID != "sure-2.2-a" {
		t.Errorf("a-1 (2.2001) seeded %q, want the 2.2 row", e.SureID)
	}
	if e, _ := st.entity(sourceWealthfolio, entityTrade, "a-2"); e.SureID != "sure-2.21-b" {
		t.Errorf("a-2 (2.4413) seeded %q, want the 2.21 row", e.SureID)
	}
}

// An exact row wins even with several rounded rows present.
func TestGuardExactWinsAmongRoundedRows(t *testing.T) {
	for name, list := range bothOrders(guardRows(t, "2026-12-05", "2.4413", "2.21", "2.2")) {
		st := newWFStore()
		gs := newGuardSure()
		gs.existing["sure-inv"] = list
		deps := wfDeps(gs.wfSure, st, wfExport(), wfBuy("a-1", "wf-inv", "2026-12-05", "2.4413", "10"))
		deps.Sure = gs
		sum := runWF(t, deps, false)
		if sum.Errors != 0 || sum.Created != 0 {
			t.Fatalf("%s: errors=%d created=%d, want 0,0", name, sum.Errors, sum.Created)
		}
		if e, _ := st.entity(sourceWealthfolio, entityTrade, "a-1"); e.SureID != "sure-2.4413-a" {
			t.Errorf("%s: seeded %q, want the exact row", name, e.SureID)
		}
	}
}

// Cash path: two Sure deposits (100.0 and 100.00) both match a 100.004 request
// only by rounding. The cash scope blocks with one error and nothing is
// created for the request.
func TestGuardAmbiguousCashFailsClosed(t *testing.T) {
	buf := captureLog(t)
	st := newWFStore()
	cs := &cashSure{guardSure: newGuardSure(), txs: map[string][]sure.Transaction{}}
	cs.txs["sure-inv"] = []sure.Transaction{
		cashTx("tx-a", "2026-12-03", "income", "100.0"),
		cashTx("tx-b", "2026-12-03", "income", "100.00"),
	}
	deps := wfDeps(cs.wfSure, st, wfExport(), wfTransfer("d-1", "wf-inv", "DEPOSIT", "2026-12-03", "100.004"))
	deps.Sure = cs
	sum := runWF(t, deps, false)
	if sum.Errors != 1 || sum.Created != 0 || len(cs.trades) != 0 || st.dataWrites() != 0 {
		t.Fatalf("errors=%d created=%d creates=%d stateWrites=%d, want 1,0,0,0", sum.Errors, sum.Created, len(cs.trades), st.dataWrites())
	}
	if out := buf.String(); !strings.Contains(out, "entity=cash_trade") || strings.Contains(out, "entity=trade ") {
		t.Fatalf("log label for a cash request: %s", out)
	}
}
