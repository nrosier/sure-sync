package syncer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"sure-sync/internal/actual"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
	"sure-sync/internal/wealthfolio"
)

// Compile-time check: the real Wealthfolio client satisfies WFReader.
var _ WFReader = (*wealthfolio.Client)(nil)

// fakeWFReader returns fixed activity rows or an error.
type fakeWFReader struct {
	rows []wealthfolio.Activity
	err  error
}

func (f *fakeWFReader) SearchActivities(context.Context) ([]wealthfolio.Activity, error) {
	return f.rows, f.err
}

// wfSure records every write and can fail trade creates by ticker and
// category creates.
type wfSure struct {
	*fakeSure
	mu           sync.Mutex
	seq          int
	trades       []sure.TradeRequest
	tradeDeletes []string
	txCreates    []sure.TransactionRequest
	txUpdates    []txUpdate
	txDeletes    []string
	catCreates   []sure.CategoryRequest
	catErr       error
	tradeErr     map[string]error
}

func newWFSure() *wfSure {
	return &wfSure{
		fakeSure: &fakeSure{accounts: []sure.Account{
			{ID: "sure-bank", Name: "Bank"},
			{ID: "sure-inv", Name: "Investments"},
		}},
		tradeErr: map[string]error{},
	}
}

func (s *wfSure) nextID(prefix string) string {
	s.seq++
	return fmt.Sprintf("%s-%d", prefix, s.seq)
}

func (s *wfSure) CreateCategory(_ context.Context, req sure.CategoryRequest) (*sure.Category, error) {
	s.fakeSure.write("CreateCategory")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.catCreates = append(s.catCreates, req)
	if s.catErr != nil {
		return nil, s.catErr
	}
	return &sure.Category{ID: "sure-cat-tax", Name: req.Name}, nil
}

func (s *wfSure) CreateTrade(_ context.Context, req sure.TradeRequest) (*sure.Trade, error) {
	s.fakeSure.write("CreateTrade")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trades = append(s.trades, req)
	if err := s.tradeErr[req.Ticker]; err != nil {
		return nil, err
	}
	return &sure.Trade{ID: s.nextID("sure-trade")}, nil
}

func (s *wfSure) DeleteTrade(_ context.Context, id string) error {
	s.fakeSure.write("DeleteTrade")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tradeDeletes = append(s.tradeDeletes, id)
	return nil
}

func (s *wfSure) CreateTransaction(_ context.Context, req sure.TransactionRequest) (*sure.Transaction, error) {
	s.fakeSure.write("CreateTransaction")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.txCreates = append(s.txCreates, req)
	return &sure.Transaction{ID: s.nextID("sure-tx")}, nil
}

func (s *wfSure) UpdateTransaction(_ context.Context, id string, req sure.TransactionRequest) (*sure.Transaction, error) {
	s.fakeSure.write("UpdateTransaction")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.txUpdates = append(s.txUpdates, txUpdate{id: id, req: req})
	return &sure.Transaction{ID: id}, nil
}

func (s *wfSure) DeleteTransaction(_ context.Context, id string) error {
	s.fakeSure.write("DeleteTransaction")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.txDeletes = append(s.txDeletes, id)
	return nil
}

// wfStore is an in-memory Store for entities and pairs. It counts data
// writes only (StartRun and FinishRun are counted separately).
type wfStore struct {
	mu       sync.Mutex
	entities map[string]state.Entity
	pairs    map[string]state.Pair
	writes   int
	runs     int
}

func newWFStore() *wfStore {
	return &wfStore{entities: map[string]state.Entity{}, pairs: map[string]state.Pair{}}
}

func wfEntityKey(source, typ, id string) string { return source + "|" + typ + "|" + id }

func (m *wfStore) GetEntity(source, typ, id string) (state.Entity, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entities[wfEntityKey(source, typ, id)]
	return e, ok, nil
}

func (m *wfStore) UpsertEntity(e state.Entity) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writes++
	m.entities[wfEntityKey(e.Source, e.EntityType, e.SourceID)] = e
	return nil
}

func (m *wfStore) MarkDeleted(source, typ, id string, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writes++
	k := wfEntityKey(source, typ, id)
	e, ok := m.entities[k]
	if !ok {
		return errors.New("no entity")
	}
	e.IsDeleted = true
	m.entities[k] = e
	return nil
}

