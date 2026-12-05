package syncer

import (
	"testing"

	"sure-sync/internal/actual"
	"sure-sync/internal/wealthfolio"
)

// hasSureTx reports whether the mock still holds a transaction with this id.
func hasSureTx(m *integSureMock, id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.txs[id]
	return ok
}

// A stored pair W/bank-i has both legs in the window. W is then re-dated onto
// start_date while bank-i stays in the window. Pass 1 skips W (its own date is
// outside the window); pass 2 matches it to bank-i and keeps the pair. bank-i
// must not also be POSTed as a plain row: exactly one Sure record carries the
// bank leg, and runs 2 and 3 send no transaction writes.
func TestHistoryWFPairTransferRedatedToStartDateBankRowNotPosted(t *testing.T) {
	export := histExport()
	export.Transactions = append(export.Transactions, histRow("bank-i", integActualAccountA, -25000, "2026-01-03"))
	mock := integWFMock()
	h := newHistWFTransferHarness(t, mock, export, []wealthfolio.Activity{keepOnlyTransfer("W", "2026-01-02")})
	h.run(false)
	pairs, err := h.store.ListPairs(sourceWealthfolio, false)
	if err != nil || len(pairs) != 1 || pairs[0].LegBSourceID != "bank-i" {
		t.Fatalf("run 1 pairs = %+v (err %v), want W/bank-i", pairs, err)
	}
	stored := pairs[0]
	mock.takeMutations()

	h.engine.deps.WFReader = &fakeWFReader{rows: []wealthfolio.Activity{keepOnlyTransfer("W", histStart)}}
	for run := 2; run <= 3; run++ {
		h.run(false)
		muts := mock.takeMutations()
		if n := txWrites(muts); n != 0 {
			t.Fatalf("run %d sent %d transaction writes, want 0: %+v", run, n, muts)
		}
		if n := countExternalID(mock, "actual:bank-i"); n != 0 {
			t.Fatalf("run %d: bank-i was also POSTed as a plain row (%d)", run, n)
		}
		pairs, err = h.store.ListPairs(sourceWealthfolio, false)
		if err != nil || len(pairs) != 1 || pairs[0].SureIDA != stored.SureIDA || pairs[0].SureIDB != stored.SureIDB {
			t.Fatalf("run %d pairs = %+v (err %v), want the stored pair kept", run, pairs, err)
		}
	}
}

// Tie case. A stored pair W2/bank-i exists. bank-i is then re-dated onto
// start_date, and a same-amount transfer W1 and bank row bank-s also sit on
// start_date. Safe outcome: no plain Sure record for a start_date row (the
// starting valuation counts it), and a stored pair that is still live in state
// still has both of its Sure legs.
func TestHistoryWFTieStoredPairBankRowRedatedToStartDate(t *testing.T) {
	export := histExport()
	export.Transactions = append(export.Transactions, histRow("bank-i", integActualAccountA, -25000, "2026-01-03"))
	mock := integWFMock()
	h := newHistWFTransferHarness(t, mock, export, []wealthfolio.Activity{keepOnlyTransfer("W2", "2026-01-02")})
	h.run(false)
	if pairs, _ := h.store.ListPairs(sourceWealthfolio, false); len(pairs) != 1 {
		t.Fatalf("run 1 pairs = %+v, want 1", pairs)
	}
	mock.takeMutations()

	idx := h.reader.indexOf(t, "bank-i")
	txs := append([]actual.Transaction(nil), h.reader.export.Transactions...)
	txs[idx].Date = histStart
	txs = append(txs, histRow("bank-s", integActualAccountA, -25000, histStart))
	h.reader.export.Transactions = txs
	h.engine.deps.WFReader = &fakeWFReader{rows: []wealthfolio.Activity{
		keepOnlyTransfer("W1", histStart), keepOnlyTransfer("W2", histStart),
	}}

	for run := 2; run <= 3; run++ {
		h.run(false)
		mock.takeMutations()
		pairs, err := h.store.ListPairs(sourceWealthfolio, false)
		if err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		for _, p := range pairs {
			if !hasSureTx(mock, p.SureIDA) || !hasSureTx(mock, p.SureIDB) {
				t.Fatalf("run %d: pair %s is live in state but a Sure leg is missing", run, p.PairID)
			}
		}
		for _, id := range []string{"actual:bank-i", "actual:bank-s"} {
			if n := countExternalID(mock, id); n != 0 {
				t.Fatalf("run %d: %s has %d plain Sure records, want 0", run, id, n)
			}
		}
		t.Logf("run %d: %d live pairs", run, len(pairs))
	}
}
