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

	"github.com/shopspring/decimal"

	"sure-sync/internal/actual"
	"sure-sync/internal/config"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
	"sure-sync/internal/wealthfolio"
)

// History fixture: rows in 2024, 2025 and 2026, anchor 2026-01-01, history
// 2025-01-01. Account A's balance on 2026-01-01 is the 2024 opening row
// (+1000.00) plus the 2025 expense (-42.50): 957.50. Account B has no rows, so
// its anchor is 0.
const (
	histStart       = "2026-01-01"
	histHistory     = "2025-01-01"
	hist2024ID      = "hist-2024-open"
	hist2025ID      = "hist-2025-exp"
	hist2026ID      = "hist-2026-inc"
	histAnchorA     = "957.5"
	histWF2025BuyID = "hist-wf-buy-2025"
	histWF2026BuyID = "hist-wf-buy-2026"
	histWF2024DepID = "hist-wf-dep-2024"
	histOldAnchorA  = "0"
)

func histRow(id, account string, cents int64, date string) actual.Transaction {
	f := false
	acc := account
	return actual.Transaction{
		ID: id, AccountID: &acc, Amount: cents, Date: date,
		IsParent: &f, IsChild: &f, Tombstone: &f,
	}
}

// histExport is the full-history export (what the helper returns with its
// default start).
func histExport() actual.Export {
	f := false
	name := func(s string) *string { return &s }
	return actual.Export{
		Version: 1,
		Status:  "ok",
		Accounts: []actual.Account{
			{ID: integActualAccountA, Name: name("Test Checking"), Closed: &f, OffBudget: &f},
			{ID: integActualAccountB, Name: name("Test Savings"), Closed: &f, OffBudget: &f},
		},
		Preferences: &actual.Preferences{DefaultCurrencyCode: "EUR"},
		Transactions: []actual.Transaction{
			histRow(hist2024ID, integActualAccountA, 100000, "2024-06-01"),
			histRow(hist2025ID, integActualAccountA, -4250, "2025-03-10"),
			histRow(hist2026ID, integActualAccountA, 5000, "2026-02-15"),
		},
	}
}

// exportFrom drops rows dated before start, as the helper's --start did when
// it was given start_date (the behaviour before this change).
func exportFrom(e actual.Export, start string) actual.Export {
	out := e
	out.Transactions = nil
	for _, t := range e.Transactions {
		if t.Date >= start {
			out.Transactions = append(out.Transactions, t)
		}
	}
	return out
}

func histWFRows() []wealthfolio.Activity {
	act := func(id, typ, date string) wealthfolio.Activity {
		return wealthfolio.Activity{
			ID: id, AccountID: wfStr(integWFAccount), ActivityType: wfStr(typ), Status: wfStr("POSTED"),
			Currency: wfStr("USD"), Date: wfDate(date),
		}
	}
	b25 := act(histWF2025BuyID, "BUY", "2025-07-30")
	b25.Symbol, b25.Quantity, b25.UnitPrice, b25.Fee = wfStr("TICK.D"), wfDec("1"), wfDec("200"), wfDec("0")
	b26 := act(histWF2026BuyID, "BUY", "2026-03-02")
	b26.Symbol, b26.Quantity, b26.UnitPrice, b26.Fee = wfStr("TICK.D"), wfDec("2"), wfDec("210"), wfDec("0")
	d24 := act(histWF2024DepID, "DEPOSIT", "2024-02-28")
	d24.Amount = wfDec("500")
	return []wealthfolio.Activity{b25, b26, d24}
}

// newHistHarness wires the real engine, Sure client, and a file store to mock.
func newHistHarness(t *testing.T, mock *integSureMock, dbPath string, export actual.Export, history string, wf bool, dryRun bool) *integHarness {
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
	reader := &integReader{export: export}
	deps := Deps{
		Reader: reader, Sure: client, Store: store,
		AccountMap:       map[string]string{integActualAccountA: integSureAccountA, integActualAccountB: integSureAccountB},
		ActualCurrency:   map[string]string{integActualAccountA: "EUR", integActualAccountB: "EUR"},
		StartDate:        histStart,
		HistoryStartDate: history,
	}
	if wf {
		deps.WFReader = &fakeWFReader{rows: histWFRows()}
		deps.WFAccountMap = map[string]string{integWFAccount: integSureInvest}
	}
	return &integHarness{t: t, mock: mock, store: store, dbPath: dbPath, reader: reader, engine: New(deps)}
}