func (m *wfStore) ListEntities(source, typ string, includeDeleted bool) ([]state.Entity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []state.Entity
	for _, e := range m.entities {
		if e.Source == source && e.EntityType == typ && (includeDeleted || !e.IsDeleted) {
			out = append(out, e)
		}
	}
	return out, nil
}

func (m *wfStore) StartRun(time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runs++
	return 1, nil
}

func (m *wfStore) FinishRun(int64, string, state.Counts, string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runs++
	return nil
}

func (m *wfStore) GetPair(source, id string) (state.Pair, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.pairs[source+"|"+id]
	return p, ok, nil
}

func (m *wfStore) UpsertPair(p state.Pair) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writes++
	m.pairs[p.Source+"|"+p.PairID] = p
	return nil
}

func (m *wfStore) MarkPairDeleted(source, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writes++
	p := m.pairs[source+"|"+id]
	p.IsDeleted = true
	m.pairs[source+"|"+id] = p
	return nil
}

func (m *wfStore) ListPairs(source string, includeDeleted bool) ([]state.Pair, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []state.Pair
	for _, p := range m.pairs {
		if p.Source == source && (includeDeleted || !p.IsDeleted) {
			out = append(out, p)
		}
	}
	return out, nil
}

func (m *wfStore) dataWrites() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writes
}

func (m *wfStore) entity(source, typ, id string) (state.Entity, bool) {
	e, ok, _ := m.GetEntity(source, typ, id)
	return e, ok
}

// Activity builders.

func wfStr(s string) *string { return &s }

func wfDec(s string) *decimal.Decimal {
	d := decimal.RequireFromString(s)
	return &d
}

// wfDate turns YYYY-MM-DD into the Wealthfolio date-time form.
func wfDate(d string) string { return d + "T00:00:00.000+01:00" }

func wfBuy(id, account, date, qty, price string) wealthfolio.Activity {
	return wealthfolio.Activity{
		ID: id, AccountID: wfStr(account), ActivityType: wfStr("BUY"), Status: wfStr("POSTED"),
		Currency: wfStr("EUR"), Date: wfDate(date), Symbol: wfStr("TICK.A"),
		Quantity: wfDec(qty), UnitPrice: wfDec(price), Fee: wfDec("1"),
	}
}

func wfDividend(id, account, date, amount, tax string) wealthfolio.Activity {
	return wealthfolio.Activity{
		ID: id, AccountID: wfStr(account), ActivityType: wfStr("DIVIDEND"), Status: wfStr("POSTED"),
		Currency: wfStr("USD"), Date: wfDate(date), Symbol: wfStr("TICK.B"),
		Amount: wfDec(amount), Tax: wfDec(tax),
	}
}

func wfTransfer(id, account, typ, date, amount string) wealthfolio.Activity {
	return wealthfolio.Activity{
		ID: id, AccountID: wfStr(account), ActivityType: wfStr(typ), Status: wfStr("POSTED"),
		Currency: wfStr("EUR"), Date: wfDate(date), Amount: wfDec(amount),
	}
}

// wfExport is an Actual budget with one bank account and the given rows.
func wfExport(rows ...actual.Transaction) actual.Export {
	f := false
	name := func(s string) *string { return &s }
	return actual.Export{
		Version:      1,
		Status:       "ok",
		Accounts:     []actual.Account{{ID: "acc-bank", Name: name("Bank"), Closed: &f, OffBudget: &f}},
		Preferences:  &actual.Preferences{DefaultCurrencyCode: "EUR"},
		Transactions: rows,
	}
}

func wfDeps(fs *wfSure, st *wfStore, export actual.Export, rows ...wealthfolio.Activity) Deps {
	return Deps{
		Reader:        &fakeReader{export: export},
		Sure:          fs,
		Store:         st,
		AccountMap:    map[string]string{"acc-bank": "sure-bank"},
		StartDate:     testStart,
		WFReader:      &fakeWFReader{rows: rows},
		WFAccountMap:  map[string]string{"wf-inv": "sure-inv"},
		WFTransferMap: map[string]string{"wf-inv": "acc-bank"},
	}
}

// runWF runs only the Wealthfolio stage.
func runWF(t *testing.T, deps Deps, dryRun bool) Summary {
	t.Helper()
	e := New(deps)
	withStages(e, stage{name: "wealthfolio", run: syncWealthfolioActivities})
	sum, err := e.Run(context.Background(), dryRun)
	if err != nil {
		t.Fatalf("Run error = %v, want nil", err)
	}
	return sum
}

