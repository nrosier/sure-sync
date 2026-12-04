package syncer

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"sure-sync/internal/config"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
	"sure-sync/internal/wealthfolio"
)

// Synthetic ids for the Wealthfolio integration runs.
const (
	integSureInvest = "5a5a5a5a-0000-4000-8000-00000000000c"
	integWFAccount  = "wf-acc-1"
)

// integWFRows are a buy, a dividend with tax, and a deposit and withdrawal with
// no bank side (they sync as plain deposit and withdrawal trades).
func integWFRows() []wealthfolio.Activity {
	act := func(id, typ, date string) wealthfolio.Activity {
		return wealthfolio.Activity{
			ID: id, AccountID: wfStr(integWFAccount), ActivityType: wfStr(typ), Status: wfStr("POSTED"),
			Currency: wfStr("USD"), Date: wfDate(date),
		}
	}
	buy := act("wf-buy-1", "BUY", "2026-03-02")
	buy.Symbol, buy.Quantity, buy.UnitPrice, buy.Fee = wfStr("TICK.D"), wfDec("2.4413"), wfDec("67.89"), wfDec("0")
	div := act("wf-div-1", "DIVIDEND", "2026-03-10")
	div.Symbol, div.Amount, div.Tax = wfStr("TICK.D"), wfDec("0.17"), wfDec("0.03")
	dep := act("wf-dep-1", "DEPOSIT", "2026-03-01")
	dep.Amount = wfDec("1000")
	wd := act("wf-wd-1", "WITHDRAWAL", "2026-03-20")
	wd.Amount = wfDec("25.5")
	return []wealthfolio.Activity{buy, div, dep, wd}
}

// newIntegWFHarness is newIntegHarness with a Wealthfolio reader and an
// investment account. The store path is returned so a test can reopen it.
func newIntegWFHarness(t *testing.T, mock *integSureMock, dbPath string, dryRun bool) *integHarness {
	t.Helper()
	srv := httptest.NewServer(mock)
	t.Cleanup(srv.Close)
	client, err := sure.New(
		config.Config{SureBaseURL: srv.URL, SureAPIKey: integAPIKey, RateLimitRPS: integRateLimitRPS},
		sure.WithDryRun(dryRun), sure.WithSleep(integNoSleep), sure.WithLimiterSleep(integNoSleep),
	)
	if err != nil {
		t.Fatalf("build sure client: %v", err)
	}
	store, err := state.Open(dbPath)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	reader := &integReader{export: loadIntegExport(t)}
	engine := New(Deps{
		Reader: reader, Sure: client, Store: store,
		AccountMap:     map[string]string{integActualAccountA: integSureAccountA, integActualAccountB: integSureAccountB},
		ActualCurrency: map[string]string{integActualAccountA: "EUR", integActualAccountB: "EUR"},
		StartDate:      integStartDate,
		WFReader:       &fakeWFReader{rows: integWFRows()},
		WFAccountMap:   map[string]string{integWFAccount: integSureInvest},
	})
	return &integHarness{t: t, mock: mock, store: store, dbPath: dbPath, reader: reader, engine: engine}
}

// integEntityFor is the sync_entities type the fixture row is stored under.
func integEntityFor(sourceID string) string {
	if sourceID == "wf-dep-1" || sourceID == "wf-wd-1" {
		return entityCashTrade
	}
	return entityTrade
}

func integWFMock() *integSureMock {
	accounts := append(append([]sure.Account(nil), integSeedAccounts...),
		sure.Account{ID: integSureInvest, Name: "Test Invest", AccountType: "investment", Currency: "USD"})
	return newIntegSureMock(accounts)
}

func countMutations(muts []integMutation, method, path string) int {
	n := 0
	for _, m := range muts {
		if m.method == method && m.path == path {
			n++
		}
	}
	return n
}

// TestIntegrationWFDisplayStringsTwoRuns: Sure answers trade, valuation, and
// list calls with display strings. Run 1 creates and records every Sure id;
// run 2 creates nothing.
func TestIntegrationWFDisplayStringsTwoRuns(t *testing.T) {
	mock := integWFMock()
	h := newIntegWFHarness(t, mock, filepath.Join(t.TempDir(), "state.db"), false)

	first := h.run(false)
	muts := mock.takeMutations()
	if got := countMutations(muts, http.MethodPost, "/api/v1/trades"); got != 4 {
		t.Fatalf("run 1 trade POSTs = %d, want 4 (buy, dividend, deposit, withdrawal)", got)
	}
	if first.Created == 0 {
		t.Fatalf("run 1 created nothing: %s", first)
	}
	for _, id := range []string{"wf-buy-1", "wf-div-1", "wf-dep-1", "wf-wd-1"} {
		e, found, err := h.store.GetEntity(sourceWealthfolio, integEntityFor(id), id)
		if err != nil || !found || e.SureID == "" {
			t.Fatalf("trade %s has no stored Sure id after run 1 (found=%v)", id, found)
		}
	}

	second := h.run(false)
	if second.Created != 0 || second.Updated != 0 || second.Deleted != 0 {
		t.Fatalf("run 2 wrote something: %s", second)
	}
	if n := len(mock.takeMutations()); n != 0 {
		t.Fatalf("run 2 sent %d mutating requests, want 0", n)
	}
}