// anchorFor returns the amount of the one valuation the mock holds on account.
func anchorFor(t *testing.T, m *integSureMock, account string) decimal.Decimal {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	var found []*integValuation
	for _, v := range m.valuations {
		if v.accountID == account {
			found = append(found, v)
		}
	}
	if len(found) != 1 {
		t.Fatalf("account has %d valuations, want exactly 1", len(found))
	}
	if found[0].date != histStart {
		t.Fatalf("anchor date = %s, want %s", found[0].date, histStart)
	}
	return found[0].amount
}

// txExternalIDs returns the external_ids the mock holds.
func txExternalIDs(m *integSureMock) map[string]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]bool{}
	for _, t := range m.txs {
		if t.externalID != "" {
			out[t.externalID] = true
		}
	}
	return out
}

func hasExternalFor(ids map[string]bool, sourceID string) bool {
	for id := range ids {
		if strings.HasSuffix(id, sourceID) {
			return true
		}
	}
	return false
}

// The anchor amount is computed from every row on or before start_date, so
// the history window never changes it: the full export gives the same amount
// for history = start_date and history = 2025-01-01. The 2024 row is not
// synced as history; the 2025 and 2026 rows are.
func TestHistoryAnchorAmountIdenticalAndWindowApplied(t *testing.T) {
	full := histExport()
	// The engine-made anchor is the same with and without the history window,
	// and equals the balance over every row up to start_date.
	amounts := map[string]decimal.Decimal{}
	for _, history := range []string{histStart, histHistory} {
		mock := integWFMock()
		h := newHistHarness(t, mock, filepath.Join(t.TempDir(), "s.db"), full, history, false, false)
		h.run(false)
		amounts[history] = anchorFor(t, mock, integSureAccountA)
		if b := anchorFor(t, mock, integSureAccountB); !b.IsZero() {
			t.Fatalf("history %q: account B anchor = %s, want 0", history, b)
		}

		ids := txExternalIDs(mock)
		if hasExternalFor(ids, hist2024ID) {
			t.Fatalf("history %q: the 2024 row was synced", history)
		}
		if !hasExternalFor(ids, hist2026ID) {
			t.Fatalf("history %q: the 2026 row was not synced", history)
		}
		if want := history == histHistory; hasExternalFor(ids, hist2025ID) != want {
			t.Fatalf("history %q: 2025 row synced = %v, want %v", history, !want, want)
		}
	}
	if !amounts[histStart].Equal(decimal.RequireFromString(histAnchorA)) {
		t.Fatalf("anchor = %s, want %s", amounts[histStart], histAnchorA)
	}
	if !amounts[histStart].Equal(amounts[histHistory]) {
		t.Fatalf("anchor differs: history=start %s, history=2025 %s", amounts[histStart], amounts[histHistory])
	}

	// Before this change the export started at start_date, so the anchor
	// missed every earlier row. That old amount is reported, not kept.
	old, err := StartingBalance(exportFrom(full, histStart), integActualAccountA, histStart)
	if err != nil {
		t.Fatalf("StartingBalance (old export): %v", err)
	}
	if !old.Equal(decimal.RequireFromString(histOldAnchorA)) {
		t.Fatalf("old export anchor = %s, want %s", old, histOldAnchorA)
	}
}

// A 2025 POSTED Wealthfolio activity syncs as history when history is
// 2025-01-01, and not when history equals start_date. A 2024 activity syncs in
// neither case.
func TestHistoryWealthfolioActivityWindow(t *testing.T) {
	cases := []struct {
		history  string
		want2025 bool
	}{{histStart, false}, {histHistory, true}}
	for _, c := range cases {
		mock := integWFMock()
		h := newHistHarness(t, mock, filepath.Join(t.TempDir(), "s.db"), histExport(), c.history, true, false)
		h.run(false)
		_, got2025, _ := h.store.GetEntity(sourceWealthfolio, entityTrade, histWF2025BuyID)
		_, got2026, _ := h.store.GetEntity(sourceWealthfolio, entityTrade, histWF2026BuyID)
		_, got2024, _ := h.store.GetEntity(sourceWealthfolio, entityCashTrade, histWF2024DepID)
		if got2025 != c.want2025 {
			t.Fatalf("history %q: 2025 buy synced = %v, want %v", c.history, got2025, c.want2025)
		}
		if !got2026 {
			t.Fatalf("history %q: 2026 buy not synced", c.history)
		}
		if got2024 {
			t.Fatalf("history %q: 2024 deposit synced before history start", c.history)
		}
		trades := countMutations(mock.takeMutations(), http.MethodPost, "/api/v1/trades")
		want := 1
		if c.want2025 {
			want = 2
		}
		if trades != want {
			t.Fatalf("history %q: trade POSTs = %d, want %d", c.history, trades, want)
		}
	}
}