func TestWF_FourCases(t *testing.T) {
	st := newWFStore()
	fs := newWFSure()
	rows := []wealthfolio.Activity{
		wfBuy("a-b", "wf-inv", "2026-12-03", "2", "10"),
		wfBuy("a-c", "wf-inv", "2026-12-04", "3", "10"),
		wfBuy("a-d", "wf-inv", "2026-12-05", "4", "10"),
	}
	// Run 1: three creates (case A).
	sum := runWF(t, wfDeps(fs, st, wfExport(), rows...), false)
	if sum.Created != 3 || len(fs.trades) != 3 {
		t.Fatalf("run 1 created=%d trades=%d, want 3 and 3", sum.Created, len(fs.trades))
	}
	// Each trade sends a ticker, its own currency, and no manual ticker.
	for _, tr := range fs.trades {
		if tr.Ticker != "TICK.A" || tr.ManualTicker != "" || tr.Currency != "EUR" || tr.AccountID != "sure-inv" {
			t.Errorf("trade = %+v, want ticker, EUR, sure-inv", tr)
		}
	}
	// Trades are processed in (date, SourceID) order.
	if !fs.trades[0].Qty.Equal(decimal.NewFromInt(2)) || !fs.trades[2].Qty.Equal(decimal.NewFromInt(4)) {
		t.Errorf("trades out of date order")
	}
	storedD, _ := st.entity(sourceWealthfolio, entityTrade, "a-d")

	// Run 2: a-b unchanged (B), a-c changed (C), a-d gone (D).
	fs2 := newWFSure()
	sum = runWF(t, wfDeps(fs2, st, wfExport(),
		wfBuy("a-b", "wf-inv", "2026-12-03", "2", "10"),
		wfBuy("a-c", "wf-inv", "2026-12-04", "5", "10"),
	), false)
	if sum.Created != 0 || sum.Updated != 1 || sum.Deleted != 1 {
		t.Errorf("run 2 created=%d updated=%d deleted=%d, want 0, 1, 1", sum.Created, sum.Updated, sum.Deleted)
	}
	if len(fs2.trades) != 1 {
		t.Errorf("run 2 creates = %d, want 1 (recreated a-c)", len(fs2.trades))
	}
	if len(fs2.tradeDeletes) != 2 {
		t.Errorf("run 2 deletes = %v, want a-c's old trade and a-d", fs2.tradeDeletes)
	}
	if e, _ := st.entity(sourceWealthfolio, entityTrade, "a-d"); !e.IsDeleted || e.SureID != storedD.SureID {
		t.Errorf("a-d entity = %+v, want marked deleted", e)
	}
}

func TestWF_ChangedTradeDeleteRecreate(t *testing.T) {
	st := newWFStore()
	runWF(t, wfDeps(newWFSure(), st, wfExport(), wfBuy("a-1", "wf-inv", "2026-12-03", "2", "10")), false)
	old, _ := st.entity(sourceWealthfolio, entityTrade, "a-1")

	fs := newWFSure()
	fs.seq = 100 // new Sure ids differ from the first run's
	sum := runWF(t, wfDeps(fs, st, wfExport(), wfBuy("a-1", "wf-inv", "2026-12-03", "2", "11")), false)

	if len(fs.tradeDeletes) != 1 || fs.tradeDeletes[0] != old.SureID {
		t.Errorf("deletes = %v, want [%s]", fs.tradeDeletes, old.SureID)
	}
	if len(fs.trades) != 1 || !fs.trades[0].Price.Equal(decimal.NewFromInt(11)) {
		t.Fatalf("recreate = %+v, want one trade at price 11", fs.trades)
	}
	if sum.Updated != 1 || sum.Created != 0 || sum.Deleted != 0 {
		t.Errorf("summary created=%d updated=%d deleted=%d, want 0, 1, 0", sum.Created, sum.Updated, sum.Deleted)
	}
	now, _ := st.entity(sourceWealthfolio, entityTrade, "a-1")
	if now.SureID == old.SureID || now.PayloadHash == old.PayloadHash || now.IsDeleted {
		t.Errorf("stored trade not replaced: %+v", now)
	}
}

