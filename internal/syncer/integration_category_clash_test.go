package syncer

import (
	"net/http"
	"strings"
	"testing"

	"sure-sync/internal/actual"
)

// Synthetic ids and names only.
const (
	clashSeedGroupID = "5a5a5a5a-0000-4000-8000-0000000000c1"
	clashSeedChildID = "5a5a5a5a-0000-4000-8000-0000000000c2"
	clashTxID        = "txn-clash-1"
)

func clashStrp(s string) *string { return &s }

// newClashHarness builds a harness whose budget holds two child categories with
// the same name in two groups. Sure already holds the group "Spending" and its
// child "Taxes" under the plain name; the state DB is empty.
func newClashHarness(t *testing.T, dryRun bool) *integHarness {
	t.Helper()
	h := newIntegHarness(t, dryRun)
	h.mock.categories = append(h.mock.categories,
		&integCategory{id: clashSeedGroupID, name: "Spending"},
		&integCategory{id: clashSeedChildID, name: "Taxes", parentID: clashSeedGroupID},
	)
	e := h.reader.export
	e.CategoryGroups = append(append([]actual.CategoryGroup(nil), e.CategoryGroups...),
		actual.CategoryGroup{ID: "g-spend", Name: clashStrp("Spending")},
		actual.CategoryGroup{ID: "g-income", Name: clashStrp("Income")},
	)
	e.Categories = append(append([]actual.Category(nil), e.Categories...),
		actual.Category{ID: "c-1", Name: clashStrp("Taxes"), GroupID: clashStrp("g-spend")},
		actual.Category{ID: "c-9", Name: clashStrp("taxes"), GroupID: clashStrp("g-income")},
	)
	tx := e.Transactions[h.reader.indexOf(t, integExpenseID)]
	tx.ID = clashTxID
	tx.Category = clashStrp("c-9")
	e.Transactions = append(append([]actual.Transaction(nil), e.Transactions...), tx)
	h.reader.export = e
	return h
}

func (h *integHarness) categoriesNamed(name string) []*integCategory {
	var out []*integCategory
	for _, c := range h.mock.categories {
		if strings.EqualFold(c.name, name) {
			out = append(out, c)
		}
	}
	return out
}

func TestIntegrationCategoryClashAdoptsPlainAndCreatesPrefixed(t *testing.T) {
	h := newClashHarness(t, false)
	h.run(false)

	plain := h.categoriesNamed("Taxes")
	if len(plain) != 1 || plain[0].id != clashSeedChildID {
		t.Fatalf("want the one existing plain Taxes category adopted, got %d", len(plain))
	}
	prefixed := h.categoriesNamed("Income taxes")
	if len(prefixed) != 1 || prefixed[0].name != "Income taxes" {
		t.Fatalf("want exactly one category named %q, got %d", "Income taxes", len(prefixed))
	}

	// The keeper (lowest source id, c-1) is the adopted plain one.
	e, found, err := h.store.GetEntity(sourceActual, entityCategory, "c-1")
	if err != nil || !found || e.SureID != clashSeedChildID {
		t.Fatalf("c-1 not bound to the existing plain category: found=%v err=%v", found, err)
	}

	// The transaction resolves to the prefixed category, not to the plain one.
	sureTx := h.mock.txs[h.sureIDFor(clashTxID)]
	if sureTx == nil || sureTx.categoryID != prefixed[0].id {
		t.Fatal("transaction does not reference the prefixed Sure category")
	}

	// A second run changes nothing and creates no further category.
	h.mock.takeMutations()
	second := h.run(false)
	if second.Created != 0 || second.Updated != 0 || second.Deleted != 0 {
		t.Fatalf("run 2 wrote something: %s", second)
	}
	if n := len(h.mock.takeMutations()); n != 0 {
		t.Fatalf("run 2 sent %d mutating requests, want 0", n)
	}
}

func TestIntegrationCategoryClashEmptyStateNoDuplicateCreate(t *testing.T) {
	h := newClashHarness(t, false)
	h.run(false)
	posts := 0
	for _, m := range h.mock.takeMutations() {
		if m.method == http.MethodPost && m.path == "/api/v1/categories" {
			posts++
		}
	}
	// Created: fixture group, fixture child, group "Income", "Income taxes".
	// "Spending" and the plain "Taxes" are adopted, never posted again.
	if posts != 4 {
		t.Fatalf("category POSTs = %d, want 4", posts)
	}
	if got := len(h.categoriesNamed("Taxes")); got != 1 {
		t.Fatalf("plain Taxes count = %d, want 1: a duplicate was created", got)
	}
	if got := len(h.categoriesNamed("Spending")); got != 1 {
		t.Fatalf("Spending count = %d, want 1: a duplicate was created", got)
	}
}

func TestIntegrationCategoryClashDryRunWritesNothing(t *testing.T) {
	h := newClashHarness(t, true)
	sum := h.run(true)
	if sum.Created == 0 {
		t.Fatalf("dry-run counted no planned creates: %s", sum)
	}
	if n := len(h.mock.takeMutations()); n != 0 {
		t.Fatalf("dry-run sent %d mutating requests, want 0", n)
	}
	for _, table := range []string{"sync_entities", "sync_pairs", "sync_runs"} {
		if n := integRowCount(t, h.dbPath, table); n != 0 {
			t.Fatalf("dry-run wrote %d rows to %s, want 0", n, table)
		}
	}
}