// valuationPatches counts PATCHes of valuations in muts.
func valuationPatches(muts []integMutation) int {
	n := 0
	for _, m := range muts {
		if m.method == http.MethodPatch && strings.HasPrefix(m.path, "/api/v1/valuations/") {
			n++
		}
	}
	return n
}

func valuationPosts(muts []integMutation) int {
	return countMutations(muts, http.MethodPost, "/api/v1/valuations")
}

// captureLogs routes slog to a buffer for the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// The live case: anchors were created from an export that started at
// start_date (amount 0). With the full export, the non-zero anchor is PATCHed
// exactly once, the zero anchor is never PATCHed, and later runs send nothing
// for either anchor, also with an empty state (adoption).
func TestHistoryAnchorPatchedOnceThenStable(t *testing.T) {
	mock := integWFMock()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")

	// Run 0: the old behaviour created both anchors at 0.
	old := newHistHarness(t, mock, dbPath, exportFrom(histExport(), histStart), histStart, false, false)
	old.run(false)
	if a := anchorFor(t, mock, integSureAccountA); !a.IsZero() {
		t.Fatalf("old anchor A = %s, want 0", a)
	}
	mock.takeMutations()

	// Run 1: full export and history 2025. A is PATCHed once; B is not.
	logs := captureLogs(t)
	h := newHistHarness(t, mock, dbPath, histExport(), histHistory, false, false)
	h.run(false)
	muts := mock.takeMutations()
	if n := valuationPatches(muts); n != 1 {
		t.Fatalf("run 1 valuation PATCHes = %d, want 1 (only the changed anchor)", n)
	}
	if n := valuationPosts(muts); n != 0 {
		t.Fatalf("run 1 valuation POSTs = %d, want 0", n)
	}
	if a := anchorFor(t, mock, integSureAccountA); !a.Equal(decimal.RequireFromString(histAnchorA)) {
		t.Fatalf("anchor A after PATCH = %s, want %s", a, histAnchorA)
	}
	if b := anchorFor(t, mock, integSureAccountB); !b.IsZero() {
		t.Fatalf("anchor B = %s, want 0", b)
	}
	out := logs.String()
	if strings.Count(out, "starting valuation changed") != 1 {
		t.Fatalf("want exactly one valuation change log line, got:\n%s", out)
	}
	for _, want := range []string{"level=INFO", "account=" + integActualAccountA, "old_amount=0", "new_amount=" + histAnchorA} {
		if !strings.Contains(out, want) {
			t.Fatalf("valuation log lacks %q:\n%s", want, out)
		}
	}

	// Run 2: nothing for the anchors (case B).
	h.run(false)
	muts = mock.takeMutations()
	if n := valuationPatches(muts) + valuationPosts(muts); n != 0 {
		t.Fatalf("run 2 valuation writes = %d, want 0", n)
	}
	if len(muts) != 0 {
		t.Fatalf("run 2 sent %d mutating requests, want 0", len(muts))
	}

	// Run 3: empty state. Both anchors are adopted, never re-created or
	// PATCHed, because their amounts match.
	fresh := newHistHarness(t, mock, filepath.Join(dir, "fresh.db"), histExport(), histHistory, false, false)
	if _, err := fresh.engine.Run(context.Background(), false); err != nil {
		t.Fatalf("run 3: %v", err)
	}
	muts = mock.takeMutations()
	if n := valuationPatches(muts) + valuationPosts(muts); n != 0 {
		t.Fatalf("run 3 (empty state) valuation writes = %d, want 0 (adopted)", n)
	}
	for _, acct := range []string{integActualAccountA, integActualAccountB} {
		if _, found, _ := fresh.store.GetEntity(sourceActual, entityValuation, acct); !found {
			t.Fatalf("run 3 did not record the adopted anchor")
		}
	}
	_ = anchorFor(t, mock, integSureAccountA) // still exactly one valuation
	_ = anchorFor(t, mock, integSureAccountB)
}

// Dry-run with the history window and a changed anchor sends no write and
// stores nothing.
func TestHistoryDryRunWritesNothing(t *testing.T) {
	mock := integWFMock()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	h := newHistHarness(t, mock, dbPath, histExport(), histHistory, true, true)
	sum := h.run(true)
	if !sum.DryRun || sum.Created == 0 {
		t.Fatalf("dry-run summary %s, want planned creates", sum)
	}
	if n := len(mock.takeMutations()); n != 0 {
		t.Fatalf("dry-run sent %d mutating requests, want 0", n)
	}
	for _, table := range []string{"sync_entities", "sync_pairs", "sync_runs"} {
		if n := integRowCount(t, dbPath, table); n != 0 {
			t.Fatalf("dry-run wrote %d rows to %s, want 0", n, table)
		}
	}
}
