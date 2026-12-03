package syncer

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"sure-sync/internal/actual"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
)

// pairSure embeds the engine_test fakeSure for the list endpoints and records
// every transaction write. createErr is keyed by external_id and deleteErr by
// the Sure id.
type pairSure struct {
	*fakeSure
	mu        sync.Mutex
	creates   []sure.TransactionRequest
	updates   []txUpdate
	deletes   []string
	createErr map[string]error
	deleteErr map[string]error
}

func newPairSure() *pairSure {
	return &pairSure{
		fakeSure: &fakeSure{accounts: []sure.Account{
			{ID: "sure-acc", Name: "Sure"},
			{ID: "sure-other", Name: "Sure other"},
			{ID: "sure-third", Name: "Sure third"},
		}},
		createErr: map[string]error{},
		deleteErr: map[string]error{},
	}
}

func (s *pairSure) CreateTransaction(_ context.Context, req sure.TransactionRequest) (*sure.Transaction, error) {
	s.fakeSure.write("CreateTransaction")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.creates = append(s.creates, req)
	if err := s.createErr[req.ExternalID]; err != nil {
		return nil, err
	}
	return &sure.Transaction{ID: "sure-" + strings.TrimPrefix(req.ExternalID, "actual:")}, nil
}

func (s *pairSure) UpdateTransaction(_ context.Context, id string, req sure.TransactionRequest) (*sure.Transaction, error) {
	s.fakeSure.write("UpdateTransaction")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updates = append(s.updates, txUpdate{id: id, req: req})
	return &sure.Transaction{ID: id}, nil
}

func (s *pairSure) DeleteTransaction(_ context.Context, id string) error {
	s.fakeSure.write("DeleteTransaction")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deletes = append(s.deletes, id)
	return s.deleteErr[id]
}

// pairStore is an in-memory sync_pairs table. It counts every pair and entity
// write. StartRun and FinishRun are not counted, so the counts show only data
// writes.
type pairStore struct {
	mu      sync.Mutex
	pairs   map[string]state.Pair
	upserts []state.Pair
	marked  []string
	writes  int
}

func newPairStore() *pairStore {
	return &pairStore{pairs: map[string]state.Pair{}}
}

func (f *pairStore) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes
}

func (f *pairStore) GetEntity(string, string, string) (state.Entity, bool, error) {
	return state.Entity{}, false, nil
}

func (f *pairStore) UpsertEntity(state.Entity) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	return nil
}

func (f *pairStore) MarkDeleted(string, string, string, time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	return nil
}

func (f *pairStore) ListEntities(string, string, bool) ([]state.Entity, error) {
	return nil, nil
}

func (f *pairStore) StartRun(time.Time) (int64, error) { return 1, nil }

func (f *pairStore) FinishRun(int64, string, state.Counts, string) error { return nil }

func (f *pairStore) GetPair(_ string, pairID string) (state.Pair, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.pairs[pairID]
	return p, ok, nil
}

func (f *pairStore) UpsertPair(p state.Pair) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	f.upserts = append(f.upserts, p)
	f.pairs[p.PairID] = p
	return nil
}

func (f *pairStore) MarkPairDeleted(_ string, pairID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	f.marked = append(f.marked, pairID)
	p := f.pairs[pairID]
	p.IsDeleted = true
	f.pairs[pairID] = p
	return nil
}

