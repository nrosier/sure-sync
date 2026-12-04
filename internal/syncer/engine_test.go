package syncer

import (
	"context"
	"errors"
	"regexp"
	"sync"
	"testing"
	"time"

	"sure-sync/internal/actual"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
)

// Compile-time checks: the real collaborators satisfy the engine interfaces.
var (
	_ Sure   = (*sure.Client)(nil)
	_ Store  = (*state.Store)(nil)
	_ Reader = (*actual.HelperReader)(nil)
)

// fakeReader returns a fixed export or an error.
type fakeReader struct {
	export actual.Export
	err    error
}

func (f *fakeReader) ReadBudget(context.Context) (actual.Export, error) {
	return f.export, f.err
}

// fakeSure serves fixed list results and counts every write call.
type fakeSure struct {
	mu         sync.Mutex
	accounts   []sure.Account
	categories []sure.Category
	tags       []sure.Tag
	writes     int
	created    []string
}

func (f *fakeSure) write(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	f.created = append(f.created, name)
}

func (f *fakeSure) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes
}

func (f *fakeSure) Accounts(context.Context) ([]sure.Account, error) { return f.accounts, nil }
func (f *fakeSure) Categories(context.Context) ([]sure.Category, error) {
	return f.categories, nil
}
func (f *fakeSure) Tags(context.Context) ([]sure.Tag, error) { return f.tags, nil }
func (f *fakeSure) CreateCategory(context.Context, sure.CategoryRequest) (*sure.Category, error) {
	f.write("CreateCategory")
	return &sure.Category{}, nil
}
func (f *fakeSure) CreateTag(context.Context, sure.TagRequest) (*sure.Tag, error) {
	f.write("CreateTag")
	return &sure.Tag{}, nil
}
func (f *fakeSure) CreateTransaction(context.Context, sure.TransactionRequest) (*sure.Transaction, error) {
	f.write("CreateTransaction")
	return &sure.Transaction{}, nil
}
func (f *fakeSure) UpdateTransaction(context.Context, string, sure.TransactionRequest) (*sure.Transaction, error) {
	f.write("UpdateTransaction")
	return &sure.Transaction{}, nil
}
func (f *fakeSure) DeleteTransaction(context.Context, string) error {
	f.write("DeleteTransaction")
	return nil
}
func (f *fakeSure) CreateValuation(context.Context, sure.ValuationRequest) (*sure.Valuation, error) {
	f.write("CreateValuation")
	return &sure.Valuation{}, nil
}
func (f *fakeSure) UpdateValuation(context.Context, string, sure.ValuationRequest) (sure.Valuation, error) {
	f.write("UpdateValuation")
	return sure.Valuation{}, nil
}
func (f *fakeSure) CreateTrade(context.Context, sure.TradeRequest) (*sure.Trade, error) {
	f.write("CreateTrade")
	return &sure.Trade{}, nil
}
func (f *fakeSure) DeleteTrade(context.Context, string) error {
	f.write("DeleteTrade")
	return nil
}
func (f *fakeSure) CreateSplit(context.Context, string, []sure.SplitLine) ([]sure.Transaction, error) {
	f.write("CreateSplit")
	return nil, nil
}
func (f *fakeSure) UpdateSplit(context.Context, string, []sure.SplitLine) (sure.Split, error) {
	f.write("UpdateSplit")
	return sure.Split{}, nil
}
func (f *fakeSure) DeleteSplit(context.Context, string) error {
	f.write("DeleteSplit")
	return nil
}

// fakeStore counts every write method it receives.
type fakeStore struct {
	mu      sync.Mutex
	writes  int
	entries []state.Entity
}

func (f *fakeStore) write() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
}

func (f *fakeStore) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes
}

func (f *fakeStore) GetEntity(string, string, string) (state.Entity, bool, error) {
	return state.Entity{}, false, nil
}
func (f *fakeStore) UpsertEntity(state.Entity) error {
	f.write()
	return nil
}
func (f *fakeStore) MarkDeleted(string, string, string, time.Time) error {
	f.write()
	return nil
}
func (f *fakeStore) ListEntities(string, string, bool) ([]state.Entity, error) {
	return f.entries, nil
}
func (f *fakeStore) StartRun(time.Time) (int64, error) {
	f.write()
	return 1, nil
}
func (f *fakeStore) FinishRun(int64, string, state.Counts, string) error {
	f.write()
	return nil
}
func (f *fakeStore) GetPair(string, string) (state.Pair, bool, error) {
	return state.Pair{}, false, nil
}
func (f *fakeStore) UpsertPair(state.Pair) error {
	f.write()
	return nil
}
func (f *fakeStore) MarkPairDeleted(string, string) error {
	f.write()
	return nil
}
func (f *fakeStore) ListPairs(string, bool) ([]state.Pair, error) {
	return nil, nil
}