func TestWF_TaxExpenseCategoryCreatedOnce(t *testing.T) {
	st := newWFStore()
	fs := newWFSure()
	sum := runWF(t, wfDeps(fs, st, wfExport(),
		wfDividend("d-1", "wf-inv", "2026-12-03", "85", "15"),
		wfDividend("d-2", "wf-inv", "2026-12-04", "42.5", "7.5"),
	), false)

	if len(fs.catCreates) != 1 || fs.catCreates[0].Name != "Investment Taxes" || fs.catCreates[0].ParentID != nil {
		t.Fatalf("category creates = %+v, want one top-level Investment Taxes", fs.catCreates)
	}
	if len(fs.txCreates) != 2 {
		t.Fatalf("tax creates = %d, want 2", len(fs.txCreates))
	}
	for _, tx := range fs.txCreates {
		if tx.CategoryID != "sure-cat-tax" || tx.Nature != "expense" || tx.Currency != "USD" {
			t.Errorf("tax tx = %+v, want Investment Taxes expense in USD", tx)
		}
	}
	if !fs.trades[0].Amount.Equal(decimal.NewFromInt(100)) {
		t.Errorf("dividend amount = %s, want gross 100", fs.trades[0].Amount)
	}
	if _, ok := st.entity(sourceWealthfolio, entityTransaction, "d-1:tax"); !ok {
		t.Error("tax state not keyed by id plus :tax")
	}
	// 2 trades + 2 tax rows + 1 category.
	if sum.Created != 5 || sum.Errors != 0 {
		t.Errorf("summary created=%d errors=%d, want 5 and 0", sum.Created, sum.Errors)
	}

	// An existing category is resolved by name and never created; a changed
	// tax amount patches the stored tax transaction.
	fs2 := newWFSure()
	fs2.categories = []sure.Category{{ID: "sure-cat-tax", Name: "investment taxes"}}
	runWF(t, wfDeps(fs2, st, wfExport(),
		wfDividend("d-1", "wf-inv", "2026-12-03", "80", "20"),
		wfDividend("d-2", "wf-inv", "2026-12-04", "42.5", "7.5"),
	), false)
	if len(fs2.catCreates) != 0 {
		t.Errorf("category creates on run 2 = %d, want 0", len(fs2.catCreates))
	}
	if len(fs2.txUpdates) != 1 || fs2.txUpdates[0].req.ExternalID != "" {
		t.Errorf("tax updates = %+v, want one patch without external_id", fs2.txUpdates)
	}
}

func TestWF_TaxCategoryCreateFailureIsItemError(t *testing.T) {
	st := newWFStore()
	fs := newWFSure()
	fs.catErr = errors.New("boom")
	sum := runWF(t, wfDeps(fs, st, wfExport(),
		wfDividend("d-1", "wf-inv", "2026-12-03", "85", "15"),
		wfDividend("d-2", "wf-inv", "2026-12-04", "85", "15"),
	), false)
	if len(fs.catCreates) != 1 {
		t.Errorf("category create attempts = %d, want 1", len(fs.catCreates))
	}
	if sum.Errors != 2 || len(fs.txCreates) != 0 {
		t.Errorf("errors=%d tax creates=%d, want 2 and 0", sum.Errors, len(fs.txCreates))
	}
	if sum.Status != StatusPartialError {
		t.Errorf("status = %s, want partial_error", sum.Status)
	}
}

func TestWF_StartDateBoundary(t *testing.T) {
	st := newWFStore()
	fs := newWFSure()
	sum := runWF(t, wfDeps(fs, st, wfExport(),
		wfBuy("on", "wf-inv", testStart, "1", "10"),
		wfBuy("before", "wf-inv", "2026-11-30", "1", "10"),
		wfBuy("after", "wf-inv", "2026-12-02", "1", "10"),
	), false)
	if len(fs.trades) != 1 || sum.Created != 1 {
		t.Fatalf("trades = %d created = %d, want 1 and 1 (only after start date)", len(fs.trades), sum.Created)
	}
	if _, ok := st.entity(sourceWealthfolio, entityTrade, "after"); !ok {
		t.Error("row after start date not stored")
	}
}

