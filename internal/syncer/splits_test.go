package syncer

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/shopspring/decimal"

	"sure-sync/internal/actual"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
)

// splitKid is one child line of a split parent in a test export.
type splitKid struct {
	id    string
	cents int64
}

// splitCall is one recorded CreateSplit or UpdateSplit call.
type splitCall struct {
	parentID string
	lines    []sure.SplitLine
}

// splitSure embeds txSure for the transaction writes and records the split
// writes. It keeps one ordered log of every write so tests can check order.
type splitSure struct {
	*txSure
	mu             sync.Mutex
	log            []string
	splitCreates   []splitCall
	splitUpdates   []splitCall
	splitDeletes   []string
	splitCreateErr error
	splitDeleteErr error
}

func newSplitSure() *splitSure {
	return &splitSure{txSure: newTxSure()}
}

func (s *splitSure) record(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log = append(s.log, name)
}

func (s *splitSure) calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.log...)
}

func (s *splitSure) CreateTransaction(ctx context.Context, req sure.TransactionRequest) (*sure.Transaction, error) {
	s.record("CreateTransaction")
	return s.txSure.CreateTransaction(ctx, req)
}

func (s *splitSure) UpdateTransaction(ctx context.Context, id string, req sure.TransactionRequest) (*sure.Transaction, error) {
	s.record("UpdateTransaction")
	return s.txSure.UpdateTransaction(ctx, id, req)
}

func (s *splitSure) DeleteTransaction(ctx context.Context, id string) error {
	s.record("DeleteTransaction")
	return s.txSure.DeleteTransaction(ctx, id)
}

func (s *splitSure) CreateSplit(_ context.Context, parentID string, lines []sure.SplitLine) ([]sure.Transaction, error) {
	s.record("CreateSplit")
	s.fakeSure.write("CreateSplit")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.splitCreates = append(s.splitCreates, splitCall{parentID: parentID, lines: lines})
	return nil, s.splitCreateErr
}

func (s *splitSure) UpdateSplit(_ context.Context, parentID string, lines []sure.SplitLine) (sure.Split, error) {
	s.record("UpdateSplit")
	s.fakeSure.write("UpdateSplit")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.splitUpdates = append(s.splitUpdates, splitCall{parentID: parentID, lines: lines})
	return sure.Split{}, nil
}

func (s *splitSure) DeleteSplit(_ context.Context, parentID string) error {
	s.record("DeleteSplit")
	s.fakeSure.write("DeleteSplit")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.splitDeletes = append(s.splitDeletes, parentID)
	return s.splitDeleteErr
}

// splitRow is an Actual split parent in the mapped account with the given
// children. Child amounts must sum to the parent amount, in cents.
func splitRow(id, account, date string, cents int64, kids ...splitKid) actual.Transaction {
	parent := actual.Transaction{
		ID: id, AccountID: txStr(account), Account: txStr(account),
		Amount: cents, Date: date, IsParent: boolp(true),
	}
	for _, k := range kids {
		parent.Subtransactions = append(parent.Subtransactions, actual.Transaction{
			ID: k.id, AccountID: txStr(account), Account: txStr(account),
			Amount: k.cents, Date: date, IsChild: boolp(true), ParentID: txStr(id),
		})
	}
	return parent
}

// splitStored is a sync_entities row for a split parent.
func splitStored(id, sureID, hash string) state.Entity {
	return state.Entity{
		Source:      sourceActual,
		EntityType:  entitySplit,
		SourceID:    id,
		SureID:      sureID,
		PayloadHash: hash,
	}
}

// runSplit runs only the split-parent stage and fails the test on a fatal
// error.
func runSplit(t *testing.T, fs *splitSure, st *txStore, export actual.Export, dryRun bool) Summary {
	t.Helper()
	e := New(Deps{
		Reader:     &fakeReader{export: export},
		Sure:       fs,
		Store:      st,
		AccountMap: map[string]string{"acc-mapped": "sure-acc"},
		StartDate:  testStart,
	})
	withStages(e, stage{name: "split_parents", run: syncSplitParents})
	sum, err := e.Run(context.Background(), dryRun)
	if err != nil {
		t.Fatalf("Run error = %v, want nil", err)
	}
	return sum
}

