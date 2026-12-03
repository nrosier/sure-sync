package actual

import (
	"reflect"
	"testing"
)

func TestExtractTags(t *testing.T) {
	tests := []struct {
		name  string
		notes string
		want  []string
	}{
		{"case-insensitive dedupe keeps first spelling", "#Groceries and #groceries #bills", []string{"Groceries", "bills"}},
		{"bare hash is ignored", "#", nil},
		{"no tags", "no tags here", nil},
		{"unicode letters", "#Café #naïve", []string{"Café", "naïve"}},
		{"hyphen and digits", "pay #rent-2026 now", []string{"rent-2026"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ExtractTags(tt.notes)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("ExtractTags(%q) = %#v, want %#v", tt.notes, got, tt.want)
			}
		})
	}
}

func TestFiltersAccountExcluded(t *testing.T) {
	f := Filters{ExcludeAccounts: []string{"acc-id-1", "Savings"}}

	if !f.AccountExcluded("acc-id-1", "Checking") {
		t.Error("match by id: want excluded")
	}
	if !f.AccountExcluded("acc-id-2", "Savings") {
		t.Error("match by exact name: want excluded")
	}
	if f.AccountExcluded("acc-id-2", "savings") {
		t.Error("different case name: want not excluded")
	}
	if f.AccountExcluded("acc-id-2", "Checking") {
		t.Error("no match: want not excluded")
	}
}

func TestFiltersCategoryExcluded(t *testing.T) {
	f := Filters{ExcludeCategories: []string{"cat-id-1", "Dining Out"}}

	if !f.CategoryExcluded("cat-id-1", "Groceries") {
		t.Error("match by id: want excluded")
	}
	if !f.CategoryExcluded("cat-id-2", "Dining Out") {
		t.Error("match by exact name: want excluded")
	}
	if f.CategoryExcluded("cat-id-2", "dining out") {
		t.Error("different case name: want not excluded")
	}
}