func TestWF_UnmappedAccountSkippedNeverDeleted(t *testing.T) {
	st := newWFStore()
	// A trade stored earlier for an account that is now unmapped.
	_ = st.UpsertEntity(state.Entity{Source: sourceWealthfolio, EntityType: entityTrade, SourceID: "u-1", SureID: "sure-old", PayloadHash: "h"})
	_ = st.UpsertEntity(state.Entity{Source: sourceWealthfolio, EntityType: entityTransaction, SourceID: "u-2:tax", SureID: "sure-old-tax", PayloadHash: "h"})
	fs := newWFSure()
	sum := runWF(t, wfDeps(fs, st, wfExport(),
		wfBuy("u-1", "wf-unmapped", "2026-12-03", "1", "10"),
		wfDividend("u-2", "wf-unmapped", "2026-12-03", "85", "15"),
	), false)
	if n := fs.fakeSure.writeCount(); n != 0 {
		t.Errorf("sure writes = %d, want 0", n)
	}
	if e, _ := st.entity(sourceWealthfolio, entityTrade, "u-1"); e.IsDeleted {
		t.Error("trade of an unmapped account was marked deleted")
	}
	if e, _ := st.entity(sourceWealthfolio, entityTransaction, "u-2:tax"); e.IsDeleted {
		t.Error("tax row of an unmapped account was marked deleted")
	}
	if sum.Skipped != 1 || sum.Deleted != 0 {
		t.Errorf("skipped=%d deleted=%d, want 1 (one account) and 0", sum.Skipped, sum.Deleted)
	}
}

func TestWF_DryRunNoWrites(t *testing.T) {
	st := newWFStore()
	_ = st.UpsertEntity(state.Entity{Source: sourceWealthfolio, EntityType: entityTrade, SourceID: "gone", SureID: "sure-gone", PayloadHash: "h"})
	_ = st.UpsertEntity(state.Entity{Source: sourceWealthfolio, EntityType: entityTrade, SourceID: "chg", SureID: "sure-chg", PayloadHash: "stale"})
	before := st.dataWrites()
	fs := newWFSure()
	bank := txRow("bank-1", "acc-bank", -50000, "2026-12-03")
	sum := runWF(t, wfDeps(fs, st, wfExport(bank),
		wfBuy("chg", "wf-inv", "2026-12-03", "1", "10"),
		wfDividend("new", "wf-inv", "2026-12-03", "85", "15"),
		wfTransfer("t-1", "wf-inv", "TRANSFER_IN", "2026-12-03", "500"),
	), true)

	if n := fs.fakeSure.writeCount(); n != 0 {
		t.Errorf("sure writes = %d, want 0", n)
	}
	if n := st.dataWrites(); n != before {
		t.Errorf("store data writes = %d, want 0", n-before)
	}
	if st.runs != 0 {
		t.Errorf("run rows written = %d, want 0", st.runs)
	}
	// new trade + new tax + tax category + new pair = 4 creates; chg = 1 update;
	// gone = 1 delete.
	if sum.Created != 4 || sum.Updated != 1 || sum.Deleted != 1 {
		t.Errorf("summary created=%d updated=%d deleted=%d, want 4, 1, 1", sum.Created, sum.Updated, sum.Deleted)
	}
}

func TestWF_UnmatchedTransferCounted(t *testing.T) {
	st := newWFStore()
	fs := newWFSure()
	// The bank row has a different amount, so the transfer does not match.
	bank := txRow("bank-1", "acc-bank", -40000, "2026-12-03")
	sum := runWF(t, wfDeps(fs, st, wfExport(bank),
		wfTransfer("t-1", "wf-inv", "TRANSFER_IN", "2026-12-03", "500"),
	), false)
	if n := fs.fakeSure.writeCount(); n != 0 {
		t.Errorf("sure writes = %d, want 0 (unmatched transfer never synced)", n)
	}
	if sum.Skipped != 1 {
		t.Errorf("skipped = %d, want 1", sum.Skipped)
	}
	if n := st.dataWrites(); n != 0 {
		t.Errorf("store writes = %d, want 0", n)
	}
}

