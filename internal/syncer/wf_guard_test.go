package syncer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"sure-sync/internal/sure"
)

// guardSure adds ListTrades to wfSure.
type guardSure struct {
	*wfSure
	existing map[string][]sure.Trade
	listErr  map[string]error
	listed   int
	events   *[]string
}

func newGuardSure() *guardSure {
	return &guardSure{wfSure: newWFSure(), existing: map[string][]sure.Trade{}, listErr: map[string]error{}}
}

func (g *guardSure) ListTrades(_ context.Context, accountID string) ([]sure.Trade, error) {
	g.listed++
	if err := g.listErr[accountID]; err != nil {
		return nil, err
	}
	return g.existing[accountID], nil
}

func (g *guardSure) CreateTrade(ctx context.Context, req sure.TradeRequest) (*sure.Trade, error) {
	if g.events != nil {
		*g.events = append(*g.events, "write")
	}
	return g.wfSure.CreateTrade(ctx, req)
}

func existingBuy(id, date string) sure.Trade {
	// Qty 2 matches the wfBuy rows these tests use (the guard matches on size).
	return sure.Trade{ID: id, AccountID: "sure-inv", Date: date, Type: "buy", Qty: decimal.RequireFromString("2"), QtySet: true, Security: &sure.TradeSecurity{Ticker: "IWDA.AS"}}
}

func TestGuardSeedsStateForExistingTrade(t *testing.T) {
	st := newWFStore()
	gs := newGuardSure()
	gs.existing["sure-inv"] = []sure.Trade{existingBuy("sure-old", "2026-12-03")}
	deps := wfDeps(gs.wfSure, st, wfExport(), wfBuy("a-1", "wf-inv", "2026-12-03", "2", "10"))
	deps.Sure = gs

	sum := runWF(t, deps, false)
	if len(gs.trades) != 0 || sum.Created != 0 {
		t.Fatalf("created=%d trades=%d, want none", sum.Created, len(gs.trades))
	}
	if sum.Skipped < 1 {
		t.Errorf("skipped = %d, want the seeded trade counted", sum.Skipped)
	}
	e, ok := st.entity(sourceWealthfolio, entityTrade, "a-1")
	if !ok || e.SureID != "sure-old" {
		t.Fatalf("state entity = %+v ok=%v, want seeded with the existing Sure id", e, ok)
	}
	// The next run is case B: nothing created, nothing deleted.
	sum = runWF(t, deps, false)
	if len(gs.trades) != 0 || sum.Created != 0 || sum.Updated != 0 || sum.Deleted != 0 || len(gs.tradeDeletes) != 0 {
		t.Fatalf("second run changed something: %+v", sum)
	}
}

func TestGuardCreatesWhenAbsent(t *testing.T) {
	st := newWFStore()
	gs := newGuardSure()
	gs.existing["sure-inv"] = []sure.Trade{existingBuy("sure-old", "2026-12-09")}
	deps := wfDeps(gs.wfSure, st, wfExport(), wfBuy("a-1", "wf-inv", "2026-12-03", "2", "10"))
	deps.Sure = gs

	sum := runWF(t, deps, false)
	if sum.Created != 1 || len(gs.trades) != 1 {
		t.Fatalf("created=%d trades=%d, want 1 and 1", sum.Created, len(gs.trades))
	}
	if _, ok := st.entity(sourceWealthfolio, entityTrade, "a-1"); !ok {
		t.Error("no state row after create")
	}
}

func TestGuardFailsClosedOnListError(t *testing.T) {
	st := newWFStore()
	gs := newGuardSure()
	gs.listErr["sure-inv"] = errors.New("boom")
	deps := wfDeps(gs.wfSure, st, wfExport(),
		wfBuy("a-1", "wf-inv", "2026-12-03", "2", "10"),
		wfBuy("a-2", "wf-inv", "2026-12-04", "3", "10"))
	deps.Sure = gs

	sum := runWF(t, deps, false)
	if len(gs.trades) != 0 || sum.Created != 0 {
		t.Fatalf("created=%d trades=%d, want none", sum.Created, len(gs.trades))
	}
	if sum.Errors != 1 {
		t.Fatalf("errors = %d, want 1", sum.Errors)
	}
	if st.dataWrites() != 0 {
		t.Errorf("state writes = %d, want 0", st.dataWrites())
	}
}

