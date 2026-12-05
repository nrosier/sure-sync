package syncer

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"sure-sync/internal/actual"
	"sure-sync/internal/domain"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
)

// testStart is the start_date used by the transaction tests.
const testStart = "2026-12-01"

// txUpdate is one recorded UpdateTransaction call.
type txUpdate struct {
	id  string
	req sure.TransactionRequest
}

// txSure embeds the engine_test fakeSure for the list endpoints and the
// non-transaction writes. It records transaction writes and can fail creates
// by external_id and deletes by error.
type txSure struct {
	*fakeSure
	mu        sync.Mutex
	creates   []sure.TransactionRequest
	updates   []txUpdate
	deletes   []string
	createErr map[string]error
	deleteErr error
}

func newTxSure() *txSure {
	return &txSure{fakeSure: sureWithAccount("sure-acc"), createErr: map[string]error{}}
}

func (s *txSure) CreateTransaction(_ context.Context, req sure.TransactionRequest) (*sure.Transaction, error) {
	s.fakeSure.write("CreateTransaction")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.creates = append(s.creates, req)
	if err := s.createErr[req.ExternalID]; err != nil {
		return nil, err
	}
	return &sure.Transaction{ID: "sure-" + strings.TrimPrefix(req.ExternalID, "actual:")}, nil
}

func (s *txSure) UpdateTransaction(_ context.Context, id string, req sure.TransactionRequest) (*sure.Transaction, error) {
	s.fakeSure.write("UpdateTransaction")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updates = append(s.updates, txUpdate{id: id, req: req})
	return &sure.Transaction{ID: id}, nil
}

func (s *txSure) DeleteTransaction(_ context.Context, id string) error {
	s.fakeSure.write("DeleteTransaction")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deletes = append(s.deletes, id)
	return s.deleteErr
}

// txStore is an in-memory Store. It counts every write method it receives and
// records the upserts and deletions.
type txStore struct {
	mu      sync.Mutex
	entries []state.Entity
	writes  int
	upserts []state.Entity
	marked  []string
}

func (f *txStore) countWrite() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
}

func (f *txStore) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes
}

func (f *txStore) GetEntity(source, entityType, sourceID string) (state.Entity, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.entries {
		if e.Source == source && e.EntityType == entityType && e.SourceID == sourceID {
			return e, true, nil
		}
	}
	return state.Entity{}, false, nil
}

func (f *txStore) UpsertEntity(e state.Entity) error {
	f.countWrite()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upserts = append(f.upserts, e)
	for i, old := range f.entries {
		if old.Source == e.Source && old.EntityType == e.EntityType && old.SourceID == e.SourceID {
			f.entries[i] = e
			return nil
		}
	}
	f.entries = append(f.entries, e)
	return nil
}

func (f *txStore) MarkDeleted(source, entityType, sourceID string, _ time.Time) error {
	f.countWrite()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.marked = append(f.marked, sourceID)
	for i, e := range f.entries {
		if e.Source == source && e.EntityType == entityType && e.SourceID == sourceID {
			f.entries[i].IsDeleted = true
		}
	}
	return nil
}

