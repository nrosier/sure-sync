package syncer

import (
	"reflect"
	"strings"
	"testing"

	"sure-sync/internal/actual"
	"sure-sync/internal/state"
)

// Both legs of the fixture transfer pair sit inside the sync window. The leg
// ids are synthetic. integLegKept is the leg that stays in the export.
const (
	integLegKept    = "txn-transfer-a"
	integLegDropped = "txn-transfer-b"
)

// hasTx reports whether the mock still holds the transaction.
func (m *integSureMock) hasTx(id string) bool {
	_, ok := m.txAmount(id)
	return ok
}

// tombstone marks one top-level transaction as tombstoned in the export.
func (r *integReader) tombstone(t *testing.T, id string) {
	t.Helper()
	idx := r.indexOf(t, id)
	txs := append([]actual.Transaction(nil), r.export.Transactions...)
	yes := true
	txs[idx].Tombstone = &yes
	r.export.Transactions = txs
}

// redate sets one top-level transaction's date and then drops every row dated
// before start_date, as the export helper does (it reads from start_date on).
func (r *integReader) redate(t *testing.T, id, date string) {
	t.Helper()
	idx := r.indexOf(t, id)
	var txs []actual.Transaction
	for i, tx := range r.export.Transactions {
		if i == idx {
			tx.Date = date
		}
		if tx.Date >= integStartDate {
			txs = append(txs, tx)
		}
	}
	r.export.Transactions = txs
}

// txMutations counts the mutating requests on transaction paths.
func txMutations(muts []integMutation) int {
	n := 0
	for _, m := range muts {
		if strings.HasPrefix(m.path, "/api/v1/transactions") {
			n++
		}
	}
	return n
}

// syncedPair runs the harness twice on the unchanged fixture, so the pair is
// stored, and returns the Sure ids of the kept and the dropped leg.
func syncedPair(t *testing.T, h *integHarness) (keptSureID, droppedSureID string) {
	t.Helper()
	h.run(false)
	h.run(false)
	h.mock.takeMutations()
	p, found, err := h.store.GetPair(sourceActual, integLegKept)
	if err != nil || !found {
		t.Fatalf("stored pair not found (err=%v)", err)
	}
	// The pair id is the smaller leg id, so leg A is the kept leg here.
	if p.LegASourceID != integLegKept {
		t.Fatal("fixture leg order changed")
	}
	return p.SureIDA, p.SureIDB
}

// assertNoDeadClaims fails when a live sync_entities transaction row points at
// a Sure id the mock no longer holds.
func assertNoDeadClaims(t *testing.T, h *integHarness) {
	t.Helper()
	entities, err := h.store.ListEntities(sourceActual, entityTransaction, false)
	if err != nil {
		t.Fatalf("list entities: %v", err)
	}
	for _, e := range entities {
		if !h.mock.hasTx(e.SureID) {
			t.Fatal("a live state row points at a Sure id that Sure has deleted")
		}
	}
}

// assertLegSurvives checks the surviving leg: its Sure record is live, state
// points at it, and the next run sends no transaction writes.
func assertLegSurvives(t *testing.T, h *integHarness, keptSureID, droppedSureID string) {
	t.Helper()
	if !h.mock.hasTx(keptSureID) {
		t.Fatal("the in-window leg's Sure record was deleted")
	}
	if h.mock.hasTx(droppedSureID) {
		t.Fatal("the removed leg's Sure record was not deleted")
	}
	e, found, err := h.store.GetEntity(sourceActual, entityTransaction, integLegKept)
	if err != nil || !found || e.IsDeleted {
		t.Fatalf("no live state row for the in-window leg (err=%v)", err)
	}
	if e.SureID != keptSureID {
		t.Fatal("the state row for the in-window leg does not hold the surviving Sure id")
	}
	assertNoDeadClaims(t, h)

	h.mock.takeMutations()
	sum := h.run(false)
	if sum.Created != 0 || sum.Updated != 0 || sum.Deleted != 0 {
		t.Fatalf("a later run wrote something: %s", sum)
	}
	if n := len(h.mock.takeMutations()); n != 0 {
		t.Fatalf("a later run sent %d mutating requests, want 0", n)
	}
	if !h.mock.hasTx(keptSureID) {
		t.Fatal("the in-window leg's Sure record is gone after a later run")
	}
}