// sampleExport is a budget with one mapped and one unmapped account, each
// holding one transaction.
func sampleExport() actual.Export {
	name := func(s string) *string { return &s }
	f := false
	return actual.Export{
		Version: 1,
		Status:  "ok",
		Accounts: []actual.Account{
			{ID: "acc-mapped", Name: name("Mapped"), Closed: &f, OffBudget: &f},
			{ID: "acc-unmapped", Name: name("Unmapped"), Closed: &f, OffBudget: &f},
		},
		Preferences: &actual.Preferences{DefaultCurrencyCode: "EUR"},
		Transactions: []actual.Transaction{
			{ID: "tx-1", AccountID: name("acc-mapped"), Account: name("acc-mapped"), Amount: -500, Date: "2026-12-02", Payee: name("p")},
			{ID: "tx-2", AccountID: name("acc-unmapped"), Account: name("acc-unmapped"), Amount: -700, Date: "2026-12-02", Payee: name("p")},
		},
	}
}

func sureWithAccount(id string) *fakeSure {
	return &fakeSure{accounts: []sure.Account{{ID: id, Name: "Sure"}}}
}

// withStages replaces the engine's stages with the given list for a test.
func withStages(e *Engine, stages ...stage) {
	e.stages = stages
}

func TestRunPartialErrorContinues(t *testing.T) {
	st := &fakeStore{}
	e := New(Deps{
		Reader:     &fakeReader{export: sampleExport()},
		Sure:       sureWithAccount("sure-acc"),
		Store:      st,
		AccountMap: map[string]string{"acc-mapped": "sure-acc"},
	})
	secondRan := false
	withStages(e,
		stage{name: "fails-item", run: func(_ context.Context, rs *runState) error {
			rs.itemError()
			return nil
		}},
		stage{name: "next", run: func(context.Context, *runState) error {
			secondRan = true
			return nil
		}},
	)

	sum, err := e.Run(context.Background(), false)
	if err != nil {
		t.Fatalf("Run error = %v, want nil", err)
	}
	if !secondRan {
		t.Error("stage after an item error did not run")
	}
	if sum.Errors != 1 {
		t.Errorf("Errors = %d, want 1", sum.Errors)
	}
	if sum.Status != StatusPartialError {
		t.Errorf("Status = %q, want %q", sum.Status, StatusPartialError)
	}
}

func TestRunFailsOnReadError(t *testing.T) {
	st := &fakeStore{}
	e := New(Deps{
		Reader: &fakeReader{err: errors.New("helper down")},
		Sure:   &fakeSure{},
		Store:  st,
	})
	sum, err := e.Run(context.Background(), false)
	if err == nil {
		t.Fatal("Run error = nil, want error")
	}
	if sum.Status != StatusFailed {
		t.Errorf("Status = %q, want %q", sum.Status, StatusFailed)
	}
}

func TestRunFatalStageFailsRun(t *testing.T) {
	st := &fakeStore{}
	e := New(Deps{
		Reader:     &fakeReader{export: sampleExport()},
		Sure:       sureWithAccount("sure-acc"),
		Store:      st,
		AccountMap: map[string]string{"acc-mapped": "sure-acc"},
	})
	withStages(e, stage{name: "boom", run: func(context.Context, *runState) error {
		return errors.New("fatal")
	}})
	sum, err := e.Run(context.Background(), false)
	if err == nil {
		t.Fatal("Run error = nil, want error")
	}
	if sum.Status != StatusFailed {
		t.Errorf("Status = %q, want %q", sum.Status, StatusFailed)
	}
}

func TestDryRunWritesNoState(t *testing.T) {
	st := &fakeStore{}
	fs := sureWithAccount("sure-acc")
	e := New(Deps{
		Reader:     &fakeReader{export: sampleExport()},
		Sure:       fs,
		Store:      st,
		AccountMap: map[string]string{"acc-mapped": "sure-acc"},
	})
	// A stage that tries to write to both Sure and the store, guarded by
	// writeOK as later stages must be.
	withStages(e, stage{name: "writer", run: func(ctx context.Context, rs *runState) error {
		if !rs.writeOK() {
			return nil
		}
		_, _ = fs.CreateTransaction(ctx, sure.TransactionRequest{})
		return st.UpsertEntity(state.Entity{Source: "actual", EntityType: "transaction", SourceID: "tx-1"})
	}})

	sum, err := e.Run(context.Background(), true)
	if err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if !sum.DryRun {
		t.Error("Summary.DryRun = false, want true")
	}
	if n := st.writeCount(); n != 0 {
		t.Errorf("store write calls = %d, want 0", n)
	}
	if n := fs.writeCount(); n != 0 {
		t.Errorf("sure write calls = %d, want 0", n)
	}
}

