package syncer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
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

// histPayeeID names every history fixture row. Sure rejects a non-transfer
// transaction with a blank name, and the name comes from the payee (PR #44).
const histPayeeID = "hist-payee"

func histRow(id, account string, cents int64, date string) actual.Transaction {
	f := false
	acc := account
	payee := histPayeeID
	return actual.Transaction{
		ID: id, AccountID: &acc, Amount: cents, Date: date, Payee: &payee,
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
		Payees:      []actual.Payee{{ID: histPayeeID, Name: name("History Payee")}},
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

// sha256File hashes a file, so a test can prove it was not written.
func sha256File(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Base(path), err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Dry-run starts from a non-empty state that holds an anchor needing a PATCH
// (created at 0 by the old export) and history rows not yet synced. It counts
// the planned PATCH and creates, but sends no mutating request and leaves the
// state file byte-for-byte unchanged.
func TestHistoryDryRunWritesNothing(t *testing.T) {
	mock := integWFMock()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	seed := newHistHarness(t, mock, dbPath, exportFrom(histExport(), histStart), histStart, false, false)
	seed.run(false)
	if a := anchorFor(t, mock, integSureAccountA); !a.IsZero() {
		t.Fatalf("seed anchor = %s, want 0", a)
	}
	mock.takeMutations()
	if err := seed.store.Close(); err != nil {
		t.Fatalf("close seed store: %v", err)
	}
	before := sha256File(t, dbPath)
	entities := integRowCount(t, dbPath, "sync_entities")
	runs := integRowCount(t, dbPath, "sync_runs")

	// The client is NOT in dry-run mode, so any write the engine sends in
	// dry-run reaches the mock and fails the test. This checks the engine's own
	// guard, not the client's.
	srv := httptest.NewServer(mock)
	t.Cleanup(srv.Close)
	client, err := sure.New(
		config.Config{SureBaseURL: srv.URL, SureAPIKey: integAPIKey, RateLimitRPS: integRateLimitRPS},
		sure.WithSleep(integNoSleep), sure.WithLimiterSleep(integNoSleep),
	)
	if err != nil {
		t.Fatalf("build sure client: %v", err)
	}
	ro, err := state.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("open read-only store: %v", err)
	}
	t.Cleanup(func() { _ = ro.Close() })
	logs := captureLogs(t)
	e := New(Deps{
		Reader: &integReader{export: histExport()}, Sure: client, Store: ro,
		AccountMap:       map[string]string{integActualAccountA: integSureAccountA, integActualAccountB: integSureAccountB},
		ActualCurrency:   map[string]string{integActualAccountA: "EUR", integActualAccountB: "EUR"},
		StartDate:        histStart,
		HistoryStartDate: histHistory,
		WFReader:         &fakeWFReader{rows: histWFRows()},
		WFAccountMap:     map[string]string{integWFAccount: integSureInvest},
	})
	sum, err := e.Run(context.Background(), true)
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if !sum.DryRun || sum.Updated != 1 || sum.Created == 0 || sum.Errors != 0 {
		t.Fatalf("dry-run summary %s, want 1 planned anchor update and planned creates", sum)
	}
	if !strings.Contains(logs.String(), "old_amount=0 new_amount="+histAnchorA) {
		t.Fatalf("dry-run did not log the planned anchor change:\n%s", logs.String())
	}
	if n := len(mock.takeMutations()); n != 0 {
		t.Fatalf("dry-run sent %d mutating requests, want 0", n)
	}
	if a := anchorFor(t, mock, integSureAccountA); !a.IsZero() {
		t.Fatalf("dry-run changed the Sure anchor to %s", a)
	}
	if err := ro.Close(); err != nil {
		t.Fatalf("close read-only store: %v", err)
	}
	if after := sha256File(t, dbPath); after != before {
		t.Fatal("dry-run changed the state file")
	}
	if integRowCount(t, dbPath, "sync_entities") != entities || integRowCount(t, dbPath, "sync_runs") != runs {
		t.Fatal("dry-run changed the state row counts")
	}
}

// F1: a row synced after start_date and then re-dated in Actual to on or
// before start_date is now counted in the anchor, so its Sure copy is deleted
// (case D). A second run sends nothing.
func TestHistoryRowRedatedBeforeStartIsDeleted(t *testing.T) {
	for _, history := range []string{histStart, histHistory} {
		mock := integWFMock()
		h := newHistHarness(t, mock, filepath.Join(t.TempDir(), "s.db"), histExport(), history, false, false)
		h.run(false)
		mock.takeMutations()
		sureID := h.sureIDFor(hist2026ID)

		// Re-date to start_date (history = start) or before history (2024).
		redated := "2026-01-01"
		if history == histHistory {
			redated = "2024-12-31"
		}
		idx := h.reader.indexOf(t, hist2026ID)
		txs := append([]actual.Transaction(nil), h.reader.export.Transactions...)
		txs[idx].Date = redated
		h.reader.export.Transactions = txs

		sum := h.run(false)
		muts := mock.takeMutations()
		if countMutations(muts, http.MethodDelete, "/api/v1/transactions/"+sureID) != 1 || sum.Deleted != 1 {
			t.Fatalf("history %q: re-dated row not deleted once: %s", history, sum)
		}
		if a := anchorFor(t, mock, integSureAccountA); !a.Equal(decimal.RequireFromString("1007.5")) {
			t.Fatalf("history %q: anchor = %s, want 1007.5 (now includes the re-dated row)", history, a)
		}
		if n := len(h.mock.takeMutations()); n != 0 {
			t.Fatalf("history %q: stray mutations", history)
		}
		if n := len(func() []integMutation { h.run(false); return mock.takeMutations() }()); n != 0 {
			t.Fatalf("history %q: second run sent %d mutating requests, want 0", history, n)
		}
	}
}

// histTransfer returns two linked transfer legs between accounts A and B.
func histTransfer(idA, dateA, idB, dateB string, cents int64) (actual.Transaction, actual.Transaction) {
	a := histRow(idA, integActualAccountA, -cents, dateA)
	b := histRow(idB, integActualAccountB, cents, dateB)
	a.TransferID, b.TransferID = &idB, &idA
	return a, b
}

func txByExternalSuffix(m *integSureMock, sourceID string) *integTx {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.txs {
		if strings.HasSuffix(t.externalID, sourceID) {
			return t
		}
	}
	return nil
}

// F2: a bank-to-bank pair with one leg outside the window and one inside
// syncs the inside leg as a plain unlinked row (as when the export started at
// start_date), and the outside leg not at all. A pair inside the window links
// both legs (F3c).
func TestHistoryTransferPairStraddlingAndInside(t *testing.T) {
	export := histExport()
	outA, inB := histTransfer("tr-out-a", "2024-12-30", "tr-in-b", "2025-01-02", 7000)
	inA, inB2 := histTransfer("tr-both-a", "2025-05-05", "tr-both-b", "2025-05-05", 3000)
	export.Transactions = append(export.Transactions, outA, inB, inA, inB2)

	mock := integWFMock()
	h := newHistHarness(t, mock, filepath.Join(t.TempDir(), "s.db"), export, histHistory, false, false)
	h.run(false)

	if txByExternalSuffix(mock, "tr-out-a") != nil {
		t.Fatal("the pre-window leg was synced")
	}
	in := txByExternalSuffix(mock, "tr-in-b")
	if in == nil {
		t.Fatal("the in-window leg of a straddling pair was not synced")
	}
	if in.transferAccountID != "" || in.accountID != integSureAccountB || !in.amount.Equal(decimal.RequireFromString("70")) {
		t.Fatalf("straddling leg = %+v, want a plain unlinked 70.00 row on account B", *in)
	}
	pairs, err := h.store.ListPairs(sourceActual, false)
	if err != nil {
		t.Fatalf("list pairs: %v", err)
	}
	if len(pairs) != 1 || (pairs[0].LegASourceID != "tr-both-a" && pairs[0].LegBSourceID != "tr-both-a") {
		t.Fatalf("pairs = %+v, want only the in-window pair", pairs)
	}
	a, b := txByExternalSuffix(mock, "tr-both-a"), txByExternalSuffix(mock, "tr-both-b")
	if a == nil || b == nil || a.transferAccountID != integSureAccountB || b.transferAccountID != integSureAccountA {
		t.Fatal("the in-window pair is not two legs linked to each other")
	}
	mock.takeMutations()
	h.run(false)
	if n := len(mock.takeMutations()); n != 0 {
		t.Fatalf("second run sent %d mutating requests, want 0", n)
	}
}

// F2 (Wealthfolio): a Wealthfolio transfer inside the window whose only Actual
// match is before the window is not matched to it, so no pair is created and
// the pre-window row is not synced. The reverse (the Wealthfolio leg before
// the window, the Actual leg inside) leaves the Actual row as a plain row.
func TestHistoryWFTransferStraddling(t *testing.T) {
	transfer := func(id, date, amount string) wealthfolio.Activity {
		return wealthfolio.Activity{
			ID: id, AccountID: wfStr(integWFAccount), ActivityType: wfStr("TRANSFER_IN"), Status: wfStr("POSTED"),
			Currency: wfStr("EUR"), Date: wfDate(date), Amount: wfDec(amount),
		}
	}
	export := histExport()
	export.Transactions = append(export.Transactions,
		histRow("bank-pre", integActualAccountA, -20000, "2024-12-31"), // matches wf-in (1 day apart)
		histRow("bank-in", integActualAccountA, -30000, "2025-01-01"),  // matches wf-pre (1 day apart)
	)
	mock := integWFMock()
	srv := httptest.NewServer(mock)
	t.Cleanup(srv.Close)
	client, err := sure.New(
		config.Config{SureBaseURL: srv.URL, SureAPIKey: integAPIKey, RateLimitRPS: integRateLimitRPS},
		sure.WithSleep(integNoSleep), sure.WithLimiterSleep(integNoSleep),
	)
	if err != nil {
		t.Fatalf("build sure client: %v", err)
	}
	store, err := state.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	e := New(Deps{
		Reader: &integReader{export: export}, Sure: client, Store: store,
		AccountMap:       map[string]string{integActualAccountA: integSureAccountA, integActualAccountB: integSureAccountB},
		ActualCurrency:   map[string]string{integActualAccountA: "EUR", integActualAccountB: "EUR"},
		StartDate:        histStart,
		HistoryStartDate: histHistory,
		WFReader:         &fakeWFReader{rows: []wealthfolio.Activity{transfer("wf-in", "2025-01-01", "200"), transfer("wf-pre", "2024-12-31", "300")}},
		WFAccountMap:     map[string]string{integWFAccount: integSureInvest},
		WFTransferMap:    map[string]string{integWFAccount: integActualAccountA},
	})
	sum, err := e.Run(context.Background(), false)
	if err != nil || sum.Errors != 0 {
		t.Fatalf("run: err=%v sum=%s", err, sum)
	}
	if pairs, _ := store.ListPairs(sourceWealthfolio, false); len(pairs) != 0 {
		t.Fatalf("wealthfolio pairs = %+v, want none", pairs)
	}
	if txByExternalSuffix(mock, "bank-pre") != nil {
		t.Fatal("the pre-window Actual row was synced")
	}
	in := txByExternalSuffix(mock, "bank-in")
	if in == nil || in.transferAccountID != "" {
		t.Fatal("the in-window Actual row did not sync as a plain row")
	}
}

// A Wealthfolio transfer on the history start has two Actual candidates of
// the same amount: a closer one the day before (outside the window, 1 day
// apart) and an in-window one 2 days later. The in-window candidate must win; the
// pre-window row must never take the match.
func TestHistoryWFTransferInWindowCandidateWins(t *testing.T) {
	transfer := wealthfolio.Activity{
		ID: "wf-t", AccountID: wfStr(integWFAccount), ActivityType: wfStr("TRANSFER_IN"), Status: wfStr("POSTED"),
		Currency: wfStr("EUR"), Date: wfDate(histHistory), Amount: wfDec("250"),
	}
	export := histExport()
	export.Transactions = append(export.Transactions,
		histRow("bank-close", integActualAccountA, -25000, "2024-12-31"), // before history: 1 day away
		histRow("bank-far", integActualAccountA, -25000, "2025-01-03"),   // inside the window: 2 days away
	)
	mock := integWFMock()
	srv := httptest.NewServer(mock)
	t.Cleanup(srv.Close)
	client, err := sure.New(
		config.Config{SureBaseURL: srv.URL, SureAPIKey: integAPIKey, RateLimitRPS: integRateLimitRPS},
		sure.WithSleep(integNoSleep), sure.WithLimiterSleep(integNoSleep),
	)
	if err != nil {
		t.Fatalf("build sure client: %v", err)
	}
	store, err := state.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	e := New(Deps{
		Reader: &integReader{export: export}, Sure: client, Store: store,
		AccountMap:       map[string]string{integActualAccountA: integSureAccountA, integActualAccountB: integSureAccountB},
		ActualCurrency:   map[string]string{integActualAccountA: "EUR", integActualAccountB: "EUR"},
		StartDate:        histStart,
		HistoryStartDate: histHistory,
		WFReader:         &fakeWFReader{rows: []wealthfolio.Activity{transfer}},
		WFAccountMap:     map[string]string{integWFAccount: integSureInvest},
		WFTransferMap:    map[string]string{integWFAccount: integActualAccountA},
	})
	sum, err := e.Run(context.Background(), false)
	if err != nil || sum.Errors != 0 {
		t.Fatalf("run: err=%v sum=%s", err, sum)
	}
	pairs, err := store.ListPairs(sourceWealthfolio, false)
	if err != nil {
		t.Fatalf("list pairs: %v", err)
	}
	if len(pairs) != 1 {
		t.Fatalf("wealthfolio pairs = %d, want 1", len(pairs))
	}
	if pairs[0].LegASourceID != "bank-far" && pairs[0].LegBSourceID != "bank-far" {
		t.Fatalf("pair legs = %s / %s, want the in-window bank-far", pairs[0].LegASourceID, pairs[0].LegBSourceID)
	}
	if txByExternalSuffix(mock, "bank-close") != nil {
		t.Fatal("the pre-window Actual row reached Sure")
	}
}

// F3a: tags only from rows inside the window are created.
func TestHistoryTagsOnlyFromWindow(t *testing.T) {
	export := histExport()
	old := histRow("tag-old", integActualAccountA, -100, "2024-05-05")
	old.Notes = wfStr("#OldTag")
	cur := histRow("tag-new", integActualAccountA, -100, "2025-05-05")
	cur.Notes = wfStr("#NewTag")
	export.Transactions = append(export.Transactions, old, cur)
	mock := integWFMock()
	h := newHistHarness(t, mock, filepath.Join(t.TempDir(), "s.db"), export, histHistory, false, false)
	h.run(false)
	names := map[string]bool{}
	mock.mu.Lock()
	for _, tg := range mock.tags {
		names[tg.Name] = true
	}
	mock.mu.Unlock()
	if names["OldTag"] || !names["NewTag"] {
		t.Fatalf("tags = %v, want NewTag only", names)
	}
}

// F3b: a split parent inside the window syncs; one before the window does not.
func TestHistorySplitParentWindow(t *testing.T) {
	split := func(id, date string) actual.Transaction {
		p := histRow(id, integActualAccountA, -1000, date)
		tr := true
		p.IsParent = &tr
		for i, c := range []int64{-600, -400} {
			k := histRow(fmt.Sprintf("%s-k%d", id, i), integActualAccountA, c, date)
			k.IsChild, k.ParentID = &tr, &p.ID
			p.Subtransactions = append(p.Subtransactions, k)
		}
		return p
	}
	export := histExport()
	export.Transactions = append(export.Transactions, split("split-old", "2024-08-08"), split("split-new", "2025-08-08"))
	mock := integWFMock()
	h := newHistHarness(t, mock, filepath.Join(t.TempDir(), "s.db"), export, histHistory, false, false)
	h.run(false)
	if _, found, _ := h.store.GetEntity(sourceActual, entitySplit, "split-new"); !found {
		t.Fatal("the in-window split parent was not synced")
	}
	if _, found, _ := h.store.GetEntity(sourceActual, entitySplit, "split-old"); found {
		t.Fatal("the pre-window split parent was synced")
	}
	if txByExternalSuffix(mock, "split-old") != nil {
		t.Fatal("the pre-window split parent reached Sure")
	}
}

// Default config (history_start_date unset). Legs A and B, both after
// start_date, sync as one pair. A is then re-dated to exactly start_date. The
// export used to include start_date, so A stayed linked and the pair survived.
// The pair must not be deleted, B must stay in Sure (no DELETE for either
// leg), and the next run sends nothing.
func TestHistoryPairLegRedatedToStartDateKeepsPair(t *testing.T) {
	export := histExport()
	legA, legB := histTransfer("pair-a", "2026-02-01", "pair-b", "2026-02-01", 1500)
	export.Transactions = append(export.Transactions, legA, legB)
	mock := integWFMock()
	h := newHistHarness(t, mock, filepath.Join(t.TempDir(), "s.db"), export, "", false, false)
	h.run(false)
	pairs, err := h.store.ListPairs(sourceActual, false)
	if err != nil || len(pairs) != 1 {
		t.Fatalf("run 1 pairs = %d (err %v), want 1", len(pairs), err)
	}
	stored := pairs[0]
	mock.takeMutations()

	idx := h.reader.indexOf(t, "pair-a")
	txs := append([]actual.Transaction(nil), h.reader.export.Transactions...)
	txs[idx].Date = histStart
	h.reader.export.Transactions = txs

	h.run(false)
	for _, m := range mock.takeMutations() {
		if m.method == http.MethodDelete {
			t.Fatalf("run 2 sent DELETE %s, want no delete for either leg", m.path)
		}
	}
	pairs, err = h.store.ListPairs(sourceActual, false)
	if err != nil || len(pairs) != 1 || pairs[0].SureIDA != stored.SureIDA || pairs[0].SureIDB != stored.SureIDB {
		t.Fatalf("run 2 pairs = %+v (err %v), want the stored pair kept", pairs, err)
	}
	if b := txByExternalSuffix(mock, "pair-b"); b == nil {
		t.Fatal("leg B is gone from Sure")
	}
	if a := txByExternalSuffix(mock, "pair-a"); a == nil {
		t.Fatal("leg A is gone from Sure")
	}

	h.run(false)
	if n := len(mock.takeMutations()); n != 0 {
		t.Fatalf("run 3 sent %d mutating requests, want 0", n)
	}
}

// Default config: a Wealthfolio transfer has two Actual candidates of the same
// amount, one on start_date (outside the window, 1 day away) and one inside it
// (2 days away). The in-window one must win, and the start_date row, which the
// anchor counts, must never reach Sure.
func TestHistoryWFTransferStartDateCandidateLoses(t *testing.T) {
	transfer := wealthfolio.Activity{
		ID: "wf-t", AccountID: wfStr(integWFAccount), ActivityType: wfStr("TRANSFER_IN"), Status: wfStr("POSTED"),
		Currency: wfStr("EUR"), Date: wfDate("2026-01-02"), Amount: wfDec("250"),
	}
	export := histExport()
	export.Transactions = append(export.Transactions,
		histRow("bank-on-start", integActualAccountA, -25000, histStart), // 1 day away, outside the window
		histRow("bank-in", integActualAccountA, -25000, "2026-01-04"),    // 2 days away, inside
	)
	mock := integWFMock()
	h := newHistHarness(t, mock, filepath.Join(t.TempDir(), "s.db"), export, "", false, false)
	e := New(Deps{
		Reader: h.reader, Sure: h.engine.deps.Sure, Store: h.store,
		AccountMap:     map[string]string{integActualAccountA: integSureAccountA, integActualAccountB: integSureAccountB},
		ActualCurrency: map[string]string{integActualAccountA: "EUR", integActualAccountB: "EUR"},
		StartDate:      histStart,
		WFReader:       &fakeWFReader{rows: []wealthfolio.Activity{transfer}},
		WFAccountMap:   map[string]string{integWFAccount: integSureInvest},
		WFTransferMap:  map[string]string{integWFAccount: integActualAccountA},
	})
	sum, err := e.Run(context.Background(), false)
	if err != nil || sum.Errors != 0 {
		t.Fatalf("run: err=%v sum=%s", err, sum)
	}
	pairs, err := h.store.ListPairs(sourceWealthfolio, false)
	if err != nil || len(pairs) != 1 {
		t.Fatalf("wealthfolio pairs = %d (err %v), want 1", len(pairs), err)
	}
	if pairs[0].LegASourceID != "bank-in" && pairs[0].LegBSourceID != "bank-in" {
		t.Fatalf("pair legs = %s / %s, want bank-in", pairs[0].LegASourceID, pairs[0].LegBSourceID)
	}
	if txByExternalSuffix(mock, "bank-on-start") != nil {
		t.Fatal("the start_date Actual row reached Sure")
	}
}

// Default config: a synced split parent re-dated to start_date is counted in
// the anchor, so its Sure copy is deleted once; the next run sends nothing.
func TestHistorySplitRedatedToStartDateIsDeleted(t *testing.T) {
	tr := true
	p := histRow("split-x", integActualAccountA, -1000, "2026-03-03")
	p.IsParent = &tr
	for i, c := range []int64{-600, -400} {
		k := histRow(fmt.Sprintf("split-x-k%d", i), integActualAccountA, c, "2026-03-03")
		k.IsChild, k.ParentID = &tr, &p.ID
		p.Subtransactions = append(p.Subtransactions, k)
	}
	export := histExport()
	export.Transactions = append(export.Transactions, p)
	mock := integWFMock()
	h := newHistHarness(t, mock, filepath.Join(t.TempDir(), "s.db"), export, "", false, false)
	h.run(false)
	stored, found, _ := h.store.GetEntity(sourceActual, entitySplit, "split-x")
	if !found {
		t.Fatal("run 1 did not sync the split parent")
	}
	mock.takeMutations()

	idx := h.reader.indexOf(t, "split-x")
	txs := append([]actual.Transaction(nil), h.reader.export.Transactions...)
	txs[idx].Date = histStart
	for i := range txs[idx].Subtransactions {
		txs[idx].Subtransactions[i].Date = histStart
	}
	h.reader.export.Transactions = txs

	sum := h.run(false)
	muts := mock.takeMutations()
	deletes := 0
	for _, m := range muts {
		if m.method == http.MethodDelete {
			deletes++
		}
	}
	if deletes == 0 || sum.Deleted != 1 {
		t.Fatalf("run 2: deletes=%d summary=%s, want the split parent %s deleted", deletes, sum, stored.SureID)
	}
	if e, _, _ := h.store.GetEntity(sourceActual, entitySplit, "split-x"); !e.IsDeleted {
		t.Fatal("split state not marked deleted")
	}
	h.run(false)
	if n := len(mock.takeMutations()); n != 0 {
		t.Fatalf("run 3 sent %d mutating requests, want 0", n)
	}
}

// newHistWFTransferHarness is newHistHarness with one Wealthfolio transfer
// account paired with Actual account A, default config (history unset).
func newHistWFTransferHarness(t *testing.T, mock *integSureMock, export actual.Export, rows []wealthfolio.Activity) *integHarness {
	t.Helper()
	h := newHistHarness(t, mock, filepath.Join(t.TempDir(), "s.db"), export, "", false, false)
	h.engine = New(Deps{
		Reader: h.reader, Sure: h.engine.deps.Sure, Store: h.store,
		AccountMap:     map[string]string{integActualAccountA: integSureAccountA, integActualAccountB: integSureAccountB},
		ActualCurrency: map[string]string{integActualAccountA: "EUR", integActualAccountB: "EUR"},
		StartDate:      histStart,
		WFReader:       &fakeWFReader{rows: rows},
		WFAccountMap:   map[string]string{integWFAccount: integSureInvest},
		WFTransferMap:  map[string]string{integWFAccount: integActualAccountA},
	})
	return h
}

// Default config. A Wealthfolio transfer (2026-01-02) and its Actual bank leg
// (2026-01-03) sync as one pair. The Actual leg is then re-dated to exactly
// start_date. The stored pair must be kept: no DELETE for either Sure leg, the
// same Sure ids, and later runs send nothing.
func TestHistoryWFPairActualLegRedatedToStartDateKept(t *testing.T) {
	transfer := wealthfolio.Activity{
		ID: "wf-x", AccountID: wfStr(integWFAccount), ActivityType: wfStr("TRANSFER_IN"), Status: wfStr("POSTED"),
		Currency: wfStr("EUR"), Date: wfDate("2026-01-02"), Amount: wfDec("250"),
	}
	export := histExport()
	export.Transactions = append(export.Transactions, histRow("bank-x", integActualAccountA, -25000, "2026-01-03"))
	mock := integWFMock()
	h := newHistWFTransferHarness(t, mock, export, []wealthfolio.Activity{transfer})

	h.run(false)
	pairs, err := h.store.ListPairs(sourceWealthfolio, false)
	if err != nil || len(pairs) != 1 {
		t.Fatalf("run 1 wealthfolio pairs = %d (err %v), want 1", len(pairs), err)
	}
	stored := pairs[0]
	mock.takeMutations()

	idx := h.reader.indexOf(t, "bank-x")
	txs := append([]actual.Transaction(nil), h.reader.export.Transactions...)
	txs[idx].Date = histStart
	h.reader.export.Transactions = txs

	for run := 2; run <= 3; run++ {
		h.run(false)
		muts := mock.takeMutations()
		// No transaction write of any kind: no DELETE of either leg, and no
		// PATCH or POST (pass 2 must not update the pair). The anchor
		// valuation PATCH is allowed, because the re-dated row changes it.
		if n := txWrites(muts); n != 0 {
			t.Fatalf("run %d sent %d transaction writes, want 0: %+v", run, n, muts)
		}
		if run == 3 && len(muts) != 0 {
			// Run 3 sends nothing at all.
			t.Fatalf("run 3 sent %d mutating requests, want 0", len(muts))
		}
		pairs, err = h.store.ListPairs(sourceWealthfolio, false)
		if err != nil || len(pairs) != 1 || pairs[0].SureIDA != stored.SureIDA || pairs[0].SureIDB != stored.SureIDB {
			t.Fatalf("run %d wealthfolio pairs = %+v (err %v), want the stored pair kept", run, pairs, err)
		}
	}
}

// txWrites counts POST, PATCH, PUT and DELETE requests on transactions.
func txWrites(muts []integMutation) int {
	n := 0
	for _, m := range muts {
		if strings.HasPrefix(m.path, "/api/v1/transactions") {
			n++
		}
	}
	return n
}

// countExternalID counts the Sure transactions that carry exactly ext.
func countExternalID(m *integSureMock, ext string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, t := range m.txs {
		if t.externalID == ext {
			n++
		}
	}
	return n
}

// keepOnlyRows are the F1/F2 fixture rows (default config, start 2026-01-01):
// W1 is a transfer on start_date and W2 one the next day, both 250.00; bank-s
// is an Actual row on start_date and bank-i one on 2026-01-03.
func keepOnlyTransfer(id, date string) wealthfolio.Activity {
	return wealthfolio.Activity{
		ID: id, AccountID: wfStr(integWFAccount), ActivityType: wfStr("TRANSFER_IN"), Status: wfStr("POSTED"),
		Currency: wfStr("EUR"), Date: wfDate(date), Amount: wfDec("250"),
	}
}

// A stored pair W2/bank-i exists. A same-amount transfer W1 on start_date and
// an Actual row bank-s on start_date are then added. W2 must keep its pair
// with bank-i; bank-i must not also be POSTed as a plain row (it would be in
// Sure twice); nothing is deleted; runs 2 and 3 send no transaction writes.
func TestHistoryWFKeepOnlyForStoredBankLeg(t *testing.T) {
	export := histExport()
	export.Transactions = append(export.Transactions, histRow("bank-i", integActualAccountA, -25000, "2026-01-03"))
	mock := integWFMock()
	h := newHistWFTransferHarness(t, mock, export, []wealthfolio.Activity{keepOnlyTransfer("W2", "2026-01-02")})
	h.run(false)
	pairs, err := h.store.ListPairs(sourceWealthfolio, false)
	if err != nil || len(pairs) != 1 || pairs[0].PairID != "W2" || pairs[0].LegBSourceID != "bank-i" {
		t.Fatalf("run 1 pairs = %+v (err %v), want W2/bank-i", pairs, err)
	}
	stored := pairs[0]
	mock.takeMutations()

	// Add W1 and bank-s, both on start_date.
	h.reader.export.Transactions = append(append([]actual.Transaction(nil), h.reader.export.Transactions...),
		histRow("bank-s", integActualAccountA, -25000, histStart))
	h.engine.deps.WFReader = &fakeWFReader{rows: []wealthfolio.Activity{
		keepOnlyTransfer("W1", histStart), keepOnlyTransfer("W2", "2026-01-02"),
	}}

	for run := 2; run <= 3; run++ {
		h.run(false)
		muts := mock.takeMutations()
		if n := txWrites(muts); n != 0 {
			t.Fatalf("run %d sent %d transaction writes, want 0: %+v", run, n, muts)
		}
		if n := countExternalID(mock, "actual:bank-i"); n != 0 {
			t.Fatalf("run %d: bank-i was also POSTed as a plain row (%d), so it is in Sure twice", run, n)
		}
		pairs, err = h.store.ListPairs(sourceWealthfolio, false)
		if err != nil || len(pairs) != 1 || pairs[0].PairID != "W2" || pairs[0].SureIDA != stored.SureIDA || pairs[0].SureIDB != stored.SureIDB {
			t.Fatalf("run %d pairs = %+v (err %v), want the stored W2 pair kept", run, pairs, err)
		}
	}
}

// Fresh state, the same rows as TestHistoryWFKeepOnlyForStoredBankLeg. W2 must
// create the pair W2/bank-i. On main (c0b97c1) the same fixture gives that
// pair: there W1 (on start_date) is matched first and takes bank-s (0 days
// apart), leaving bank-i for W2, and only W2/bank-i has both legs after
// start_date. Here W1 is outside the window and never offered bank-i.
func TestHistoryWFFreshStateMatchesMain(t *testing.T) {
	export := histExport()
	export.Transactions = append(export.Transactions,
		histRow("bank-s", integActualAccountA, -25000, histStart),
		histRow("bank-i", integActualAccountA, -25000, "2026-01-03"))
	mock := integWFMock()
	h := newHistWFTransferHarness(t, mock, export, []wealthfolio.Activity{
		keepOnlyTransfer("W1", histStart), keepOnlyTransfer("W2", "2026-01-02"),
	})
	h.run(false)
	pairs, err := h.store.ListPairs(sourceWealthfolio, false)
	if err != nil || len(pairs) != 1 || pairs[0].PairID != "W2" || pairs[0].LegBSourceID != "bank-i" {
		t.Fatalf("pairs = %+v (err %v), want exactly W2/bank-i", pairs, err)
	}
	if n := countExternalID(mock, "actual:bank-i") + countExternalID(mock, "actual:bank-s"); n != 0 {
		t.Fatalf("%d plain bank rows in Sure, want 0", n)
	}
	mock.takeMutations()
	h.run(false)
	if n := len(mock.takeMutations()); n != 0 {
		t.Fatalf("run 2 sent %d mutating requests, want 0", n)
	}
}

// A stored pair W/bank-old exists. bank-old is then removed from Actual, and
// a different same-amount row bank-new appears on start_date. Pass 2 matches W
// to bank-new, but that is not the stored bank leg, so the stored pair is not
// kept on it: it is removed (case D) and nothing new is created.
func TestHistoryWFKeepOnlyRequiresSameBankLeg(t *testing.T) {
	export := histExport()
	export.Transactions = append(export.Transactions, histRow("bank-old", integActualAccountA, -25000, "2026-01-03"))
	mock := integWFMock()
	h := newHistWFTransferHarness(t, mock, export, []wealthfolio.Activity{keepOnlyTransfer("W", "2026-01-02")})
	h.run(false)
	if pairs, _ := h.store.ListPairs(sourceWealthfolio, false); len(pairs) != 1 || pairs[0].LegBSourceID != "bank-old" {
		t.Fatalf("run 1 pairs = %+v, want W/bank-old", pairs)
	}
	mock.takeMutations()

	h.reader.remove(t, "bank-old")
	h.reader.export.Transactions = append(append([]actual.Transaction(nil), h.reader.export.Transactions...),
		histRow("bank-new", integActualAccountA, -25000, histStart))
	h.run(false)
	if pairs, _ := h.store.ListPairs(sourceWealthfolio, false); len(pairs) != 0 {
		t.Fatalf("run 2 pairs = %+v, want the stale pair removed", pairs)
	}
	if n := countExternalID(mock, "actual:bank-new") + countExternalID(mock, "wealthfolio:W"); n != 0 {
		t.Fatalf("run 2 left or created %d records for the start_date row or W, want 0", n)
	}
}
