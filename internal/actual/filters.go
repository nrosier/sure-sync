package actual

// Filters holds the user's exclusion lists from config. Each entry names an
// Actual account or category by its Actual id or by its exact name.
type Filters struct {
	ExcludeAccounts   []string
	ExcludeCategories []string
}

// AccountExcluded reports whether the account with the given Actual id and
// name appears in ExcludeAccounts. An entry matches when it equals the id, or
// when it equals the name exactly. Matching is case-sensitive.
func (f Filters) AccountExcluded(id, name string) bool {
	return matchesAny(f.ExcludeAccounts, id, name)
}

// CategoryExcluded reports whether the category with the given Actual id and
// name appears in ExcludeCategories. An entry matches when it equals the id,
// or when it equals the name exactly. Matching is case-sensitive.
func (f Filters) CategoryExcluded(id, name string) bool {
	return matchesAny(f.ExcludeCategories, id, name)
}

// matchesAny reports whether any entry equals id or name. An empty id or name
// never matches, so a blank config entry cannot exclude a blank record.
func matchesAny(entries []string, id, name string) bool {
	for _, e := range entries {
		if e == "" {
			continue
		}
		if (id != "" && e == id) || (name != "" && e == name) {
			return true
		}
	}
	return false
}