func TestGuardDryRunNoWrites(t *testing.T) {
	st := newWFStore()
	gs := newGuardSure()
	gs.existing["sure-inv"] = []sure.Trade{existingBuy("sure-old", "2026-12-03")}
	deps := wfDeps(gs.wfSure, st, wfExport(),
		wfBuy("a-1", "wf-inv", "2026-12-03", "2", "10"),
		wfBuy("a-2", "wf-inv", "2026-12-04", "3", "10"))
	deps.Sure = gs

	sum := runWF(t, deps, true)
	if gs.listed == 0 {
		t.Error("guard did not read Sure trades in dry-run")
	}
	if gs.writeCount() != 0 || len(gs.trades) != 0 {
		t.Errorf("sure writes = %d, want 0", gs.writeCount())
	}
	if st.dataWrites() != 0 {
		t.Errorf("state writes = %d, want 0", st.dataWrites())
	}
	if sum.Skipped < 1 || sum.Created != 1 {
		t.Errorf("skipped=%d created=%d, want would-skip 1 and would-create 1", sum.Skipped, sum.Created)
	}
}

// backupStore records Backup calls in the shared event list.
type backupStore struct {
	*wfStore
	events *[]string
	calls  int
	err    error
	dir    string
	keep   int
}

func (b *backupStore) Backup(dir string, keep int, _ time.Time) (string, error) {
	b.calls++
	b.dir, b.keep = dir, keep
	*b.events = append(*b.events, "backup")
	return "", b.err
}

func backupFixture() (*backupStore, *guardSure, Deps, *[]string) {
	events := []string{}
	st := &backupStore{wfStore: newWFStore(), events: &events}
	gs := newGuardSure()
	gs.events = &events
	deps := wfDeps(gs.wfSure, st.wfStore, wfExport(), wfBuy("a-1", "wf-inv", "2026-12-03", "2", "10"))
	deps.Sure = gs
	deps.Store = st
	deps.BackupDir = "backups-dir"
	return st, gs, deps, &events
}

func TestBackupBeforeWrites(t *testing.T) {
	st, gs, deps, events := backupFixture()
	e := New(deps)
	withStages(e, stage{name: "wealthfolio", run: syncWealthfolioActivities})
	if _, err := e.Run(context.Background(), false); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if st.calls != 1 || st.dir != "backups-dir" || st.keep != 14 {
		t.Fatalf("backup calls=%d dir=%q keep=%d, want 1, backups-dir, 14", st.calls, st.dir, st.keep)
	}
	if len(gs.trades) != 1 {
		t.Fatalf("trades = %d, want 1", len(gs.trades))
	}
	if len(*events) < 2 || (*events)[0] != "backup" || (*events)[1] != "write" {
		t.Fatalf("events = %v, want backup before the first write", *events)
	}
}

func TestBackupFailureIsFatal(t *testing.T) {
	st, gs, deps, _ := backupFixture()
	st.err = errors.New("disk full")
	e := New(deps)
	withStages(e, stage{name: "wealthfolio", run: syncWealthfolioActivities})
	sum, err := e.Run(context.Background(), false)
	if err == nil {
		t.Fatal("Run error = nil, want backup failure")
	}
	if sum.Status != StatusFailed {
		t.Errorf("status = %q, want failed", sum.Status)
	}
	if gs.writeCount() != 0 || len(gs.trades) != 0 {
		t.Errorf("sure writes = %d, want 0", gs.writeCount())
	}
	if st.dataWrites() != 0 {
		t.Errorf("state writes = %d, want 0", st.dataWrites())
	}
}

func TestBackupSkippedInDryRun(t *testing.T) {
	st, gs, deps, _ := backupFixture()
	e := New(deps)
	withStages(e, stage{name: "wealthfolio", run: syncWealthfolioActivities})
	if _, err := e.Run(context.Background(), true); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if st.calls != 0 {
		t.Errorf("backup calls = %d, want 0 in dry-run", st.calls)
	}
	if gs.writeCount() != 0 {
		t.Errorf("sure writes = %d, want 0", gs.writeCount())
	}
}