func TestWF_MatchedPairCreatesTwoLegs(t *testing.T) {
	st := newWFStore()
	fs := newWFSure()
	bank := txRow("bank-1", "acc-bank", -50000, "2026-12-02")
	sum := runWF(t, wfDeps(fs, st, wfExport(bank),
		wfTransfer("t-1", "wf-inv", "TRANSFER_IN", "2026-12-03", "500"),
	), false)

	if len(fs.txCreates) != 2 {
		t.Fatalf("creates = %d, want 2 legs", len(fs.txCreates))
	}
	wfLeg, bankLeg := fs.txCreates[0], fs.txCreates[1]
	if wfLeg.AccountID != "sure-inv" || wfLeg.TransferAccountID != "sure-bank" || wfLeg.Nature != "income" {
		t.Errorf("wealthfolio leg = %+v, want income on sure-inv linked to sure-bank", wfLeg)
	}
	if bankLeg.AccountID != "sure-bank" || bankLeg.TransferAccountID != "sure-inv" || bankLeg.Nature != "expense" {
		t.Errorf("bank leg = %+v, want expense on sure-bank linked to sure-inv", bankLeg)
	}
	if wfLeg.ExternalID == bankLeg.ExternalID {
		t.Error("legs share an external id")
	}
	p, ok, _ := st.GetPair(sourceWealthfolio, "t-1")
	if !ok || p.Source != sourceWealthfolio || p.SureIDA == "" || p.SureIDB == "" || p.LegBSourceID != "bank-1" {
		t.Errorf("stored pair = %+v, want wealthfolio pair with both legs", p)
	}
	if sum.Created != 1 || sum.Errors != 0 {
		t.Errorf("created=%d errors=%d, want 1 and 0", sum.Created, sum.Errors)
	}

	// Second run with the same data changes nothing.
	fs2 := newWFSure()
	runWF(t, wfDeps(fs2, st, wfExport(bank), wfTransfer("t-1", "wf-inv", "TRANSFER_IN", "2026-12-03", "500")), false)
	if n := fs2.fakeSure.writeCount(); n != 0 {
		t.Errorf("second run sure writes = %d, want 0", n)
	}

	// The transfer is gone: both legs are deleted together.
	fs3 := newWFSure()
	sum = runWF(t, wfDeps(fs3, st, wfExport(bank)), false)
	if len(fs3.txDeletes) != 2 || sum.Deleted != 1 {
		t.Errorf("deletes = %v deleted = %d, want both legs and 1", fs3.txDeletes, sum.Deleted)
	}
}

func TestWF_StandardStageSkipsMatchedActualRow(t *testing.T) {
	st := newWFStore()
	// The bank row was synced earlier as a standalone transaction.
	_ = st.UpsertEntity(state.Entity{Source: sourceActual, EntityType: entityTransaction, SourceID: "bank-1", SureID: "sure-standalone", PayloadHash: "h"})
	fs := newWFSure()
	bank := txRow("bank-1", "acc-bank", -50000, "2026-12-03")
	other := txRow("bank-2", "acc-bank", -1200, "2026-12-03")
	deps := wfDeps(fs, st, wfExport(bank, other), wfTransfer("t-1", "wf-inv", "TRANSFER_IN", "2026-12-03", "500"))
	e := New(deps)
	withStages(e,
		stage{name: "transactions", run: syncStandardTransactions},
		stage{name: "wealthfolio", run: syncWealthfolioActivities},
	)
	if _, err := e.Run(context.Background(), false); err != nil {
		t.Fatal(err)
	}

	standalone := 0
	for _, c := range fs.txCreates {
		if c.ExternalID == "actual:bank-1" {
			standalone++
		}
	}
	if standalone != 0 {
		t.Errorf("standard stage created the matched row %d times, want 0", standalone)
	}
	// bank-2 standalone + two pair legs.
	if len(fs.txCreates) != 3 {
		t.Errorf("creates = %d, want 3", len(fs.txCreates))
	}
	// The earlier standalone copy is removed, so the money is counted once.
	if len(fs.txDeletes) != 1 || fs.txDeletes[0] != "sure-standalone" {
		t.Errorf("deletes = %v, want [sure-standalone]", fs.txDeletes)
	}
}

