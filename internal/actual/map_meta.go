package actual

import (
	"fmt"

	"sure-sync/internal/domain"
)

// MapAccounts converts Actual accounts into domain accounts. Accounts excluded
// by f are dropped before the currency check, so an excluded account needs no
// currency. An account's currency is resolved in this order: its non-empty
// entry in currencies (keyed by Actual account id, the actual_currency
// override); otherwise the budget's DefaultCurrencyCode from
// e.Preferences, when present and non-empty. An account with neither is an
// error that names the account index only. No currency is hard-coded. Closed
// and off-budget accounts are kept and flagged.
func MapAccounts(e Export, f Filters, currencies map[string]string) ([]domain.Account, error) {
	out := make([]domain.Account, 0, len(e.Accounts))
	for i, a := range e.Accounts {
		name := derefString(a.Name)
		if f.AccountExcluded(a.ID, name) {
			continue
		}
		cur := currencies[a.ID]
		if cur == "" && e.Preferences != nil {
			cur = e.Preferences.DefaultCurrencyCode
		}
		if cur == "" {
			return nil, fmt.Errorf("actual account at index %d has no currency: set actual_currency for it or a budget default currency", i)
		}
		out = append(out, domain.Account{
			Source:    "actual",
			SourceID:  a.ID,
			Name:      name,
			Currency:  cur,
			Closed:    derefBool(a.Closed),
			OffBudget: derefBool(a.OffBudget),
		})
	}
	return out, nil
}

// MapCategories converts Actual category groups and categories into domain
// categories. Groups are top-level, so their ParentSourceID is empty. Each
// category points to its group id in ParentSourceID; the Sure parent is
// resolved later by the syncer. Hidden entries are kept with Hidden set, and
// entries excluded by f are removed.
func MapCategories(e Export, f Filters) ([]domain.Category, error) {
	out := make([]domain.Category, 0, len(e.CategoryGroups)+len(e.Categories))
	for _, g := range e.CategoryGroups {
		name := derefString(g.Name)
		if f.CategoryExcluded(g.ID, name) {
			continue
		}
		out = append(out, domain.Category{
			Source:   "actual",
			SourceID: g.ID,
			Name:     name,
			Hidden:   derefBool(g.Hidden),
		})
	}
	for _, c := range e.Categories {
		name := derefString(c.Name)
		if f.CategoryExcluded(c.ID, name) {
			continue
		}
		out = append(out, domain.Category{
			Source:         "actual",
			SourceID:       c.ID,
			Name:           name,
			ParentSourceID: derefString(c.GroupID),
			Hidden:         derefBool(c.Hidden),
		})
	}
	return out, nil
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func derefBool(b *bool) bool {
	return b != nil && *b
}
