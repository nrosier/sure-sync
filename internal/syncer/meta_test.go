package syncer

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"sure-sync/internal/actual"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
)

// recordingSure wraps fakeSure. It returns real ids from the create calls and
// records what each write was.
type recordingSure struct {
	*fakeSure
	mu         sync.Mutex
	categories []sure.CategoryRequest
	tags       []string
}

func newRecordingSure(accountID string) *recordingSure {
	return &recordingSure{fakeSure: sureWithAccount(accountID)}
}

func (r *recordingSure) CreateCategory(_ context.Context, req sure.CategoryRequest) (*sure.Category, error) {
	r.fakeSure.write("CreateCategory")
	r.mu.Lock()
	r.categories = append(r.categories, req)
	r.mu.Unlock()
	return &sure.Category{ID: "sure-" + req.Name, Name: req.Name}, nil
}

func (r *recordingSure) CreateTag(_ context.Context, req sure.TagRequest) (*sure.Tag, error) {
	r.fakeSure.write("CreateTag")
	r.mu.Lock()
	r.tags = append(r.tags, req.Name)
	r.mu.Unlock()
	return &sure.Tag{ID: "sure-tag-" + req.Name, Name: req.Name}, nil
}

func (r *recordingSure) CreateValuation(_ context.Context, req sure.ValuationRequest) (*sure.Valuation, error) {
	r.fakeSure.write("CreateValuation")
	return &sure.Valuation{ID: "sure-val-" + req.AccountID, Date: req.Date, Amount: req.Amount}, nil
}

func (r *recordingSure) UpdateValuation(_ context.Context, id string, req sure.ValuationRequest) (sure.Valuation, error) {
	r.fakeSure.write("UpdateValuation")
	return sure.Valuation{ID: id, Date: req.Date, Amount: req.Amount}, nil
}

// count returns how many recorded writes had the given method name.
func (r *recordingSure) count(name string) int {
	r.fakeSure.mu.Lock()
	defer r.fakeSure.mu.Unlock()
	n := 0
	for _, c := range r.fakeSure.created {
		if c == name {
			n++
		}
	}
	return n
}

// memStore is an in-memory sync_entities table. It counts writes through the
// embedded fakeStore.
type memStore struct {
	*fakeStore
	mu   sync.Mutex
	rows map[string]state.Entity
}

func newMemStore() *memStore {
	return &memStore{fakeStore: &fakeStore{}, rows: map[string]state.Entity{}}
}

func entityKey(source, entityType, sourceID string) string {
	return source + "|" + entityType + "|" + sourceID
}

func (m *memStore) GetEntity(source, entityType, sourceID string) (state.Entity, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.rows[entityKey(source, entityType, sourceID)]
	return e, ok, nil
}

func (m *memStore) UpsertEntity(e state.Entity) error {
	m.mu.Lock()
	m.rows[entityKey(e.Source, e.EntityType, e.SourceID)] = e
	m.mu.Unlock()
	m.fakeStore.write()
	return nil
}

func (m *memStore) MarkDeleted(source, entityType, sourceID string, at time.Time) error {
	m.mu.Lock()
	k := entityKey(source, entityType, sourceID)
	e, ok := m.rows[k]
	if ok {
		e.IsDeleted = true
		e.LastSyncedAt = at
		m.rows[k] = e
	}
	m.mu.Unlock()
	m.fakeStore.write()
	return nil
}