// TestWF_IneligibleMatchedActualStaysInStandardStage covers a standard Actual row
// that matches a Wealthfolio transfer but is not an eligible pair leg. Its date
// is on start_date, so the pair is not synced and matchedActual is not set. The
// row must stay with the standard stage: its stored state is kept, it is never
// deleted, and the Wealthfolio stage creates no pair for it.
// The Wealthfolio leg is inside the window but its only Actual match is on
// start_date (outside the window). The pre-window row cannot take the match,
// so no pair is created and the transfer is counted unmatched. The row is in
// the starting valuation, so its earlier standalone copy is deleted by the
// standard stage (case D), never by the Wealthfolio stage.
func TestWF_PreWindowActualRowCannotTakeMatch(t *testing.T) {
	st := newWFStore()
	// The bank row was synced earlier as a standalone transaction.
	_ = st.UpsertEntity(state.Entity{Source: sourceActual, EntityType: entityTransaction, SourceID: "bank-1", SureID: "sure-standalone", PayloadHash: "h"})
	fs := newWFSure()
	bank := txRow("bank-1", "acc-bank", -50000, testStart)
	deps := wfDeps(fs, st, wfExport(bank), wfTransfer("t-1", "wf-inv", "TRANSFER_IN", "2026-12-03", "500"))
	e := New(deps)
	withStages(e,
		stage{name: "transactions", run: syncStandardTransactions},
		stage{name: "wealthfolio", run: syncWealthfolioActivities},
	)
	sum, err := e.Run(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs.txCreates) != 0 {
		t.Errorf("creates = %+v, want none", fs.txCreates)
	}
	if _, ok, _ := st.GetPair(sourceWealthfolio, "t-1"); ok {
		t.Error("wealthfolio pair stored with a pre-window Actual leg")
	}
	if sum.Skipped != 1 {
		t.Errorf("skipped = %d, want 1 (unmatched transfer)", sum.Skipped)
	}
	if len(fs.txDeletes) != 1 || fs.txDeletes[0] != "sure-standalone" || sum.Deleted != 1 {
		t.Errorf("deletes = %v deleted=%d, want the stale standalone copy deleted once", fs.txDeletes, sum.Deleted)
	}
}

// A matched pair whose Wealthfolio leg is outside the window (on start_date)
// and whose Actual leg is inside it is ineligible: no pair is created, and the
// Actual row stays with the standard stage, which keeps its stored copy.
func TestWF_IneligibleMatchedActualStaysInStandardStage(t *testing.T) {
	st := newWFStore()
	fs := newWFSure()
	bank := txRow("bank-1", "acc-bank", -50000, "2026-12-02")
	// The bank row was synced earlier as a standalone transaction, with the
	// real hash of its current payload, so the standard stage has nothing to do.
	_ = st.UpsertEntity(state.Entity{Source: sourceActual, EntityType: entityTransaction, SourceID: "bank-1", SureID: "sure-standalone",
		PayloadHash: standaloneHash(t, bank)})
	deps := wfDeps(fs, st, wfExport(bank), wfTransfer("t-1", "wf-inv", "TRANSFER_IN", testStart, "500"))
	e := New(deps)
	withStages(e,
		stage{name: "transactions", run: syncStandardTransactions},
		stage{name: "wealthfolio", run: syncWealthfolioActivities},
	)
	sum, err := e.Run(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}

	// The Wealthfolio pair must not be created for the ineligible match.
	if len(fs.txCreates) != 0 {
		t.Errorf("creates = %+v, want none (no pair, and the row is already stored)", fs.txCreates)
	}
	if _, ok, _ := st.GetPair(sourceWealthfolio, "t-1"); ok {
		t.Error("wealthfolio pair stored for an ineligible matched row")
	}
	// The Wealthfolio stage must not delete the Actual row, and no Sure write
	// of any kind happens.
	if len(fs.txDeletes) != 0 || sum.Deleted != 0 {
		t.Errorf("deletes = %v, summary deleted = %d, want none", fs.txDeletes, sum.Deleted)
	}
	if n := fs.fakeSure.writeCount(); n != 0 {
		t.Errorf("sure write calls = %d, want 0", n)
	}
	// The standard stage keeps the stored state for the row.
	kept, ok := st.entity(sourceActual, entityTransaction, "bank-1")
	if !ok || kept.IsDeleted || kept.SureID != "sure-standalone" {
		t.Errorf("standard row state = %+v, want kept (not deleted, sure-standalone)", kept)
	}
}

func TestWF_FatalReadError(t *testing.T) {
	st := newWFStore()
	fs := newWFSure()
	deps := wfDeps(fs, st, wfExport())
	deps.WFReader = &fakeWFReader{err: errors.New("mcp down")}
	e := New(deps)
	ran := false
	withStages(e, stage{name: "probe", run: func(context.Context, *runState) error {
		ran = true
		return nil
	}})
	sum, err := e.Run(context.Background(), false)
	if err == nil {
		t.Fatal("Run error = nil, want error")
	}
	if sum.Status != StatusFailed {
		t.Errorf("status = %s, want failed", sum.Status)
	}
	if ran {
		t.Error("a stage ran after a fatal Wealthfolio read error")
	}
	if n := fs.fakeSure.writeCount(); n != 0 {
		t.Errorf("sure writes = %d, want 0", n)
	}
}

