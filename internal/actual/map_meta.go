package actual

import (
	"fmt"
	"strings"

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
	groupNames := make(map[string]string, len(e.CategoryGroups))
	for _, g := range e.CategoryGroups {
		groupNames[g.ID] = derefString(g.Name)
	}
	keeper := plainNameKeepers(e, f)
	for _, c := range e.Categories {
		name := derefString(c.Name)
		if f.CategoryExcluded(c.ID, name) {
			continue
		}
		groupID := derefString(c.GroupID)
		if k := keeper[strings.ToLower(name)]; k.groupID != groupID {
			if g := groupNames[groupID]; g != "" {
				name = g + " " + name
			}
		}
		out = append(out, domain.Category{
			Source:         "actual",
			SourceID:       c.ID,
			Name:           name,
			ParentSourceID: groupID,
			Hidden:         derefBool(c.Hidden),
		})
	}
	return out, nil
}

// nameKeeper is the child category that keeps a shared name unprefixed.
type nameKeeper struct {
	id      string
	groupID string
}

// plainNameKeepers picks, for each lowercased child category name, the kept
// child with the lowest lowercased source id. Sure rejects a second category
// with the same name in a family, so MapCategories names every other child of
// that name in a different group "<Group name> <Name>". Choosing by id, not by
// export order, keeps the result the same across runs and reorderings.
func plainNameKeepers(e Export, f Filters) map[string]nameKeeper {
	out := make(map[string]nameKeeper)
	for _, c := range e.Categories {
		name := derefString(c.Name)
		if f.CategoryExcluded(c.ID, name) {
			continue
		}
		key := strings.ToLower(name)
		id := strings.ToLower(c.ID)
		if k, ok := out[key]; !ok || id < k.id {
			out[key] = nameKeeper{id: id, groupID: derefString(c.GroupID)}
		}
	}
	return out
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