// TestIntegrationWFLostStateAdoptsExisting replays the live incident: Sure
// holds the trades and valuations, but the state DB has no rows for them. The
// re-run must adopt them (trades by GET /trades, deposits and withdrawals by
// GET /transactions, valuations by GET /valuations) and create none again.
func TestIntegrationWFLostStateAdoptsExisting(t *testing.T) {
	mock := integWFMock()
	h := newIntegWFHarness(t, mock, filepath.Join(t.TempDir(), "state1.db"), false)
	// Split re-creation with lost state is out of scope here (a known open
	// item), so the split fixture row is left out of both runs.
	h.reader.remove(t, "txn-split-parent")
	h.run(false)
	mock.takeMutations()
	trades, txs, vals := len(mock.trades), len(mock.txs), len(mock.valuations)

	// A fresh state DB stands in for the failed run that saved no ids.
	h2 := newIntegWFHarness(t, mock, filepath.Join(t.TempDir(), "state2.db"), false)
	h2.reader.remove(t, "txn-split-parent")
	sum := h2.run(false)
	muts := mock.takeMutations()
	for _, path := range []string{"/api/v1/trades", "/api/v1/valuations"} {
		if n := countMutations(muts, http.MethodPost, path); n != 0 {
			t.Fatalf("re-run sent %d POST %s, want 0", n, path)
		}
	}
	if len(mock.trades) != trades || len(mock.valuations) != vals {
		t.Fatalf("re-run duplicated: trades %d->%d valuations %d->%d", trades, len(mock.trades), vals, len(mock.valuations))
	}
	// Transactions with an external_id are deduped by Sure on POST; cash
	// trades have none and must not be created again.
	if len(mock.txs) != txs {
		t.Fatalf("re-run duplicated transactions: %d->%d", txs, len(mock.txs))
	}
	for _, id := range []string{"wf-buy-1", "wf-div-1", "wf-dep-1", "wf-wd-1"} {
		if _, found, _ := h2.store.GetEntity(sourceWealthfolio, integEntityFor(id), id); !found {
			t.Fatalf("trade %s was not seeded on the re-run", id)
		}
	}
	if sum.Skipped == 0 {
		t.Fatalf("re-run counted no adopted rows: %s", sum)
	}

	third := h2.run(false)
	if third.Created != 0 || third.Updated != 0 || third.Deleted != 0 || len(mock.takeMutations()) != 0 {
		t.Fatalf("run after adoption wrote something: %s", third)
	}
}

// TestIntegrationWFDryRunReadOnly: dry-run reads the Sure lists but sends no
// write and stores nothing.
func TestIntegrationWFDryRunReadOnly(t *testing.T) {
	mock := integWFMock()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	h := newIntegWFHarness(t, mock, dbPath, true)
	sum := h.run(true)
	if sum.Created == 0 {
		t.Fatalf("dry-run planned no creates: %s", sum)
	}
	if n := len(mock.takeMutations()); n != 0 {
		t.Fatalf("dry-run sent %d mutating requests, want 0", n)
	}
	for _, table := range []string{"sync_entities", "sync_pairs", "sync_runs"} {
		if n := integRowCount(t, dbPath, table); n != 0 {
			t.Fatalf("dry-run wrote %d rows to %s", n, table)
		}
	}
}

// TestIntegrationLogItemErrorShowsAPIError: a Sure 422 on a trade create logs
// method, path, status, and the redacted body, and never the API key.
func TestIntegrationLogItemErrorShowsAPIError(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	mock := integWFMock()
	inner := http.Handler(mock)
	reject := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/trades" {
			integWriteError(w, http.StatusUnprocessableEntity, "security invalid; key "+integAPIKey)
			return
		}
		inner.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(reject)
	t.Cleanup(srv.Close)
	client, err := sure.New(
		config.Config{SureBaseURL: srv.URL, SureAPIKey: integAPIKey, RateLimitRPS: integRateLimitRPS},
		sure.WithSleep(integNoSleep), sure.WithLimiterSleep(integNoSleep),
	)
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	e := New(Deps{
		Reader: &integReader{export: loadIntegExport(t)}, Sure: client, Store: store,
		AccountMap:     map[string]string{integActualAccountA: integSureAccountA, integActualAccountB: integSureAccountB},
		ActualCurrency: map[string]string{integActualAccountA: "EUR", integActualAccountB: "EUR"},
		StartDate:      integStartDate,
		WFReader:       &fakeWFReader{rows: integWFRows()},
		WFAccountMap:   map[string]string{integWFAccount: integSureInvest},
	})
	sum, err := e.Run(context.Background(), false)
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if sum.Errors != 4 {
		t.Fatalf("errors = %d, want 4 failed trades", sum.Errors)
	}
	out := buf.String()
	for _, want := range []string{"entity=trade", "method=POST", "path=/api/v1/trades", "status=422", "security invalid", "[redacted]"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, integAPIKey) {
		t.Fatal("log contains the API key")
	}
}