func TestWF_ItemErrorWritesNoState(t *testing.T) {
	st := newWFStore()
	fs := newWFSure()
	fs.tradeErr["BAD"] = errors.New("boom")
	bad := wfBuy("bad", "wf-inv", "2026-12-03", "1", "10")
	bad.Symbol = wfStr("BAD")
	sum := runWF(t, wfDeps(fs, st, wfExport(), bad, wfBuy("good", "wf-inv", "2026-12-04", "1", "10")), false)

	if _, ok := st.entity(sourceWealthfolio, entityTrade, "bad"); ok {
		t.Error("failed trade wrote state")
	}
	if _, ok := st.entity(sourceWealthfolio, entityTrade, "good"); !ok {
		t.Error("later trade did not sync after an item error")
	}
	if sum.Errors != 1 || sum.Created != 1 || sum.Status != StatusPartialError {
		t.Errorf("errors=%d created=%d status=%s, want 1, 1, partial_error", sum.Errors, sum.Created, sum.Status)
	}
}

func TestWF_NilReaderDisablesStage(t *testing.T) {
	st := newWFStore()
	fs := newWFSure()
	deps := wfDeps(fs, st, wfExport())
	deps.WFReader = nil
	_ = st.UpsertEntity(state.Entity{Source: sourceWealthfolio, EntityType: entityTrade, SourceID: "x", SureID: "sure-x", PayloadHash: "h"})
	runWF(t, deps, false)
	if n := fs.fakeSure.writeCount(); n != 0 {
		t.Errorf("sure writes = %d, want 0 (stage disabled)", n)
	}
}

// A matched transfer inside the wider history window (both legs in 2025)
// syncs as one pair when history_start_date is 2025-01-01, and is skipped when
// history equals start_date. A pair whose Actual leg is before history is
// skipped in both cases.
func TestWF_MatchedPairInsideHistoryWindow(t *testing.T) {
	for _, c := range []struct {
		history string
		want    int
	}{{"", 0}, {"2025-01-01", 2}} {
		st := newWFStore()
		fs := newWFSure()
		bank := txRow("bank-1", "acc-bank", -50000, "2025-07-29")
		old := txRow("bank-old", "acc-bank", -30000, "2024-12-31")
		deps := wfDeps(fs, st, wfExport(bank, old),
			wfTransfer("t-1", "wf-inv", "TRANSFER_IN", "2025-07-30", "500"),
			wfTransfer("t-old", "wf-inv", "TRANSFER_IN", "2025-01-01", "300"),
		)
		deps.HistoryStartDate = c.history
		runWF(t, deps, false)
		if len(fs.txCreates) != c.want {
			t.Fatalf("history %q: creates = %d, want %d", c.history, len(fs.txCreates), c.want)
		}
		_, ok, _ := st.GetPair(sourceWealthfolio, "t-1")
		if ok != (c.want == 2) {
			t.Fatalf("history %q: pair stored = %v", c.history, ok)
		}
		if _, ok, _ := st.GetPair(sourceWealthfolio, "t-old"); ok {
			t.Fatalf("history %q: pair with a pre-history Actual leg was stored", c.history)
		}
	}
}

// standaloneHash is the payload hash the standard stage computes for row on the
// wfExport bank account, so a test can store it as already synced.
func standaloneHash(t *testing.T, row actual.Transaction) string {
	t.Helper()
	res, err := actual.MapTransactions(wfExport(row), actual.Filters{})
	if err != nil || len(res.Transactions) != 1 {
		t.Fatalf("map row: err=%v n=%d", err, len(res.Transactions))
	}
	tx := res.Transactions[0]
	tx.Currency = "EUR"
	req, err := sure.MapTransaction(tx, sure.Resolver{
		Accounts: map[string]string{"acc-bank": "sure-bank"}, Categories: map[string]string{}, Tags: map[string]string{},
	})
	if err != nil {
		t.Fatalf("map request: %v", err)
	}
	h, err := sure.Hash(req)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	return h
}