// runSplitExcluding is runSplit with the given category ids excluded. A child
// in an excluded category is dropped, which sets ChildrenExcluded on its parent.
func runSplitExcluding(t *testing.T, fs *splitSure, st *txStore, export actual.Export, excludeCategories ...string) Summary {
	t.Helper()
	e := New(Deps{
		Reader:            &fakeReader{export: export},
		Sure:              fs,
		Store:             st,
		AccountMap:        map[string]string{"acc-mapped": "sure-acc"},
		ExcludeCategories: excludeCategories,
		StartDate:         testStart,
	})
	withStages(e, stage{name: "split_parents", run: syncSplitParents})
	sum, err := e.Run(context.Background(), false)
	if err != nil {
		t.Fatalf("Run error = %v, want nil", err)
	}
	return sum
}

// firstRunHash syncs the export into a fresh store and returns the hash the
// stage stored for the split parent id. It avoids duplicating the hash logic.
func firstRunHash(t *testing.T, export actual.Export, id string) string {
	t.Helper()
	st := &txStore{}
	runSplit(t, newSplitSure(), st, export, false)
	for _, u := range st.upserts {
		if u.EntityType == entitySplit && u.SourceID == id {
			return u.PayloadHash
		}
	}
	t.Fatalf("no split upsert stored for parent %q", id)
	return ""
}

