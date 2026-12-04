package sure

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"

	"github.com/shopspring/decimal"
)

// DecodeError reports a response field that could not be decoded. Its text
// names the field and never the value, so it is safe to log.
type DecodeError struct {
	Field  string
	Reason string
}

func (e *DecodeError) Error() string {
	return "sure: response field " + e.Field + " " + e.Reason
}

// plainNumber is an unsigned decimal with optional comma thousands separators
// in groups of three, and an optional fraction after a dot.
var plainNumber = regexp.MustCompile(`^(?:[0-9]+|[0-9]{1,3}(?:,[0-9]{3})+)(?:\.[0-9]+)?$`)

// parseDisplayDecimal parses a money or share value as Sure returns it: either a
// plain decimal ("2.2113") or a display string with one currency symbol, comma
// thousands separators, and an optional leading minus ("$471.34", "-$0.20",
// "€1,000.00"). The sign is kept as written; callers must never derive a trade
// direction from it (SPEC §4.4 item 2). It never goes through float64. A blank
// or malformed value is a DecodeError naming field.
func parseDisplayDecimal(field, s string) (decimal.Decimal, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return decimal.Zero, &DecodeError{Field: field, Reason: "is blank"}
	}
	bad := &DecodeError{Field: field, Reason: "is not a decimal"}
	rs := []rune(s)
	neg, symbols := false, 0
	start := 0
prefix:
	for ; start < len(rs); start++ {
		r := rs[start]
		switch {
		case r == '-' || r == '−':
			if neg {
				return decimal.Zero, bad
			}
			neg = true
		case unicode.Is(unicode.Sc, r):
			symbols++
		case unicode.IsSpace(r):
		default:
			break prefix
		}
	}
	end := len(rs)
	for end > start && (unicode.Is(unicode.Sc, rs[end-1]) || unicode.IsSpace(rs[end-1])) {
		if unicode.Is(unicode.Sc, rs[end-1]) {
			symbols++
		}
		end--
	}
	core := string(rs[start:end])
	if symbols > 1 || !plainNumber.MatchString(core) {
		return decimal.Zero, bad
	}
	// A money display string always has exactly two fraction digits. Anything
	// else with a symbol ("€1.000", "€12.345") may use a dot as a thousands
	// separator, so it is rejected rather than misread.
	if symbols == 1 {
		if _, frac, ok := strings.Cut(core, "."); !ok || len(frac) != 2 {
			return decimal.Zero, bad
		}
	}
	d, err := decimal.NewFromString(strings.ReplaceAll(core, ",", ""))
	if err != nil {
		return decimal.Zero, bad
	}
	if neg {
		d = d.Neg()
	}
	return d, nil
}

// decodeDecimalField decodes one raw JSON value into a decimal. An absent or
// null value is zero, because the field is optional on the wire. A JSON string
// goes through parseDisplayDecimal; a JSON number is parsed from its text, so
// float64 is never used. Every failure is a DecodeError naming field.
func decodeDecimalField(field string, raw json.RawMessage) (decimal.Decimal, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return decimal.Zero, nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return decimal.Zero, &DecodeError{Field: field, Reason: "is not a decimal"}
		}
		return parseDisplayDecimal(field, s)
	}
	d, err := decimal.NewFromString(trimmed)
	if err != nil {
		return decimal.Zero, &DecodeError{Field: field, Reason: "is not a decimal"}
	}
	return d, nil
}

// present reports whether a raw JSON value was sent and is not null.
func present(raw json.RawMessage) bool {
	t := strings.TrimSpace(string(raw))
	return t != "" && t != "null"
}