func TestWriteOKFollowsDryRun(t *testing.T) {
	// writeOK must be false in dry-run and true in a real run.
	var seen []bool
	probe := stage{name: "probe", run: func(_ context.Context, rs *runState) error {
		seen = append(seen, rs.writeOK())
		return nil
	}}
	st := &fakeStore{}
	e := New(Deps{Reader: &fakeReader{export: sampleExport()}, Sure: sureWithAccount("sure-acc"), Store: st, AccountMap: map[string]string{"acc-mapped": "sure-acc"}})
	withStages(e, probe)
	if _, err := e.Run(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Run(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0] || !seen[1] {
		t.Errorf("writeOK sequence = %v, want [false true]", seen)
	}
}

func TestUnmappedAccountSkipped(t *testing.T) {
	st := &fakeStore{}
	fs := sureWithAccount("sure-acc")
	e := New(Deps{
		Reader:     &fakeReader{export: sampleExport()},
		Sure:       fs,
		Store:      st,
		AccountMap: map[string]string{"acc-mapped": "sure-acc"},
	})
	// A stage that sends one Sure write per row, skipping unmapped accounts.
	withStages(e, stage{name: "rows", run: func(ctx context.Context, rs *runState) error {
		for _, tx := range rs.transactions {
			if rs.accountSkipped(tx.AccountSourceID) {
				continue
			}
			_, _ = fs.CreateTransaction(ctx, sure.TransactionRequest{})
		}
		return nil
	}})

	sum, err := e.Run(context.Background(), false)
	if err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if sum.Skipped != 1 {
		t.Errorf("Skipped = %d, want 1", sum.Skipped)
	}
	if n := fs.writeCount(); n != 1 {
		t.Errorf("sure writes = %d, want 1 (only the mapped row)", n)
	}
}

func TestMappedAccountMissingInSureFails(t *testing.T) {
	st := &fakeStore{}
	e := New(Deps{
		Reader:     &fakeReader{export: sampleExport()},
		Sure:       sureWithAccount("some-other-acc"),
		Store:      st,
		AccountMap: map[string]string{"acc-mapped": "sure-acc"},
	})
	sum, err := e.Run(context.Background(), false)
	if err == nil {
		t.Fatal("Run error = nil, want error")
	}
	if sum.Status != StatusFailed {
		t.Errorf("Status = %q, want %q", sum.Status, StatusFailed)
	}
}

func TestStageOrder(t *testing.T) {
	st := &fakeStore{}
	e := New(Deps{
		Reader:     &fakeReader{export: sampleExport()},
		Sure:       sureWithAccount("sure-acc"),
		Store:      st,
		AccountMap: map[string]string{"acc-mapped": "sure-acc"},
	})
	want := []string{"categories", "tags", "valuations", "transactions", "split_parents", "transfer_pairs", "wealthfolio", "deletions"}

	// The default registration must list the documented order.
	got := make([]string, 0, len(e.stages))
	for _, s := range e.stages {
		got = append(got, s.name)
	}
	if !equalStrings(got, want) {
		t.Fatalf("default stage names = %v, want %v", got, want)
	}

	// Running recorded stages must call them in that same order.
	var ran []string
	var stages []stage
	for _, name := range want {
		stages = append(stages, stage{name: name, run: func(context.Context, *runState) error {
			ran = append(ran, name)
			return nil
		}})
	}
	withStages(e, stages...)
	if _, err := e.Run(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if !equalStrings(ran, want) {
		t.Fatalf("ran %v, want %v", ran, want)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestSummaryStringHasNoIDs(t *testing.T) {
	s := Summary{Created: 3, Updated: 2, Deleted: 1, Skipped: 4, Errors: 0, Status: StatusSuccess, DryRun: true}
	out := s.String()
	uuid := regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	if uuid.MatchString(out) {
		t.Errorf("String() = %q contains a UUID", out)
	}
	for _, want := range []string{"success", "created=3", "updated=2", "deleted=1", "skipped=4", "errors=0"} {
		if !regexp.MustCompile(regexp.QuoteMeta(want)).MatchString(out) {
			t.Errorf("String() = %q, missing %q", out, want)
		}
	}
}