// T1: the partner leg is re-dated before start_date, so it leaves the export
// and the stored pair is no longer linked.
func TestIntegrationPairLegOutOfWindowKeepsInWindowLeg(t *testing.T) {
	h := newIntegHarness(t, false)
	kept, dropped := syncedPair(t, h)

	h.reader.redate(t, integLegDropped, "2025-06-01")

	h.run(false)
	assertLegSurvives(t, h, kept, dropped)
}

// T2: the partner is tombstoned in the export.
func TestIntegrationPairPartnerTombstonedKeepsInWindowLeg(t *testing.T) {
	h := newIntegHarness(t, false)
	kept, dropped := syncedPair(t, h)

	h.reader.tombstone(t, integLegDropped)

	h.run(false)
	assertLegSurvives(t, h, kept, dropped)
}

// T3: after the removal run, no live state row points at a deleted Sure id,
// whichever leg is the one that goes.
func TestIntegrationPairRemovalLeavesNoDeadStateRows(t *testing.T) {
	for _, gone := range []string{integLegKept, integLegDropped} {
		h := newIntegHarness(t, false)
		syncedPair(t, h)

		h.reader.remove(t, gone)

		h.run(false)
		assertNoDeadClaims(t, h)
	}
}

// A leg re-dated onto start_date stays in the export and stays linked: the
// pair is ineligible and no transaction is written or deleted.
func TestIntegrationPairLegOnStartDateStaysUntouched(t *testing.T) {
	h := newIntegHarness(t, false)
	kept, dropped := syncedPair(t, h)

	h.reader.redate(t, integLegDropped, integStartDate)

	h.run(false)
	if n := txMutations(h.mock.takeMutations()); n != 0 {
		t.Fatalf("an ineligible but linked pair sent %d transaction writes, want 0", n)
	}
	if !h.mock.hasTx(kept) || !h.mock.hasTx(dropped) {
		t.Fatal("a linked, ineligible pair lost a Sure record")
	}
}

// stateSnapshot holds every state row a dry-run must leave alone.
type stateSnapshot struct {
	entities []state.Entity
	pairs    []state.Pair
	runs     int
}

func snapshotState(t *testing.T, h *integHarness) stateSnapshot {
	t.Helper()
	ents, err := h.store.ListEntities(sourceActual, entityTransaction, true)
	if err != nil {
		t.Fatalf("list entities: %v", err)
	}
	pairs, err := h.store.ListPairs(sourceActual, true)
	if err != nil {
		t.Fatalf("list pairs: %v", err)
	}
	return stateSnapshot{entities: ents, pairs: pairs, runs: integRowCount(t, h.dbPath, "sync_runs")}
}

// T4: a dry-run of the removal case creates nothing, deletes nothing, and
// writes no state.
func TestIntegrationPairLegRemovalDryRunWritesNothing(t *testing.T) {
	h := newIntegHarness(t, false)
	kept, dropped := syncedPair(t, h)
	h.reader.redate(t, integLegDropped, "2025-06-01")

	before := snapshotState(t, h)

	sum := h.run(true)
	if !sum.DryRun {
		t.Fatal("summary does not report dry-run")
	}
	if n := len(h.mock.takeMutations()); n != 0 {
		t.Fatalf("dry-run sent %d mutating requests, want 0", n)
	}
	if !h.mock.hasTx(kept) || !h.mock.hasTx(dropped) {
		t.Fatal("dry-run changed the Sure records")
	}
	if after := snapshotState(t, h); !reflect.DeepEqual(before, after) {
		t.Fatal("dry-run changed the state store")
	}
}
