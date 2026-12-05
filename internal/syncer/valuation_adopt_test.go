package syncer

import (
	"context"
	"errors"
	"testing"

	"github.com/shopspring/decimal"

	"sure-sync/internal/sure"
)

// valuationNotesForTest is the notes value sure.MapValuation sets.
const valuationNotesForTest = "sure-sync reconciliation"

// listingSure adds ListValuations to recordingSure.
type listingSure struct {
	*recordingSure
	vals   []sure.Valuation
	err    error
	listed int
}

func (l *listingSure) ListValuations(context.Context, string) ([]sure.Valuation, error) {
	l.listed++
	return l.vals, l.err
}

func newListingSure(vals ...sure.Valuation) *listingSure {
	return &listingSure{recordingSure: newRecordingSure("sure-acc"), vals: vals}
}

var valAccountMap = map[string]string{"acc-mapped": "sure-acc"}

func TestValuationAdoptsExistingSameAmount(t *testing.T) {
	ls := newListingSure(sure.Valuation{ID: "sure-val-old", AccountID: "sure-acc", Date: "2026-12-01", Amount: decimal.RequireFromString("-10"), Notes: valuationNotesForTest})
	ms := newMemStore()
	runEngine(t, balanceExport(-1000), ls, ms, valAccountMap, false)
	if n := ls.count("CreateValuation") + ls.count("UpdateValuation"); n != 0 {
		t.Fatalf("valuation writes = %d, want 0 (adopted)", n)
	}
	e, ok, _ := ms.GetEntity(sourceActual, entityValuation, "acc-mapped")
	if !ok || e.SureID != "sure-val-old" {
		t.Fatalf("state = %+v ok=%v, want seeded with sure-val-old", e, ok)
	}
	before := ls.fakeSure.writeCount()
	runEngine(t, balanceExport(-1000), ls, ms, valAccountMap, false)
	if d := ls.fakeSure.writeCount() - before; d != 0 {
		t.Fatalf("run 2 writes = %d, want 0 (case B)", d)
	}
}

func TestValuationAdoptsExistingDifferentAmountPatches(t *testing.T) {
	ls := newListingSure(sure.Valuation{ID: "sure-val-old", AccountID: "sure-acc", Date: "2026-12-01", Amount: decimal.RequireFromString("-7"), Notes: valuationNotesForTest})
	ms := newMemStore()
	runEngine(t, balanceExport(-1000), ls, ms, valAccountMap, false)
	if ls.count("CreateValuation") != 0 || ls.count("UpdateValuation") != 1 {
		t.Fatalf("create=%d update=%d, want 0 and 1", ls.count("CreateValuation"), ls.count("UpdateValuation"))
	}
	if e, _, _ := ms.GetEntity(sourceActual, entityValuation, "acc-mapped"); e.SureID != "sure-val-old" {
		t.Fatalf("stored SureID = %q, want sure-val-old", e.SureID)
	}
}

func TestValuationNeverAdoptsForeignValuation(t *testing.T) {
	ls := newListingSure(
		sure.Valuation{ID: "opening", AccountID: "sure-acc", Date: "2026-12-01", Amount: decimal.RequireFromString("-10"), Notes: ""},
		sure.Valuation{ID: "other-date", AccountID: "sure-acc", Date: "2024-12-03", Amount: decimal.RequireFromString("-10"), Notes: valuationNotesForTest},
	)
	runEngine(t, balanceExport(-1000), ls, newMemStore(), valAccountMap, false)
	if n := ls.count("CreateValuation"); n != 1 {
		t.Fatalf("CreateValuation = %d, want 1 (no sure-sync valuation on the start date)", n)
	}
}

func TestValuationListErrorFailsClosed(t *testing.T) {
	ls := newListingSure()
	ls.err = errors.New("boom")
	ms := newMemStore()
	e := New(Deps{Reader: &fakeReader{export: balanceExport(-1000)}, Sure: ls, Store: ms, AccountMap: valAccountMap, StartDate: "2026-12-01"})
	sum, err := e.Run(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if ls.count("CreateValuation") != 0 || sum.Errors != 1 {
		t.Fatalf("create=%d errors=%d, want 0 and 1", ls.count("CreateValuation"), sum.Errors)
	}
	if _, ok, _ := ms.GetEntity(sourceActual, entityValuation, "acc-mapped"); ok {
		t.Fatal("state written after a failed list")
	}
}

func TestValuationAdoptDryRunReadsOnly(t *testing.T) {
	ls := newListingSure(sure.Valuation{ID: "sure-val-old", AccountID: "sure-acc", Date: "2026-12-01", Amount: decimal.RequireFromString("-10"), Notes: valuationNotesForTest})
	ms := newMemStore()
	runEngine(t, balanceExport(-1000), ls, ms, valAccountMap, true)
	if ls.listed == 0 {
		t.Error("dry-run did not read valuations")
	}
	if ls.fakeSure.writeCount() != 0 || ms.fakeStore.writeCount() != 0 {
		t.Fatalf("dry-run wrote: sure=%d state=%d", ls.fakeSure.writeCount(), ms.fakeStore.writeCount())
	}
}

func TestShortIDKeepsEightChars(t *testing.T) {
	if got := shortID("03fbdf6b-34ae-4f7d-8ced-885a831a6728"); got != "03fbdf6b" {
		t.Fatalf("shortID = %q, want 03fbdf6b", got)
	}
	if got := shortID("acc-1"); got != "acc-1" {
		t.Fatalf("shortID = %q, want acc-1", got)
	}
}
