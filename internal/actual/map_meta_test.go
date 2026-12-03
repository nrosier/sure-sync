package actual

import (
	"strings"
	"testing"
)

func strp(s string) *string { return &s }
func boolp(b bool) *bool    { return &b }

func TestMapAccountsClosedKept(t *testing.T) {
	e := Export{Accounts: []Account{{ID: "a1", Name: strp("Old"), Closed: boolp(true)}}}
	got, err := MapAccounts(e, Filters{}, map[string]string{"a1": "EUR"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 || !got[0].Closed {
		t.Fatalf("closed account not kept with Closed=true: %+v", got)
	}
}

func TestMapAccountsOffBudgetKept(t *testing.T) {
	e := Export{Accounts: []Account{{ID: "a1", Name: strp("Invest"), OffBudget: boolp(true)}}}
	got, err := MapAccounts(e, Filters{}, map[string]string{"a1": "EUR"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 || !got[0].OffBudget {
		t.Fatalf("off-budget account not kept with OffBudget=true: %+v", got)
	}
}

func TestMapAccountsCurrencyFromConfig(t *testing.T) {
	e := Export{Accounts: []Account{{ID: "a1", Name: strp("Checking")}}}
	got, err := MapAccounts(e, Filters{}, map[string]string{"a1": "USD"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 || got[0].Currency != "USD" || got[0].SourceID != "a1" || got[0].Source != "actual" {
		t.Fatalf("unexpected mapping: %+v", got)
	}
}

func TestMapAccountsMissingCurrencyIsError(t *testing.T) {
	const secretName = "Secret Savings"
	const secretID = "acct-secret-id"
	e := Export{Accounts: []Account{
		{ID: "a0", Name: strp("Known")},
		{ID: secretID, Name: strp(secretName)},
	}}
	_, err := MapAccounts(e, Filters{}, map[string]string{"a0": "EUR"})
	if err == nil {
		t.Fatal("expected error for account with no currency entry, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "index 1") {
		t.Fatalf("error should name the account index 1: %q", msg)
	}
	if strings.Contains(msg, secretName) || strings.Contains(msg, secretID) {
		t.Fatalf("error must not contain account name or id: %q", msg)
	}
}

func TestMapAccountsExcludedWithoutCurrencyDropped(t *testing.T) {
	e := Export{Accounts: []Account{
		{ID: "a1", Name: strp("Skip Me")},
		{ID: "a2", Name: strp("Keep")},
	}}
	f := Filters{ExcludeAccounts: []string{"Skip Me"}}
	got, err := MapAccounts(e, f, map[string]string{"a2": "EUR"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 || got[0].SourceID != "a2" {
		t.Fatalf("excluded account not dropped: %+v", got)
	}
}

func TestMapCategoriesGroupsAndParents(t *testing.T) {
	e := Export{
		CategoryGroups: []CategoryGroup{{ID: "g1", Name: strp("Bills")}},
		Categories:     []Category{{ID: "c1", Name: strp("Rent"), GroupID: strp("g1")}},
	}
	got, err := MapCategories(e, Filters{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 categories, got %d: %+v", len(got), got)
	}
	if got[0].SourceID != "g1" || got[0].ParentSourceID != "" {
		t.Fatalf("group should have empty ParentSourceID: %+v", got[0])
	}
	if got[1].SourceID != "c1" || got[1].ParentSourceID != "g1" {
		t.Fatalf("category should carry group id in ParentSourceID: %+v", got[1])
	}
}

func TestMapCategoriesHiddenKept(t *testing.T) {
	e := Export{Categories: []Category{{ID: "c1", Name: strp("Old"), Hidden: boolp(true)}}}
	got, err := MapCategories(e, Filters{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 || !got[0].Hidden {
		t.Fatalf("hidden category not kept with Hidden=true: %+v", got)
	}
}

func TestMapCategoriesExcludedByNameRemoved(t *testing.T) {
	e := Export{
		CategoryGroups: []CategoryGroup{{ID: "g1", Name: strp("Bills")}},
		Categories: []Category{
			{ID: "c1", Name: strp("Internet"), GroupID: strp("g1")},
			{ID: "c2", Name: strp("Rent"), GroupID: strp("g1")},
		},
	}
	got, err := MapCategories(e, Filters{ExcludeCategories: []string{"Internet"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, c := range got {
		if c.SourceID == "c1" {
			t.Fatalf("excluded category still present: %+v", got)
		}
	}
	if len(got) != 2 {
		t.Fatalf("want group plus one category, got %+v", got)
	}
}
