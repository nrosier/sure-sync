package actual

import (
	"regexp"
	"strings"
)

// tagPattern matches a #tag token: a hash followed by one or more Unicode
// letters, digits, underscores, or hyphens. A bare "#" does not match.
var tagPattern = regexp.MustCompile(`#([\p{L}\p{N}_-]+)`)

// ExtractTags returns the #tag names found in notes, in order of first
// appearance. Each tag keeps the spelling it was written with. Duplicates are
// removed case-insensitively, and the first spelling wins. It returns nil when
// notes contain no tags.
func ExtractTags(notes string) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, m := range tagPattern.FindAllStringSubmatch(notes, -1) {
		tag := m[1]
		key := strings.ToLower(tag)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, tag)
	}
	return out
}