func (f *pairStore) ListPairs(_ string, includeDeleted bool) ([]state.Pair, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []state.Pair
	for _, p := range f.pairs {
		if p.IsDeleted && !includeDeleted {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

// pairExport is a budget with mapped, unmapped, and third-mapped accounts.
func pairExport(rows ...actual.Transaction) actual.Export {
	f := false
	name := func(s string) *string { return &s }
	acct := func(id, label string) actual.Account {
		return actual.Account{ID: id, Name: name(label), Closed: &f, OffBudget: &f}
	}
	return actual.Export{
		Version: 1,
		Status:  "ok",
		Accounts: []actual.Account{
			acct("acc-mapped", "Mapped"),
			acct("acc-other", "Other"),
			acct("acc-third", "Third"),
			acct("acc-unmapped", "Unmapped"),
		},
		Preferences:  &actual.Preferences{DefaultCurrencyCode: "EUR"},
		Transactions: rows,
	}
}

// linkedRows returns the two legs of one transfer, ids pair-a and pair-b. Leg A
// is the outflow (expense) and leg B the inflow (income). Each points at the
// other through transfer_id.
func linkedRows(accA, accB string, cents int64, dateA, dateB string) []actual.Transaction {
	a := txRow("pair-a", accA, -cents, dateA)
	a.TransferID = txStr("pair-b")
	b := txRow("pair-b", accB, cents, dateB)
	b.TransferID = txStr("pair-a")
	return []actual.Transaction{a, b}
}

// runPairs runs only the transfer-pair stage and fails the test on a fatal error.
func runPairs(t *testing.T, fs *pairSure, st *pairStore, export actual.Export, dryRun bool) Summary {
	t.Helper()
	e := New(Deps{
		Reader: &fakeReader{export: export},
		Sure:   fs,
		Store:  st,
		AccountMap: map[string]string{
			"acc-mapped": "sure-acc",
			"acc-other":  "sure-other",
			"acc-third":  "sure-third",
		},
		StartDate: testStart,
	})
	withStages(e, stage{name: "transfer_pairs", run: syncTransferPairs})
	sum, err := e.Run(context.Background(), dryRun)
	if err != nil {
		t.Fatalf("Run error = %v, want nil", err)
	}
	return sum
}

// seedPair is a stored, live pair for the pair-a and pair-b legs.
func seedPair(st *pairStore, hash, accA, accB string) {
	st.pairs["pair-a"] = state.Pair{
		Source:       sourceActual,
		PairID:       "pair-a",
		LegASourceID: "pair-a",
		LegBSourceID: "pair-b",
		SureIDA:      "sure-pair-a",
		SureIDB:      "sure-pair-b",
		AccountA:     accA,
		AccountB:     accB,
		PayloadHash:  hash,
	}
}

func TestPairCreatesBothLegsWithCrossReference(t *testing.T) {
	fs := newPairSure()
	st := newPairStore()
	sum := runPairs(t, fs, st, pairExport(linkedRows("acc-mapped", "acc-other", 5000, "2026-12-05", "2026-12-05")...), false)

	if len(fs.creates) != 2 {
		t.Fatalf("creates = %d, want 2", len(fs.creates))
	}
	if fs.creates[0].ExternalID != "actual:pair-a" || fs.creates[0].TransferAccountID != "sure-other" {
		t.Errorf("leg A create = %+v, want external pair-a and transfer sure-other", fs.creates[0])
	}
	if fs.creates[1].ExternalID != "actual:pair-b" || fs.creates[1].TransferAccountID != "sure-acc" {
		t.Errorf("leg B create = %+v, want external pair-b and transfer sure-acc", fs.creates[1])
	}
	if len(st.upserts) != 1 {
		t.Fatalf("upserts = %d, want 1", len(st.upserts))
	}
	got := st.upserts[0]
	if got.SureIDA != "sure-pair-a" || got.SureIDB != "sure-pair-b" {
		t.Errorf("stored sure ids = %s/%s, want sure-pair-a/sure-pair-b", got.SureIDA, got.SureIDB)
	}
	if got.AccountA != "sure-acc" || got.AccountB != "sure-other" {
		t.Errorf("stored accounts = %s/%s, want sure-acc/sure-other", got.AccountA, got.AccountB)
	}
	if got.PayloadHash == "" {
		t.Error("stored hash is empty")
	}
	if sum.Created != 1 || sum.Errors != 0 {
		t.Errorf("summary created=%d errors=%d, want 1 and 0", sum.Created, sum.Errors)
	}
}

func TestPairHalfFailureCompensates(t *testing.T) {
	fs := newPairSure()
	fs.createErr["actual:pair-b"] = errors.New("boom")
	st := newPairStore()
	sum := runPairs(t, fs, st, pairExport(linkedRows("acc-mapped", "acc-other", 5000, "2026-12-05", "2026-12-05")...), false)

	if len(fs.deletes) != 1 || fs.deletes[0] != "sure-pair-a" {
		t.Errorf("deletes = %v, want [sure-pair-a] (compensating delete)", fs.deletes)
	}
	if len(st.upserts) != 0 {
		t.Errorf("upserts = %d, want 0 (no pair state)", len(st.upserts))
	}
	if sum.Errors != 1 {
		t.Errorf("errors = %d, want 1", sum.Errors)
	}
}

func TestPairCompensateFailureCountsError(t *testing.T) {
	fs := newPairSure()
	fs.createErr["actual:pair-b"] = errors.New("boom")
	fs.deleteErr["sure-pair-a"] = errors.New("boom")
	st := newPairStore()
	sum := runPairs(t, fs, st, pairExport(linkedRows("acc-mapped", "acc-other", 5000, "2026-12-05", "2026-12-05")...), false)

	if sum.Errors != 1 {
		t.Errorf("errors = %d, want 1", sum.Errors)
	}
	if len(st.upserts) != 0 {
		t.Errorf("upserts = %d, want 0 (no pair state)", len(st.upserts))
	}
}

func TestPairDeletedTogether(t *testing.T) {
	st := newPairStore()
	runPairs(t, newPairSure(), st, pairExport(linkedRows("acc-mapped", "acc-other", 5000, "2026-12-05", "2026-12-05")...), false)

	fs := newPairSure()
	fs.deleteErr["sure-pair-b"] = &sure.APIError{Status: http.StatusNotFound}
	sum := runPairs(t, fs, st, pairExport(), false)

	if len(fs.deletes) != 2 {
		t.Fatalf("deletes = %v, want both legs", fs.deletes)
	}
	if len(st.marked) != 1 || st.marked[0] != "pair-a" {
		t.Errorf("marked = %v, want [pair-a]", st.marked)
	}
	if sum.Deleted != 1 || sum.Errors != 0 {
		t.Errorf("summary deleted=%d errors=%d, want 1 and 0 (404 counts as done)", sum.Deleted, sum.Errors)
	}
}

func TestPairOneLegRemovedDeletesBoth(t *testing.T) {
	st := newPairStore()
	runPairs(t, newPairSure(), st, pairExport(linkedRows("acc-mapped", "acc-other", 5000, "2026-12-05", "2026-12-05")...), false)

	// Only leg A remains in the export, with its transfer_id now pointing at no row.
	fs := newPairSure()
	onlyA := txRow("pair-a", "acc-mapped", -5000, "2026-12-05")
	onlyA.TransferID = txStr("pair-b")
	runPairs(t, fs, st, pairExport(onlyA), false)

	if len(fs.deletes) != 2 {
		t.Fatalf("deletes = %v, want both stored legs", fs.deletes)
	}
	seen := map[string]bool{}
	for _, id := range fs.deletes {
		seen[id] = true
	}
	if !seen["sure-pair-a"] || !seen["sure-pair-b"] {
		t.Errorf("deletes = %v, want sure-pair-a and sure-pair-b", fs.deletes)
	}
}

func TestPairAmountChangePatchesBoth(t *testing.T) {
	st := newPairStore()
	runPairs(t, newPairSure(), st, pairExport(linkedRows("acc-mapped", "acc-other", 5000, "2026-12-05", "2026-12-05")...), false)
	oldHash := st.pairs["pair-a"].PayloadHash

	fs := newPairSure()
	sum := runPairs(t, fs, st, pairExport(linkedRows("acc-mapped", "acc-other", 6000, "2026-12-05", "2026-12-05")...), false)

	if len(fs.updates) != 2 {
		t.Fatalf("updates = %d, want 2", len(fs.updates))
	}
	if len(fs.creates) != 0 || len(fs.deletes) != 0 {
		t.Errorf("creates=%d deletes=%d, want 0 and 0", len(fs.creates), len(fs.deletes))
	}
	if st.pairs["pair-a"].PayloadHash == oldHash {
		t.Error("stored hash was not updated")
	}
	if sum.Updated != 1 {
		t.Errorf("updated = %d, want 1 (one pair)", sum.Updated)
	}
}

func TestPairAccountChangeRecreates(t *testing.T) {
	st := newPairStore()
	runPairs(t, newPairSure(), st, pairExport(linkedRows("acc-mapped", "acc-other", 5000, "2026-12-05", "2026-12-05")...), false)

	fs := newPairSure()
	runPairs(t, fs, st, pairExport(linkedRows("acc-third", "acc-other", 5000, "2026-12-05", "2026-12-05")...), false)

	if len(fs.updates) != 0 {
		t.Errorf("updates = %d, want 0 (account change is never patched)", len(fs.updates))
	}
	if len(fs.deletes) != 2 {
		t.Fatalf("deletes = %v, want both legs", fs.deletes)
	}
	if len(fs.creates) != 2 {
		t.Fatalf("creates = %d, want 2", len(fs.creates))
	}
	if fs.creates[0].AccountID != "sure-third" || fs.creates[0].TransferAccountID != "sure-other" {
		t.Errorf("recreated leg A = %+v, want account sure-third and transfer sure-other", fs.creates[0])
	}
	if st.pairs["pair-a"].AccountA != "sure-third" {
		t.Errorf("stored account A = %s, want sure-third", st.pairs["pair-a"].AccountA)
	}
}

func TestPairUnchangedSkips(t *testing.T) {
	st := newPairStore()
	runPairs(t, newPairSure(), st, pairExport(linkedRows("acc-mapped", "acc-other", 5000, "2026-12-05", "2026-12-05")...), false)
	writesBefore := st.writeCount()

	fs := newPairSure()
	runPairs(t, fs, st, pairExport(linkedRows("acc-mapped", "acc-other", 5000, "2026-12-05", "2026-12-05")...), false)

	if n := fs.fakeSure.writeCount(); n != 0 {
		t.Errorf("sure writes = %d, want 0", n)
	}
	if n := st.writeCount(); n != writesBefore {
		t.Errorf("store writes changed by %d, want 0", n-writesBefore)
	}
}

func TestPairBeforeStartDateSkipped(t *testing.T) {
	fs := newPairSure()
	st := newPairStore()
	// Leg A is dated on the start date, so the pair is not synced.
	sum := runPairs(t, fs, st, pairExport(linkedRows("acc-mapped", "acc-other", 5000, testStart, "2026-12-05")...), false)

	if n := fs.fakeSure.writeCount(); n != 0 {
		t.Errorf("sure writes = %d, want 0", n)
	}
	if len(st.upserts) != 0 {
		t.Errorf("upserts = %d, want 0", len(st.upserts))
	}
	if sum.Skipped < 1 {
		t.Errorf("skipped = %d, want at least 1", sum.Skipped)
	}
}

func TestPairUnmappedLegNeverCreatedOrDeleted(t *testing.T) {
	// Fresh pair with one leg in an unmapped account: nothing is created.
	fs := newPairSure()
	st := newPairStore()
	runPairs(t, fs, st, pairExport(linkedRows("acc-mapped", "acc-unmapped", 5000, "2026-12-05", "2026-12-05")...), false)
	if n := fs.fakeSure.writeCount(); n != 0 {
		t.Errorf("create sure writes = %d, want 0", n)
	}

	// Stored pair whose leg is now unmapped: it is still linked in the export,
	// so it is neither deleted nor patched.
	st2 := newPairStore()
	seedPair(st2, "old-hash", "sure-acc", "sure-other")
	fs2 := newPairSure()
	runPairs(t, fs2, st2, pairExport(linkedRows("acc-mapped", "acc-unmapped", 5000, "2026-12-05", "2026-12-05")...), false)
	if n := fs2.fakeSure.writeCount(); n != 0 {
		t.Errorf("stored unmapped pair sure writes = %d, want 0", n)
	}
	if st2.pairs["pair-a"].IsDeleted {
		t.Error("stored pair with an unmapped leg was marked deleted")
	}
}

func TestPairDryRunWritesNothing(t *testing.T) {
	fs := newPairSure()
	st := newPairStore()
	// A new pair to create, and a stored pair that is gone from the export.
	seedPair(st, "old-hash", "sure-acc", "sure-other")
	st.pairs["pair-x"] = state.Pair{Source: sourceActual, PairID: "pair-x", SureIDA: "sure-x-a", SureIDB: "sure-x-b", AccountA: "sure-acc", AccountB: "sure-other"}
	sum := runPairs(t, fs, st, pairExport(linkedRows("acc-mapped", "acc-other", 5000, "2026-12-05", "2026-12-05")...), true)

	if n := fs.fakeSure.writeCount(); n != 0 {
		t.Errorf("sure writes = %d, want 0", n)
	}
	if n := st.writeCount(); n != 0 {
		t.Errorf("store writes = %d, want 0", n)
	}
	if len(fs.creates)+len(fs.updates)+len(fs.deletes) != 0 {
		t.Error("dry-run recorded a transaction call")
	}
	// pair-a is stored with a stale hash (update) and pair-x is gone (delete).
	if sum.Updated != 1 || sum.Deleted != 1 || sum.Created != 0 {
		t.Errorf("summary created=%d updated=%d deleted=%d, want 0, 1, 1", sum.Created, sum.Updated, sum.Deleted)
	}
}

func TestPairPatchBodyHasNoTransferAccount(t *testing.T) {
	st := newPairStore()
	runPairs(t, newPairSure(), st, pairExport(linkedRows("acc-mapped", "acc-other", 5000, "2026-12-05", "2026-12-05")...), false)

	fs := newPairSure()
	runPairs(t, fs, st, pairExport(linkedRows("acc-mapped", "acc-other", 6000, "2026-12-05", "2026-12-05")...), false)

	if len(fs.updates) != 2 {
		t.Fatalf("updates = %d, want 2", len(fs.updates))
	}
	for _, u := range fs.updates {
		if u.req.TransferAccountID != "" {
			t.Errorf("patch to %s carries transfer_account_id", u.id)
		}
		if u.req.ExternalID != "" {
			t.Errorf("patch to %s carries external_id", u.id)
		}
	}
}