func equalCalls(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestSplitCreateOrder(t *testing.T) {
	fs := newSplitSure()
	st := &txStore{}
	export := txExport(splitRow("p1", "acc-mapped", "2026-12-05", -10000,
		splitKid{"k1", -6000}, splitKid{"k2", -4000}))

	sum := runSplit(t, fs, st, export, false)

	if got, want := fs.calls(), []string{"CreateTransaction", "CreateSplit"}; !equalCalls(got, want) {
		t.Fatalf("call order = %v, want %v", got, want)
	}
	if len(fs.splitCreates) != 1 || fs.splitCreates[0].parentID != "sure-p1" {
		t.Fatalf("CreateSplit parent = %+v, want sure-p1", fs.splitCreates)
	}
	if len(st.upserts) != 1 {
		t.Fatalf("upserts = %d, want 1", len(st.upserts))
	}
	u := st.upserts[0]
	if u.EntityType != entitySplit || u.SourceID != "p1" || u.SureID != "sure-p1" {
		t.Fatalf("stored entity = %+v, want split p1 with sure parent sure-p1", u)
	}
	if sum.Created != 1 || sum.Errors != 0 {
		t.Fatalf("summary = %+v, want created 1 and no errors", sum)
	}
}

func TestSplitChildEditRepatches(t *testing.T) {
	h1 := firstRunHash(t, txExport(splitRow("p1", "acc-mapped", "2026-12-05", -10000,
		splitKid{"k1", -6000}, splitKid{"k2", -4000})), "p1")

	fs := newSplitSure()
	st := &txStore{entries: []state.Entity{splitStored("p1", "sure-p1", h1)}}
	export := txExport(splitRow("p1", "acc-mapped", "2026-12-05", -10000,
		splitKid{"k1", -7000}, splitKid{"k2", -3000}))

	sum := runSplit(t, fs, st, export, false)

	if got, want := fs.calls(), []string{"UpdateTransaction", "UpdateSplit"}; !equalCalls(got, want) {
		t.Fatalf("calls = %v, want %v (no duplicate create)", got, want)
	}
	if len(fs.splitUpdates) != 1 || fs.splitUpdates[0].parentID != "sure-p1" {
		t.Fatalf("UpdateSplit = %+v, want one call on sure-p1", fs.splitUpdates)
	}
	lines := fs.splitUpdates[0].lines
	if len(lines) != 2 || !lines[0].Amount.Equal(decimal.New(7000, -2)) || !lines[1].Amount.Equal(decimal.New(3000, -2)) {
		t.Fatalf("UpdateSplit lines = %+v, want 70.00 and 30.00", lines)
	}
	if len(st.upserts) != 1 || st.upserts[0].PayloadHash == h1 {
		t.Fatalf("state after edit = %+v, want one upsert with a new hash", st.upserts)
	}
	if sum.Updated != 1 || sum.Created != 0 {
		t.Fatalf("summary = %+v, want updated 1 and created 0", sum)
	}
}

func TestSplitUnchangedSkips(t *testing.T) {
	export := txExport(splitRow("p1", "acc-mapped", "2026-12-05", -10000,
		splitKid{"k1", -6000}, splitKid{"k2", -4000}))
	h := firstRunHash(t, export, "p1")

	fs := newSplitSure()
	st := &txStore{entries: []state.Entity{splitStored("p1", "sure-p1", h)}}
	sum := runSplit(t, fs, st, export, false)

	if got := fs.calls(); len(got) != 0 {
		t.Fatalf("calls = %v, want none", got)
	}
	if fs.writeCount() != 0 || len(st.upserts) != 0 || len(st.marked) != 0 {
		t.Fatalf("writes sure=%d upserts=%d marked=%d, want 0", fs.writeCount(), len(st.upserts), len(st.marked))
	}
	if sum.Created+sum.Updated+sum.Deleted+sum.Errors != 0 {
		t.Fatalf("summary = %+v, want no changes", sum)
	}
}

func TestSplitDeleteOrder(t *testing.T) {
	// The stored parent is absent from the export, so case D applies.
	empty := txExport()

	t.Run("split then parent then mark deleted", func(t *testing.T) {
		fs := newSplitSure()
		st := &txStore{entries: []state.Entity{splitStored("p-gone", "sure-gone", "h")}}
		sum := runSplit(t, fs, st, empty, false)

		if got, want := fs.calls(), []string{"DeleteSplit", "DeleteTransaction"}; !equalCalls(got, want) {
			t.Fatalf("calls = %v, want %v", got, want)
		}
		if len(st.marked) != 1 || st.marked[0] != "p-gone" {
			t.Fatalf("marked = %v, want [p-gone]", st.marked)
		}
		if sum.Deleted != 1 || sum.Errors != 0 {
			t.Fatalf("summary = %+v, want deleted 1 and no errors", sum)
		}
	})

	t.Run("404 on split still deletes the parent", func(t *testing.T) {
		fs := newSplitSure()
		fs.splitDeleteErr = &sure.APIError{Status: 404}
		st := &txStore{entries: []state.Entity{splitStored("p-gone", "sure-gone", "h")}}
		sum := runSplit(t, fs, st, empty, false)

		if got, want := fs.calls(), []string{"DeleteSplit", "DeleteTransaction"}; !equalCalls(got, want) {
			t.Fatalf("calls = %v, want %v", got, want)
		}
		if len(st.marked) != 1 || sum.Errors != 0 || sum.Deleted != 1 {
			t.Fatalf("marked = %v summary = %+v, want marked and no errors", st.marked, sum)
		}
	})
}

// TestSplitCreateFailureCompensates replaces TestSplitCreateFailureWritesNoState:
// the parent created before the failed CreateSplit is now deleted again.
func TestSplitCreateFailureCompensates(t *testing.T) {
	fs := newSplitSure()
	fs.splitCreateErr = errors.New("split rejected")
	st := &txStore{}
	export := txExport(splitRow("p1", "acc-mapped", "2026-12-05", -10000,
		splitKid{"k1", -6000}, splitKid{"k2", -4000}))

	sum := runSplit(t, fs, st, export, false)

	if got, want := fs.calls(), []string{"CreateTransaction", "CreateSplit", "DeleteTransaction"}; !equalCalls(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	if len(fs.deletes) != 1 || fs.deletes[0] != "sure-p1" {
		t.Fatalf("deletes = %v, want the new parent once", fs.deletes)
	}
	if len(st.upserts) != 0 || len(st.marked) != 0 {
		t.Fatalf("state writes upserts=%d marked=%d, want 0", len(st.upserts), len(st.marked))
	}
	if sum.Errors != 1 || sum.Created != 0 {
		t.Fatalf("summary = %+v, want one error and created 0", sum)
	}
}

func TestSplitOrphanRecordedWhenCompensateFails(t *testing.T) {
	fs := newSplitSure()
	fs.splitCreateErr = errors.New("split rejected")
	fs.deleteErr = errors.New("delete failed")
	st := &txStore{}
	export := txExport(splitRow("p1", "acc-mapped", "2026-12-05", -10000,
		splitKid{"k1", -6000}, splitKid{"k2", -4000}))

	sum := runSplit(t, fs, st, export, false)

	if len(st.upserts) != 1 {
		t.Fatalf("upserts = %d, want 1 orphan row", len(st.upserts))
	}
	o := st.upserts[0]
	if o.Source != sourceActual || o.EntityType != entityOrphanSplit || o.SourceID != "p1" ||
		o.SureID != "sure-p1" || o.PayloadHash != "" || o.IsDeleted || o.LastSyncedAt.IsZero() {
		t.Fatalf("orphan row = %+v", o)
	}
	if sum.Errors != 1 || sum.Created != 0 {
		t.Fatalf("summary = %+v, want one error", sum)
	}
}

func TestSplitCompensateNotFoundIsDone(t *testing.T) {
	fs := newSplitSure()
	fs.splitCreateErr = errors.New("split rejected")
	fs.deleteErr = &sure.APIError{Status: 404}
	st := &txStore{}
	export := txExport(splitRow("p1", "acc-mapped", "2026-12-05", -10000,
		splitKid{"k1", -6000}, splitKid{"k2", -4000}))

	sum := runSplit(t, fs, st, export, false)

	if len(st.upserts) != 0 {
		t.Fatalf("upserts = %d, want no orphan on 404", len(st.upserts))
	}
	if sum.Errors != 1 {
		t.Fatalf("summary = %+v, want one error", sum)
	}
}

func orphanRow(id, sureID string) state.Entity {
	return state.Entity{Source: sourceActual, EntityType: entityOrphanSplit, SourceID: id, SureID: sureID}
}

func TestSplitOrphanCleanedOnNextRun(t *testing.T) {
	fs := newSplitSure()
	st := &txStore{entries: []state.Entity{orphanRow("p1", "sure-orphan")}}
	export := txExport(splitRow("p2", "acc-mapped", "2026-12-05", -10000,
		splitKid{"k1", -6000}, splitKid{"k2", -4000}))

	sum := runSplit(t, fs, st, export, false)

	want := []string{"DeleteTransaction", "CreateTransaction", "CreateSplit"}
	if got := fs.calls(); !equalCalls(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	if fs.deletes[0] != "sure-orphan" {
		t.Fatalf("deleted %v, want the orphan sure id", fs.deletes)
	}
	if len(st.marked) != 1 || st.marked[0] != "p1" {
		t.Fatalf("marked = %v, want the orphan row", st.marked)
	}
	if sum.Errors != 0 || sum.Created != 1 {
		t.Fatalf("summary = %+v, want created 1 and no errors", sum)
	}
}

func TestSplitOrphanDeleteFailureKeepsOrphan(t *testing.T) {
	fs := newSplitSure()
	fs.deleteErr = errors.New("delete failed")
	st := &txStore{entries: []state.Entity{orphanRow("p1", "sure-orphan")}}

	sum := runSplit(t, fs, st, txExport(), false)

	if len(st.marked) != 0 || st.entries[0].IsDeleted {
		t.Fatalf("orphan was marked deleted after a failed delete")
	}
	if sum.Errors != 1 {
		t.Fatalf("summary = %+v, want one error", sum)
	}
}

func TestSplitDryRunLeavesOrphans(t *testing.T) {
	fs := newSplitSure()
	st := &txStore{entries: []state.Entity{orphanRow("p1", "sure-orphan")}}
	export := txExport(splitRow("p2", "acc-mapped", "2026-12-05", -10000,
		splitKid{"k1", -6000}, splitKid{"k2", -4000}))

	sum := runSplit(t, fs, st, export, true)

	if got := fs.calls(); len(got) != 0 {
		t.Fatalf("calls = %v, want none in dry-run", got)
	}
	if len(st.upserts) != 0 || len(st.marked) != 0 || st.entries[0].IsDeleted {
		t.Fatalf("dry-run wrote state")
	}
	if sum.Deleted != 1 || sum.Errors != 0 {
		t.Fatalf("summary = %+v, want one would-delete", sum)
	}
}

func TestSplitBeforeStartDateSkipped(t *testing.T) {
	fs := newSplitSure()
	st := &txStore{}
	// Dated on start_date: on or before it, so skipped and never deleted.
	export := txExport(splitRow("p1", "acc-mapped", testStart, -10000,
		splitKid{"k1", -6000}, splitKid{"k2", -4000}))

	runSplit(t, fs, st, export, false)

	if got := fs.calls(); len(got) != 0 {
		t.Fatalf("calls = %v, want none", got)
	}
	if len(st.upserts) != 0 || len(st.marked) != 0 {
		t.Fatalf("state writes upserts=%d marked=%d, want 0", len(st.upserts), len(st.marked))
	}
}

func TestSplitUnmappedAccountNeverDeleted(t *testing.T) {
	fs := newSplitSure()
	st := &txStore{entries: []state.Entity{splitStored("p-u", "sure-u", "h")}}
	// The parent is in an unmapped account but still present in the export.
	export := txExport(splitRow("p-u", "acc-unmapped", "2026-12-05", -10000,
		splitKid{"k1", -6000}, splitKid{"k2", -4000}))

	runSplit(t, fs, st, export, false)

	for _, c := range fs.calls() {
		if c == "DeleteSplit" || c == "DeleteTransaction" || c == "CreateSplit" || c == "CreateTransaction" {
			t.Fatalf("unexpected call %q for an unmapped account", c)
		}
	}
	if len(fs.splitDeletes) != 0 {
		t.Fatalf("DeleteSplit calls = %v, want none", fs.splitDeletes)
	}
}

func TestSplitDryRunWritesNothing(t *testing.T) {
	// Each case is seeded so that dry-run covers case A (new), B (unchanged),
	// C (changed) and D (removed) in one run.
	hB := firstRunHash(t, txExport(splitRow("p-b", "acc-mapped", "2026-12-05", -10000,
		splitKid{"k1", -6000}, splitKid{"k2", -4000})), "p-b")

	fs := newSplitSure()
	st := &txStore{entries: []state.Entity{
		splitStored("p-b", "sure-b", hB),
		splitStored("p-c", "sure-c", "stale-hash"),
		splitStored("p-d", "sure-d", "h"),
	}}
	export := txExport(
		splitRow("p-a", "acc-mapped", "2026-12-05", -10000, splitKid{"k1", -6000}, splitKid{"k2", -4000}),
		splitRow("p-b", "acc-mapped", "2026-12-05", -10000, splitKid{"k1", -6000}, splitKid{"k2", -4000}),
		splitRow("p-c", "acc-mapped", "2026-12-05", -10000, splitKid{"k1", -7000}, splitKid{"k2", -3000}),
	)

	sum := runSplit(t, fs, st, export, true)

	if fs.writeCount() != 0 {
		t.Fatalf("sure writes = %d, want 0 in dry-run (calls %v)", fs.writeCount(), fs.calls())
	}
	if st.writeCount() != 0 {
		t.Fatalf("store writes = %d, want 0 in dry-run", st.writeCount())
	}
	if sum.Created != 1 || sum.Updated != 1 || sum.Deleted != 1 || sum.Errors != 0 || !sum.DryRun {
		t.Fatalf("summary = %+v, want would-create 1, would-update 1, would-delete 1", sum)
	}
}

// excludedKidRow is a split parent whose children are the given kids. Each
// kid whose index is in excluded is put in the category "cat-excluded".
func excludedKidRow(id string, cents int64, kids []splitKid, excluded map[int]bool) actual.Transaction {
	row := splitRow(id, "acc-mapped", "2026-12-05", cents, kids...)
	for i := range row.Subtransactions {
		if excluded[i] {
			row.Subtransactions[i].Category = txStr("cat-excluded")
		}
	}
	return row
}

func TestSplitAllChildrenExcludedSkipped(t *testing.T) {
	fs := newSplitSure()
	st := &txStore{}
	// Both children are in an excluded category, so ChildrenExcluded is set and
	// no child is kept.
	export := txExport(excludedKidRow("p1", -10000,
		[]splitKid{{"k1", -6000}, {"k2", -4000}}, map[int]bool{0: true, 1: true}))

	sum := runSplitExcluding(t, fs, st, export, "cat-excluded")

	if got := fs.calls(); len(got) != 0 {
		t.Fatalf("Sure calls = %v, want none", got)
	}
	if len(st.upserts) != 0 || len(st.marked) != 0 {
		t.Fatalf("state writes upserts=%d marked=%d, want 0", len(st.upserts), len(st.marked))
	}
	// The fixture's unmapped account is counted as one skip by the engine, so the
	// split adds exactly one more.
	if sum.Skipped != 2 {
		t.Fatalf("Skipped = %d, want 2 (1 unmapped account + 1 split)", sum.Skipped)
	}
	if sum.Errors != 0 {
		t.Fatalf("Errors = %d, want 0 (a fully excluded split is skipped, not failed)", sum.Errors)
	}
}

func TestSplitExcludedChildSyncs(t *testing.T) {
	fs := newSplitSure()
	st := &txStore{}
	// The second child is excluded. The first child is kept, so the parent is
	// created with that single line.
	export := txExport(excludedKidRow("p1", -10000,
		[]splitKid{{"k1", -6000}, {"k2", -4000}}, map[int]bool{1: true}))

	sum := runSplitExcluding(t, fs, st, export, "cat-excluded")

	if got, want := fs.calls(), []string{"CreateTransaction", "CreateSplit"}; !equalCalls(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	if len(fs.splitCreates) != 1 {
		t.Fatalf("CreateSplit calls = %d, want 1", len(fs.splitCreates))
	}
	lines := fs.splitCreates[0].lines
	if len(lines) != 1 || !lines[0].Amount.Equal(decimal.New(6000, -2)) {
		t.Fatalf("CreateSplit lines = %+v, want one line of 60.00", lines)
	}
	// Only the fixture's unmapped account is skipped; the split itself is not.
	if sum.Created != 1 || sum.Errors != 0 || sum.Skipped != 1 {
		t.Fatalf("summary = %+v, want created 1, no errors, skipped 1 (unmapped account only)", sum)
	}
}

func TestSplitHashCoversChildren(t *testing.T) {
	a := firstRunHash(t, txExport(splitRow("p1", "acc-mapped", "2026-12-05", -10000,
		splitKid{"k1", -6000}, splitKid{"k2", -4000})), "p1")
	b := firstRunHash(t, txExport(splitRow("p1", "acc-mapped", "2026-12-05", -10000,
		splitKid{"k1", -5000}, splitKid{"k2", -5000})), "p1")

	if a == b {
		t.Fatalf("hash unchanged after a child amount change: %s", a)
	}
}
