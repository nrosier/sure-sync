package actual

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// parseFixture opens a file from testdata, parses it, and fails the test on
// any open error. It returns the parse result and error for the caller.
func parseFixture(t *testing.T, name string) (Export, error) {
	t.Helper()
	f, err := os.Open("testdata/" + name)
	if err != nil {
		t.Fatalf("open fixture %s: %v", name, err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return ParseExport(f)
}

func TestParseExportValid(t *testing.T) {
	exp, err := parseFixture(t, "valid.json")
	if err != nil {
		t.Fatalf("ParseExport(valid.json) error: %v", err)
	}
	if got := len(exp.Accounts); got != 1 {
		t.Errorf("accounts: got %d, want 1", got)
	}
	if got := len(exp.CategoryGroups); got != 1 {
		t.Errorf("categoryGroups: got %d, want 1", got)
	}
	if got := len(exp.Categories); got != 1 {
		t.Errorf("categories: got %d, want 1", got)
	}
	if got := len(exp.Payees); got != 1 {
		t.Errorf("payees: got %d, want 1", got)
	}
	if got := len(exp.Transactions); got != 2 {
		t.Fatalf("transactions: got %d, want 2", got)
	}
	if got := exp.Transactions[0].Amount; got != -7550 {
		t.Errorf("first amount: got %d, want -7550", got)
	}
	if got := len(exp.Transactions[1].Subtransactions); got != 1 {
		t.Errorf("second transaction subtransactions: got %d, want 1", got)
	}
	if exp.ExportedAt == "" {
		t.Errorf("exportedAt: got empty, want ISO string")
	}
}

func TestParseExportErrorStage(t *testing.T) {
	_, err := parseFixture(t, "error_stage.json")
	if err == nil {
		t.Fatal("ParseExport(error_stage.json) returned nil error")
	}
	if !strings.Contains(err.Error(), "read") {
		t.Errorf("error %q does not name stage read", err)
	}
	// The error must carry the stage only; no other export field values.
	for _, leak := range []string{"ok", "version", "exportedAt", "acc-", "pay-"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("error %q leaks %q", err, leak)
		}
	}
}

func TestParseExportBadVersion(t *testing.T) {
	_, err := parseFixture(t, "bad_version.json")
	if err == nil {
		t.Fatal("ParseExport(bad_version.json) returned nil error")
	}
	if !strings.Contains(err.Error(), "version") {
		t.Errorf("error %q does not mention version", err)
	}
}

func TestParseExportFractionalAmount(t *testing.T) {
	_, err := parseFixture(t, "fractional.json")
	if err == nil {
		t.Fatal("ParseExport(fractional.json) returned nil error")
	}
	if !strings.Contains(err.Error(), "[0]") {
		t.Errorf("error %q does not name index 0", err)
	}
	if strings.Contains(err.Error(), "Synthetic Fractional Payee") {
		t.Errorf("error %q leaks payee name", err)
	}
}

func TestParseExportBadDate(t *testing.T) {
	_, err := parseFixture(t, "bad_date.json")
	if err == nil {
		t.Fatal("ParseExport(bad_date.json) returned nil error")
	}
	if !strings.Contains(err.Error(), "[0]") {
		t.Errorf("error %q does not name index 0", err)
	}
}

func TestParseExportEmptyReader(t *testing.T) {
	_, err := ParseExport(bytes.NewReader(nil))
	if err == nil {
		t.Fatal("ParseExport(empty) returned nil error")
	}
}

func TestParsePreferencesPresent(t *testing.T) {
	exp, err := parseFixture(t, "preferences.json")
	if err != nil {
		t.Fatalf("ParseExport(preferences.json) error: %v", err)
	}
	if exp.Preferences == nil {
		t.Fatal("preferences: got nil, want non-nil")
	}
	if got := exp.Preferences.DefaultCurrencyCode; got != "EUR" {
		t.Errorf("defaultCurrencyCode: got %q, want %q", got, "EUR")
	}
}

func TestParsePreferencesAbsent(t *testing.T) {
	exp, err := parseFixture(t, "valid.json")
	if err != nil {
		t.Fatalf("ParseExport(valid.json) error: %v", err)
	}
	if exp.Preferences != nil {
		t.Errorf("preferences: got %+v, want nil", exp.Preferences)
	}
}

func TestParsePreferencesStringBool(t *testing.T) {
	exp, err := parseFixture(t, "preferences_live_shape.json")
	if err != nil {
		t.Fatalf("ParseExport(preferences_live_shape.json) error: %v", err)
	}
	if exp.Preferences == nil {
		t.Fatal("preferences: got nil, want non-nil")
	}
	if got := exp.Preferences.DefaultCurrencyCode; got != "EUR" {
		t.Errorf("defaultCurrencyCode: got %q, want %q", got, "EUR")
	}
	if !exp.Preferences.CurrencySpaceBetweenAmountAndSymbol {
		t.Error("currencySpaceBetweenAmountAndSymbol: got false, want true")
	}
}

func TestParsePreferencesRejectsOtherValue(t *testing.T) {
	in := `{"version":1,"status":"ok","exportedAt":"2026-12-01T10:00:00.000Z","accounts":[],"categoryGroups":[],"categories":[],"payees":[],"transactions":[],"preferences":{"defaultCurrencyCode":"EUR","currencySpaceBetweenAmountAndSymbol":"maybe"}}`
	_, err := ParseExport(strings.NewReader(in))
	if err == nil {
		t.Fatal("ParseExport(spacing \"maybe\") returned nil error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "currencySpaceBetweenAmountAndSymbol") {
		t.Errorf("error %q does not name the field", msg)
	}
	if strings.Contains(msg, "maybe") {
		t.Errorf("error %q leaks the rejected value", msg)
	}
}

func TestParsePreferencesNull(t *testing.T) {
	in := `{"version":1,"status":"ok","exportedAt":"2026-12-01T10:00:00.000Z","accounts":[],"categoryGroups":[],"categories":[],"payees":[],"transactions":[],"preferences":null}`
	exp, err := ParseExport(strings.NewReader(in))
	if err != nil {
		t.Fatalf("ParseExport(preferences null) error: %v", err)
	}
	if exp.Preferences != nil {
		t.Errorf("preferences: got %+v, want nil", exp.Preferences)
	}
}