func (m *memStore) ListEntities(source, entityType string, includeDeleted bool) ([]state.Entity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []state.Entity
	for _, e := range m.rows {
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

func strp(s string) *string { return &s }
func boolp(b bool) *bool    { return &b }

// balanceExport is one mapped account with a single opening row dated before
// the start date, so the starting balance equals cents.
func balanceExport(cents int64) actual.Export {
	return actual.Export{
		Version:     1,
		Status:      "ok",
		Preferences: &actual.Preferences{DefaultCurrencyCode: "EUR"},
		Accounts: []actual.Account{
			{ID: "acc-mapped", Name: strp("Mapped"), Closed: boolp(false), OffBudget: boolp(false)},
		},
		Transactions: []actual.Transaction{
			{ID: "tx-open", AccountID: strp("acc-mapped"), Account: strp("Mapped"), Amount: cents, Date: "2026-11-30", Payee: strp("p")},
		},
	}
}

// categoryExport has two groups and one child in the first group. It has no
// accounts, so the valuation stage does nothing.
func categoryExport(groupName string) actual.Export {
	return actual.Export{
		Version:     1,
		Status:      "ok",
		Preferences: &actual.Preferences{DefaultCurrencyCode: "EUR"},
		CategoryGroups: []actual.CategoryGroup{
			{ID: "g-food", Name: strp(groupName)},
			{ID: "g-bills", Name: strp("Bills")},
		},
		Categories: []actual.Category{
			{ID: "c-groc", Name: strp("Groceries"), GroupID: strp("g-food")},
		},
	}
}

func runEngine(t *testing.T, export actual.Export, fs Sure, st Store, accountMap map[string]string, dryRun bool) {
	t.Helper()
	e := New(Deps{
		Reader:     &fakeReader{export: export},
		Sure:       fs,
		Store:      st,
		AccountMap: accountMap,
		StartDate:  "2026-12-01",
	})
	if _, err := e.Run(context.Background(), dryRun); err != nil {
		t.Fatalf("Run error = %v", err)
	}
}

func TestCategoriesGroupsBeforeChildren(t *testing.T) {
	rec := newRecordingSure("sure-acc")
	runEngine(t, categoryExport("Food"), rec, newMemStore(), nil, false)

	if len(rec.categories) != 3 {
		t.Fatalf("CreateCategory calls = %d, want 3", len(rec.categories))
	}
	if rec.categories[0].Name != "Food" || rec.categories[1].Name != "Bills" {
		t.Fatalf("group order = [%s %s], want [Food Bills]", rec.categories[0].Name, rec.categories[1].Name)
	}
	child := rec.categories[2]
	if child.Name != "Groceries" {
		t.Fatalf("third create = %q, want Groceries (child after groups)", child.Name)
	}
	if child.ParentID == nil || *child.ParentID != "sure-Food" {
		t.Errorf("child parent = %v, want sure-Food", child.ParentID)
	}
	for _, g := range rec.categories[:2] {
		if g.ParentID != nil {
			t.Errorf("group %q has parent %q, want none", g.Name, *g.ParentID)
		}
	}
}

func TestCategoryNameDedupe(t *testing.T) {
	rec := newRecordingSure("sure-acc")
	rec.fakeSure.categories = []sure.Category{{ID: "sure-food", Name: "food"}}
	ms := newMemStore()
	runEngine(t, categoryExport("Food"), rec, ms, nil, false)

	if n := rec.count("CreateCategory"); n != 2 {
		// Only Bills and Groceries are created; Food is adopted.
		t.Errorf("CreateCategory calls = %d, want 2", n)
	}
	for _, c := range rec.categories {
		if strings.EqualFold(c.Name, "Food") {
			t.Errorf("created %q, want it adopted", c.Name)
		}
	}
	e, ok, err := ms.GetEntity("actual", "category", "g-food")
	if err != nil || !ok {
		t.Fatalf("GetEntity ok=%v err=%v, want stored adopted row", ok, err)
	}
	if e.SureID != "sure-food" {
		t.Errorf("stored SureID = %q, want sure-food", e.SureID)
	}
}

func TestTagCaseInsensitive(t *testing.T) {
	rec := newRecordingSure("sure-acc")
	export := balanceExport(-1000)
	export.Transactions = append(export.Transactions,
		actual.Transaction{ID: "tx-a", AccountID: strp("acc-mapped"), Account: strp("Mapped"), Amount: -500, Date: "2026-12-02", Notes: strp("#Groceries")},
		actual.Transaction{ID: "tx-b", AccountID: strp("acc-mapped"), Account: strp("Mapped"), Amount: -300, Date: "2026-12-03", Notes: strp("#groceries")},
	)
	runEngine(t, export, rec, newMemStore(), map[string]string{"acc-mapped": "sure-acc"}, false)

	if len(rec.tags) != 1 {
		t.Fatalf("CreateTag calls = %d, want 1", len(rec.tags))
	}
	if rec.tags[0] != "Groceries" {
		t.Errorf("created tag = %q, want first spelling Groceries", rec.tags[0])
	}
}

func TestCategoryRenameLogsOnly(t *testing.T) {
	ms := newMemStore()
	oldHash, err := sure.Hash(sure.CategoryRequest{Name: "Food"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ms.UpsertEntity(state.Entity{
		Source: "actual", EntityType: "category", SourceID: "g-food",
		SureID: "sure-food", PayloadHash: oldHash,
	}); err != nil {
		t.Fatal(err)
	}
	rec := newRecordingSure("sure-acc")
	rec.fakeSure.categories = []sure.Category{{ID: "sure-food", Name: "Food"}}

	// The Actual group is now named Groceries; the stored hash is for Food.
	// Only the renamed group is in the export, so any write would be a
	// rename write.
	export := actual.Export{
		Version:        1,
		Status:         "ok",
		CategoryGroups: []actual.CategoryGroup{{ID: "g-food", Name: strp("Groceries")}},
	}
	runEngine(t, export, rec, ms, nil, false)

	if n := rec.fakeSure.writeCount(); n != 0 {
		t.Errorf("sure write calls = %d, want 0 (rename is logged only)", n)
	}
}

func TestValuationCreateOncePatchOnChange(t *testing.T) {
	ms := newMemStore()
	rec := newRecordingSure("sure-acc")
	accountMap := map[string]string{"acc-mapped": "sure-acc"}

	runEngine(t, balanceExport(-1000), rec, ms, accountMap, false)
	if n := rec.count("CreateValuation"); n != 1 {
		t.Fatalf("run 1 CreateValuation = %d, want 1", n)
	}

	before := rec.fakeSure.writeCount()
	runEngine(t, balanceExport(-1000), rec, ms, accountMap, false)
	if delta := rec.fakeSure.writeCount() - before; delta != 0 {
		t.Errorf("run 2 (same balance) write calls = %d, want 0", delta)
	}

	runEngine(t, balanceExport(-1500), rec, ms, accountMap, false)
	if n := rec.count("UpdateValuation"); n != 1 {
		t.Errorf("run 3 (changed balance) UpdateValuation = %d, want 1", n)
	}
	if n := rec.count("CreateValuation"); n != 1 {
		t.Errorf("run 3 CreateValuation total = %d, want still 1", n)
	}
}

func TestValuationNeverDeleted(t *testing.T) {
	// The Sure interface must not offer a valuation delete.
	st := reflect.TypeOf((*Sure)(nil)).Elem()
	for i := 0; i < st.NumMethod(); i++ {
		name := st.Method(i).Name
		if strings.HasPrefix(name, "Delete") && strings.Contains(name, "Valuation") {
			t.Fatalf("Sure interface has %s; valuations must never be deleted", name)
		}
	}

	// Create, no-op, and change scenarios make no delete call.
	ms := newMemStore()
	rec := newRecordingSure("sure-acc")
	accountMap := map[string]string{"acc-mapped": "sure-acc"}
	for _, cents := range []int64{-1000, -1000, -1500} {
		runEngine(t, balanceExport(cents), rec, ms, accountMap, false)
	}
	rec.fakeSure.mu.Lock()
	defer rec.fakeSure.mu.Unlock()
	for _, c := range rec.fakeSure.created {
		if strings.HasPrefix(c, "Delete") {
			t.Errorf("recorded delete call %q", c)
		}
	}
}

func TestStartingBalanceUsesParentsNotChildren(t *testing.T) {
	export := actual.Export{
		Transactions: []actual.Transaction{
			{
				ID: "split", AccountID: strp("acc-mapped"), Amount: -10000, Date: "2026-11-30",
				IsParent: boolp(true),
				Subtransactions: []actual.Transaction{
					{ID: "kid-1", AccountID: strp("acc-mapped"), Amount: -6000, Date: "2026-11-30", IsChild: boolp(true), ParentID: strp("split")},
					{ID: "kid-2", AccountID: strp("acc-mapped"), Amount: -4000, Date: "2026-11-30", IsChild: boolp(true), ParentID: strp("split")},
				},
			},
		},
	}
	got, err := StartingBalance(export, "acc-mapped", "2026-12-01")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(decimal.New(-10000, -2)) {
		t.Errorf("StartingBalance = %s, want -100.00", got)
	}
}

func TestStartingBalanceExcludesAfterStartDate(t *testing.T) {
	export := actual.Export{Transactions: []actual.Transaction{
		{ID: "on", AccountID: strp("acc-mapped"), Amount: -2500, Date: "2026-12-01"},
		{ID: "after", AccountID: strp("acc-mapped"), Amount: -700, Date: "2026-12-02"},
	}}
	got, err := StartingBalance(export, "acc-mapped", "2026-12-01")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(decimal.New(-2500, -2)) {
		t.Errorf("StartingBalance = %s, want -25.00 (row after start excluded)", got)
	}
}

func TestStartingBalanceIgnoresTombstones(t *testing.T) {
	export := actual.Export{Transactions: []actual.Transaction{
		{ID: "live", AccountID: strp("acc-mapped"), Amount: -1000, Date: "2026-11-30"},
		{ID: "dead", AccountID: strp("acc-mapped"), Amount: -900, Date: "2026-11-30", Tombstone: boolp(true)},
	}}
	got, err := StartingBalance(export, "acc-mapped", "2026-12-01")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(decimal.New(-1000, -2)) {
		t.Errorf("StartingBalance = %s, want -10.00 (tombstone skipped)", got)
	}
}

func TestStartingBalanceIgnoresExclusions(t *testing.T) {
	// The signature takes no Filters, so exclusions cannot change the result.
	ft := reflect.TypeOf(StartingBalance)
	want := []reflect.Type{reflect.TypeOf(actual.Export{}), reflect.TypeOf(""), reflect.TypeOf("")}
	if ft.NumIn() != len(want) {
		t.Fatalf("StartingBalance takes %d args, want %d", ft.NumIn(), len(want))
	}
	for i, w := range want {
		if ft.In(i) != w {
			t.Errorf("StartingBalance arg %d = %v, want %v", i, ft.In(i), w)
		}
	}

	export := balanceExport(-1000)
	got, err := StartingBalance(export, "acc-mapped", "2026-12-01")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(decimal.New(-1000, -2)) {
		t.Errorf("StartingBalance = %s, want -10.00", got)
	}
}

func TestDryRunCreatesNothing(t *testing.T) {
	ms := newMemStore()
	rec := newRecordingSure("sure-acc")
	export := balanceExport(-1000)
	export.CategoryGroups = []actual.CategoryGroup{{ID: "g-food", Name: strp("Food")}}
	export.Categories = []actual.Category{{ID: "c-groc", Name: strp("Groceries"), GroupID: strp("g-food")}}
	export.Transactions = append(export.Transactions,
		actual.Transaction{ID: "tx-t", AccountID: strp("acc-mapped"), Account: strp("Mapped"), Amount: -500, Date: "2026-12-02", Notes: strp("#Groceries")},
	)
	runEngine(t, export, rec, ms, map[string]string{"acc-mapped": "sure-acc"}, true)

	for _, name := range []string{"CreateCategory", "CreateTag", "CreateValuation", "UpdateValuation"} {
		if n := rec.count(name); n != 0 {
			t.Errorf("dry-run %s calls = %d, want 0", name, n)
		}
	}
	if n := rec.fakeSure.writeCount(); n != 0 {
		t.Errorf("dry-run sure writes = %d, want 0", n)
	}
	if n := ms.fakeStore.writeCount(); n != 0 {
		t.Errorf("dry-run store writes = %d, want 0", n)
	}
}