func (f *txStore) ListEntities(source, entityType string, includeDeleted bool) ([]state.Entity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []state.Entity
	for _, e := range f.entries {
		if e.Source != source || e.EntityType != entityType {
			continue
		}
		if e.IsDeleted && !includeDeleted {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

func (f *txStore) StartRun(time.Time) (int64, error) {
	f.countWrite()
	return 1, nil
}

func (f *txStore) FinishRun(int64, string, state.Counts, string) error {
	f.countWrite()
	return nil
}

func (f *txStore) GetPair(string, string) (state.Pair, bool, error) {
	return state.Pair{}, false, nil
}

func (f *txStore) UpsertPair(state.Pair) error {
	f.countWrite()
	return nil
}

func (f *txStore) MarkPairDeleted(string, string) error {
	f.countWrite()
	return nil
}

func (f *txStore) ListPairs(string, bool) ([]state.Pair, error) {
	return nil, nil
}

// txStr returns a pointer to s, for the optional Actual fields.
func txStr(s string) *string { return &s }

// txRow is a plain top-level Actual transaction with no payee, category, or
// notes. Amount is in integer cents.
func txRow(id, account string, cents int64, date string) actual.Transaction {
	return actual.Transaction{ID: id, AccountID: txStr(account), Account: txStr(account), Amount: cents, Date: date}
}

// txExport is a budget with one mapped and one unmapped account and the rows.
func txExport(rows ...actual.Transaction) actual.Export {
	f := false
	name := func(s string) *string { return &s }
	return actual.Export{
		Version: 1,
		Status:  "ok",
		Accounts: []actual.Account{
			{ID: "acc-mapped", Name: name("Mapped"), Closed: &f, OffBudget: &f},
			{ID: "acc-unmapped", Name: name("Unmapped"), Closed: &f, OffBudget: &f},
		},
		Preferences:  &actual.Preferences{DefaultCurrencyCode: "EUR"},
		Transactions: rows,
	}
}

// txStored is a sync_entities row for a standard transaction.
func txStored(id, sureID, hash string, deleted bool) state.Entity {
	return state.Entity{
		Source:       sourceActual,
		EntityType:   entityTransaction,
		SourceID:     id,
		SureID:       sureID,
		PayloadHash:  hash,
		IsDeleted:    deleted,
		LastSyncedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}
}

// expectedStdHash returns the payload hash the stage computes for a mapped
// standard transaction on the mapped account with the given cents and date.
func expectedStdHash(t *testing.T, id string, cents int64, date string) string {
	t.Helper()
	nature := domain.NatureIncome
	if cents < 0 {
		nature = domain.NatureExpense
	}
	dt := domain.Transaction{
		Source:          sourceActual,
		SourceID:        id,
		AccountSourceID: "acc-mapped",
		Amount:          decimal.New(cents, -2).Abs(),
		Nature:          nature,
		Currency:        "EUR",
		Date:            date,
	}
	req, err := sure.MapTransaction(dt, sure.Resolver{
		Accounts:   map[string]string{"acc-mapped": "sure-acc"},
		Categories: map[string]string{},
		Tags:       map[string]string{},
	})
	if err != nil {
		t.Fatalf("map expected request: %v", err)
	}
	h, err := sure.Hash(req)
	if err != nil {
		t.Fatalf("hash expected request: %v", err)
	}
	return h
}

// runStandard runs only the transactions stage and fails the test on a fatal
// error.
func runStandard(t *testing.T, fs *txSure, st *txStore, export actual.Export, dryRun bool) Summary {
	t.Helper()
	e := New(Deps{
		Reader:     &fakeReader{export: export},
		Sure:       fs,
		Store:      st,
		AccountMap: map[string]string{"acc-mapped": "sure-acc"},
		StartDate:  testStart,
	})
	withStages(e, stage{name: "transactions", run: syncStandardTransactions})
	sum, err := e.Run(context.Background(), dryRun)
	if err != nil {
		t.Fatalf("Run error = %v, want nil", err)
	}
	return sum
}

func TestCaseABCDStandard(t *testing.T) {
	fs := newTxSure()
	st := &txStore{entries: []state.Entity{
		txStored("tx-b", "sure-tx-b", expectedStdHash(t, "tx-b", -1000, "2026-12-02"), false),
		txStored("tx-c", "sure-tx-c", "stale-hash", false),
		txStored("tx-d", "sure-tx-d", "old-hash", false),
	}}
	export := txExport(
		txRow("tx-a", "acc-mapped", -500, "2026-12-02"),
		txRow("tx-b", "acc-mapped", -1000, "2026-12-02"),
		txRow("tx-c", "acc-mapped", -2000, "2026-12-03"),
	)

	sum := runStandard(t, fs, st, export, false)

	if len(fs.creates) != 1 || fs.creates[0].ExternalID != "actual:tx-a" {
		t.Errorf("creates = %+v, want one create for actual:tx-a", fs.creates)
	}
	if len(fs.updates) != 1 || fs.updates[0].id != "sure-tx-c" {
		t.Errorf("updates = %+v, want one update of sure-tx-c", fs.updates)
	}
	if len(fs.deletes) != 1 || fs.deletes[0] != "sure-tx-d" {
		t.Errorf("deletes = %v, want [sure-tx-d]", fs.deletes)
	}
	if n := fs.writeCount(); n != 3 {
		t.Errorf("sure write calls = %d, want 3 (one create, one update, one delete)", n)
	}
	if len(st.marked) != 1 || st.marked[0] != "tx-d" {
		t.Errorf("marked deleted = %v, want [tx-d]", st.marked)
	}
	if sum.Created != 1 || sum.Updated != 1 || sum.Deleted != 1 || sum.Errors != 0 {
		t.Errorf("summary created=%d updated=%d deleted=%d errors=%d, want 1 1 1 0",
			sum.Created, sum.Updated, sum.Deleted, sum.Errors)
	}
}

func TestStartDateBoundaryExcluded(t *testing.T) {
	fs := newTxSure()
	st := &txStore{}
	export := txExport(txRow("tx-edge", "acc-mapped", -500, testStart))

	sum := runStandard(t, fs, st, export, false)

	if n := fs.writeCount(); n != 0 {
		t.Errorf("sure write calls = %d, want 0 for a row on start_date", n)
	}
	if sum.Created != 0 || sum.Updated != 0 || sum.Deleted != 0 {
		t.Errorf("summary = %+v, want no changes", sum)
	}
}

// A stored row now dated on start_date is counted in the starting valuation,
// so its synced copy is deleted (case D); keeping it would count it twice.
func TestStartDateBoundaryStoredRowDeleted(t *testing.T) {
	fs := newTxSure()
	st := &txStore{entries: []state.Entity{txStored("tx-edge", "sure-tx-edge", "x", false)}}
	export := txExport(txRow("tx-edge", "acc-mapped", -500, testStart))

	sum := runStandard(t, fs, st, export, false)

	if len(fs.deletes) != 1 || fs.deletes[0] != "sure-tx-edge" {
		t.Errorf("deletes = %v, want [sure-tx-edge]", fs.deletes)
	}
	if len(fs.creates) != 0 || len(fs.updates) != 0 {
		t.Errorf("creates=%d updates=%d, want 0 and 0", len(fs.creates), len(fs.updates))
	}
	if sum.Deleted != 1 {
		t.Errorf("summary = %+v, want one delete", sum)
	}
}

func TestStartDateAfterIncluded(t *testing.T) {
	fs := newTxSure()
	st := &txStore{}
	export := txExport(txRow("tx-next", "acc-mapped", -500, "2026-12-02"))

	sum := runStandard(t, fs, st, export, false)

	if len(fs.creates) != 1 {
		t.Fatalf("creates = %d, want 1 for a row one day after start_date", len(fs.creates))
	}
	if sum.Created != 1 {
		t.Errorf("Created = %d, want 1", sum.Created)
	}
}

func TestDeleteTreats404AsDone(t *testing.T) {
	fs := newTxSure()
	fs.deleteErr = &sure.APIError{Status: 404, Method: "DELETE", Path: "/api/v1/transactions/x"}
	st := &txStore{entries: []state.Entity{txStored("tx-g", "sure-tx-g", "x", false)}}

	sum := runStandard(t, fs, st, txExport(), false)

	if len(fs.deletes) != 1 || fs.deletes[0] != "sure-tx-g" {
		t.Errorf("deletes = %v, want [sure-tx-g]", fs.deletes)
	}
	if len(st.marked) != 1 || st.marked[0] != "tx-g" {
		t.Errorf("marked deleted = %v, want [tx-g] after a 404", st.marked)
	}
	if sum.Deleted != 1 || sum.Errors != 0 {
		t.Errorf("Deleted = %d, Errors = %d, want 1 and 0", sum.Deleted, sum.Errors)
	}
}

func TestItemErrorWritesNoState(t *testing.T) {
	fs := newTxSure()
	fs.createErr["actual:tx-1"] = errors.New("boom")
	st := &txStore{}
	export := txExport(
		txRow("tx-1", "acc-mapped", -100, "2026-12-02"),
		txRow("tx-2", "acc-mapped", -200, "2026-12-02"),
	)

	sum := runStandard(t, fs, st, export, false)

	if len(fs.creates) != 2 {
		t.Errorf("creates attempted = %d, want 2 (the run continues)", len(fs.creates))
	}
	if len(st.upserts) != 1 || st.upserts[0].SourceID != "tx-2" || st.upserts[0].SureID != "sure-tx-2" {
		t.Errorf("upserts = %+v, want one upsert for tx-2 only", st.upserts)
	}
	if sum.Errors != 1 {
		t.Errorf("Errors = %d, want 1", sum.Errors)
	}
	if sum.Created != 1 {
		t.Errorf("Created = %d, want 1", sum.Created)
	}
}

func TestUnmappedAccountNeverDeleted(t *testing.T) {
	fs := newTxSure()
	st := &txStore{entries: []state.Entity{txStored("tx-u", "sure-tx-u", "x", false)}}
	export := txExport(
		txRow("tx-u", "acc-unmapped", -300, "2026-12-02"),
		txRow("tx-m", "acc-mapped", -400, "2026-12-02"),
	)

	sum := runStandard(t, fs, st, export, false)

	if len(fs.deletes) != 0 {
		t.Errorf("deletes = %v, want none for an unmapped account", fs.deletes)
	}
	if len(st.marked) != 0 {
		t.Errorf("marked deleted = %v, want none", st.marked)
	}
	if len(fs.creates) != 1 || fs.creates[0].ExternalID != "actual:tx-m" {
		t.Errorf("creates = %+v, want only the mapped row", fs.creates)
	}
	if sum.Skipped < 1 {
		t.Errorf("Skipped = %d, want at least 1 for the unmapped account", sum.Skipped)
	}
}

func TestExternalIDFormat(t *testing.T) {
	fs := newTxSure()
	st := &txStore{}

	runStandard(t, fs, st, txExport(txRow("tx-x", "acc-mapped", -500, "2026-12-02")), false)

	if len(fs.creates) != 1 {
		t.Fatalf("creates = %d, want 1", len(fs.creates))
	}
	if got := fs.creates[0].ExternalID; got != "actual:tx-x" {
		t.Errorf("ExternalID = %q, want %q", got, "actual:tx-x")
	}
}

func TestPatchBodyHasNoExternalID(t *testing.T) {
	fs := newTxSure()
	st := &txStore{entries: []state.Entity{txStored("tx-p", "sure-tx-p", "stale-hash", false)}}

	runStandard(t, fs, st, txExport(txRow("tx-p", "acc-mapped", -500, "2026-12-02")), false)

	if len(fs.updates) != 1 {
		t.Fatalf("updates = %d, want 1", len(fs.updates))
	}
	if got := fs.updates[0].req.ExternalID; got != "" {
		t.Errorf("PATCH ExternalID = %q, want empty", got)
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	fs := newTxSure()
	st := &txStore{entries: []state.Entity{
		txStored("tx-b", "sure-tx-b", expectedStdHash(t, "tx-b", -1000, "2026-12-02"), false),
		txStored("tx-c", "sure-tx-c", "stale-hash", false),
		txStored("tx-d", "sure-tx-d", "old-hash", false),
	}}
	export := txExport(
		txRow("tx-a", "acc-mapped", -500, "2026-12-02"),
		txRow("tx-b", "acc-mapped", -1000, "2026-12-02"),
		txRow("tx-c", "acc-mapped", -2000, "2026-12-03"),
	)

	sum := runStandard(t, fs, st, export, true)

	if n := fs.writeCount(); n != 0 {
		t.Errorf("sure write calls = %d, want 0 in dry-run", n)
	}
	if n := st.writeCount(); n != 0 {
		t.Errorf("store write calls = %d, want 0 in dry-run", n)
	}
	if !sum.DryRun {
		t.Error("Summary.DryRun = false, want true")
	}
	if sum.Created != 1 || sum.Updated != 1 || sum.Deleted != 1 {
		t.Errorf("would-create=%d would-update=%d would-delete=%d, want 1 1 1",
			sum.Created, sum.Updated, sum.Deleted)
	}
}

func TestReappearedRowIsCreated(t *testing.T) {
	fs := newTxSure()
	st := &txStore{entries: []state.Entity{txStored("tx-r", "sure-old", "old-hash", true)}}

	runStandard(t, fs, st, txExport(txRow("tx-r", "acc-mapped", -500, "2026-12-02")), false)

	if len(fs.creates) != 1 || fs.creates[0].ExternalID != "actual:tx-r" {
		t.Errorf("creates = %+v, want one create for actual:tx-r", fs.creates)
	}
	if len(fs.updates) != 0 {
		t.Errorf("updates = %d, want 0 for a tombstoned row", len(fs.updates))
	}
	if len(st.upserts) != 1 || st.upserts[0].SureID != "sure-tx-r" {
		t.Errorf("upserts = %+v, want one upsert with the new Sure id", st.upserts)
	}
}

func TestInSyncWindow(t *testing.T) {
	cases := []struct {
		history, date string
		want          bool
	}{
		// Unset or equal history: strictly after start_date (unchanged rule).
		{"", "2026-01-01", false},
		{"", "2026-01-02", true},
		{"", "2025-06-01", false},
		{"2026-01-01", "2026-01-01", false},
		{"2026-01-01", "2026-01-02", true},
		// Earlier history: every row on or after it syncs as history.
		{"2025-01-01", "2024-12-31", false},
		{"2025-01-01", "2025-01-01", true},
		{"2025-01-01", "2025-06-01", true},
		{"2025-01-01", "2026-01-01", true},
		{"2025-01-01", "2026-01-02", true},
	}
	for _, c := range cases {
		rs := &runState{deps: Deps{StartDate: "2026-01-01", HistoryStartDate: c.history}}
		if got := rs.inSyncWindow(c.date); got != c.want {
			t.Errorf("history %q date %s: inSyncWindow = %v, want %v", c.history, c.date, got, c.want)
		}
	}
}
