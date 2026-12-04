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

func TestMapAccountsOverrideWinsOverDefault(t *testing.T) {
	e := Export{
		Accounts:    []Account{{ID: "a1", Name: strp("Override")}},
		Preferences: &Preferences{DefaultCurrencyCode: "EUR"},
	}
	got, err := MapAccounts(e, Filters{}, map[string]string{"a1": "USD"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 || got[0].Currency != "USD" {
		t.Fatalf("override should win over budget default, want USD: %+v", got)
	}
}

func TestMapAccountsDefaultUsedWithoutOverride(t *testing.T) {
	e := Export{
		Accounts:    []Account{{ID: "a1", Name: strp("Default")}},
		Preferences: &Preferences{DefaultCurrencyCode: "EUR"},
	}
	got, err := MapAccounts(e, Filters{}, map[string]string{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 || got[0].Currency != "EUR" {
		t.Fatalf("budget default should be used when no override, want EUR: %+v", got)
	}
}

func TestMapAccountsNoOverrideNoPreferencesIsError(t *testing.T) {
	const secretName = "Hidden Account"
	const secretID = "acct-hidden-id"
	e := Export{Accounts: []Account{
		{ID: "a0", Name: strp("Other")},
		{ID: secretID, Name: strp(secretName)},
	}}
	_, err := MapAccounts(e, Filters{}, map[string]string{"a0": "EUR"})
	if err == nil {
		t.Fatal("expected error when no override and no preferences, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "index 1") {
		t.Fatalf("error should name the account index 1: %q", msg)
	}
	if strings.Contains(msg, secretName) || strings.Contains(msg, secretID) {
		t.Fatalf("error must not contain account name or id: %q", msg)
	}
}

func TestMapAccountsEmptyDefaultNoOverrideIsError(t *testing.T) {
	e := Export{
		Accounts:    []Account{{ID: "a1", Name: strp("Blank Default")}},
		Preferences: &Preferences{DefaultCurrencyCode: ""},
	}
	_, err := MapAccounts(e, Filters{}, map[string]string{})
	if err == nil {
		t.Fatal("expected error when default is empty and no override, got nil")
	}
	if strings.Contains(err.Error(), "Blank Default") || strings.Contains(err.Error(), "a1") {
		t.Fatalf("error must not contain account name or id: %q", err.Error())
	}
}

func TestMapAccountsExcludedWithNoCurrencySourcesDropped(t *testing.T) {
	e := Export{
		Accounts: []Account{
			{ID: "a1", Name: strp("Skip Me")},
			{ID: "a2", Name: strp("Keep")},
		},
		Preferences: &Preferences{DefaultCurrencyCode: ""},
	}
	f := Filters{ExcludeAccounts: []string{"Skip Me"}}
	got, err := MapAccounts(e, f, map[string]string{"a2": "EUR"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 || got[0].SourceID != "a2" {
		t.Fatalf("excluded account with no currency sources should be dropped: %+v", got)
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

func clashExport() Export {
	return Export{
		CategoryGroups: []CategoryGroup{
			{ID: "g-spend", Name: strp("Spending")},
			{ID: "g-income", Name: strp("Income")},
		},
		Categories: []Category{
			// Listed first on purpose: the lowest source id, not export order, keeps the plain name.
			{ID: "c-9", Name: strp("Taxes"), GroupID: strp("g-income")},
			{ID: "c-1", Name: strp("taxes"), GroupID: strp("g-spend")},
			{ID: "c-2", Name: strp("Rent"), GroupID: strp("g-spend")},
		},
	}
}

func categoryNames(t *testing.T, e Export, f Filters) map[string]string {
	t.Helper()
	got, err := MapCategories(e, f)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	out := map[string]string{}
	for _, c := range got {
		out[c.SourceID] = c.Name
	}
	return out
}

func TestMapCategoriesClashPrefixesOneAndIsStable(t *testing.T) {
	first := categoryNames(t, clashExport(), Filters{})
	if first["c-1"] != "taxes" {
		t.Fatalf("keeper must keep its plain name, got %q", first["c-1"])
	}
	if first["c-9"] != "Income Taxes" {
		t.Fatalf("clashing category name = %q, want %q", first["c-9"], "Income Taxes")
	}
	second := categoryNames(t, clashExport(), Filters{})
	for id, n := range first {
		if second[id] != n {
			t.Fatalf("mapping changed between calls for %s: %q vs %q", id, n, second[id])
		}
	}
}

func TestMapCategoriesUniqueNameNeverPrefixed(t *testing.T) {
	got := categoryNames(t, clashExport(), Filters{})
	if got["c-2"] != "Rent" || got["g-spend"] != "Spending" || got["g-income"] != "Income" {
		t.Fatalf("unique names must stay plain: %+v", got)
	}
}

func TestMapCategoriesExcludedClashPartnerLeavesPlainName(t *testing.T) {
	got := categoryNames(t, clashExport(), Filters{ExcludeCategories: []string{"c-1"}})
	if got["c-9"] != "Taxes" {
		t.Fatalf("no clash remains, name = %q, want plain", got["c-9"])
	}
}
