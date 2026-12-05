package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	fakeBaseURL   = "https://sure.example.test"
	fakeKey       = "test-key-not-real"
	fakeUUID      = "11111111-2222-3333-4444-555555555555"
	fakeStartDate = "2026-12-01"
)

// fakeEnv returns a getenv backed by a map, so the real environment is never read.
func fakeEnv(vars map[string]string) func(string) string {
	return func(name string) string { return vars[name] }
}

func writeYAML(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	return path
}

func TestLoad_EnvOverridesYAML(t *testing.T) {
	path := writeYAML(t, `
sure:
  base_url: https://yaml.example.test
  api_key: yaml-key-not-real
state_db_path: ./yaml/state.db
rate_limit_rps: 2
start_date: 2026-01-01
`)
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL":  fakeBaseURL,
		"SURE_API_KEY":   fakeKey,
		"RATE_LIMIT_RPS": "7.5",
	})

	cfg, err := Load(path, env)
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if cfg.SureBaseURL != fakeBaseURL {
		t.Errorf("SureBaseURL = %q, want env value %q", cfg.SureBaseURL, fakeBaseURL)
	}
	if cfg.SureAPIKey != fakeKey {
		t.Errorf("SureAPIKey = %q, want env value", cfg.SureAPIKey)
	}
	if cfg.RateLimitRPS != 7.5 {
		t.Errorf("RateLimitRPS = %v, want env value 7.5", cfg.RateLimitRPS)
	}
	// Not set in env, so the YAML value must survive.
	if cfg.StateDBPath != "./yaml/state.db" {
		t.Errorf("StateDBPath = %q, want YAML value", cfg.StateDBPath)
	}
}

func TestLoad_MissingAPIKeyRejectedWithoutEchoingSecrets(t *testing.T) {
	const secretLikeValue = "secret-value-marker-xyz"
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL":   fakeBaseURL,
		"SURE_API_KEY":    "",
		"START_DATE":      fakeStartDate,
		"ACTUAL_PASSWORD": secretLikeValue,
	})

	_, err := Load("", env)
	if err == nil {
		t.Fatal("expected error for missing SURE_API_KEY, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "SURE_API_KEY") {
		t.Errorf("error %q should name the variable SURE_API_KEY", msg)
	}
	for _, secret := range []string{fakeKey, secretLikeValue, fakeBaseURL} {
		if strings.Contains(msg, secret) {
			t.Errorf("error %q leaks value %q", msg, secret)
		}
	}
}

func TestLoad_InvalidBaseURLErrorDoesNotEchoValue(t *testing.T) {
	const badURL = "ftp://bad-host.example.test/secret-path"
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL": badURL,
		"SURE_API_KEY":  fakeKey,
		"START_DATE":    fakeStartDate,
	})

	_, err := Load("", env)
	if err == nil {
		t.Fatal("expected error for non-http base URL, got nil")
	}
	if strings.Contains(err.Error(), badURL) || strings.Contains(err.Error(), "secret-path") {
		t.Errorf("error %q echoes the base URL value", err.Error())
	}
}

func TestLoad_NonUUIDAccountMapRejected(t *testing.T) {
	path := writeYAML(t, `
account_map:
  acct-actual-1: not-a-uuid
`)
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL": fakeBaseURL,
		"SURE_API_KEY":  fakeKey,
		"START_DATE":    fakeStartDate,
	})

	_, err := Load(path, env)
	if err == nil {
		t.Fatal("expected error for non-UUID account_map value, got nil")
	}
	if strings.Contains(err.Error(), "not-a-uuid") {
		t.Errorf("error %q echoes the account_map value", err.Error())
	}
}

func TestLoad_ValidUUIDAccountMapAccepted(t *testing.T) {
	path := writeYAML(t, `
account_map:
  acct-actual-1: `+fakeUUID+`
`)
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL": fakeBaseURL,
		"SURE_API_KEY":  fakeKey,
		"START_DATE":    fakeStartDate,
	})

	cfg, err := Load(path, env)
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if got := cfg.AccountMap["acct-actual-1"]; got != fakeUUID {
		t.Errorf("AccountMap entry = %q, want %q", got, fakeUUID)
	}
}

func TestLoad_RateLimitDefaultsToFive(t *testing.T) {
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL": fakeBaseURL,
		"SURE_API_KEY":  fakeKey,
		"START_DATE":    fakeStartDate,
	})

	cfg, err := Load("", env)
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if cfg.RateLimitRPS != 5 {
		t.Errorf("RateLimitRPS = %v, want default 5", cfg.RateLimitRPS)
	}
	if cfg.StateDBPath != DefaultStateDBPath {
		t.Errorf("StateDBPath = %q, want default %q", cfg.StateDBPath, DefaultStateDBPath)
	}
}

func TestLoad_NonPositiveRateLimitRejected(t *testing.T) {
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL":  fakeBaseURL,
		"SURE_API_KEY":   fakeKey,
		"START_DATE":     fakeStartDate,
		"RATE_LIMIT_RPS": "0",
	})

	_, err := Load("", env)
	if err == nil || !strings.Contains(err.Error(), "RATE_LIMIT_RPS") {
		t.Fatalf("expected RATE_LIMIT_RPS error, got %v", err)
	}
}

func TestStartDateRequired(t *testing.T) {
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL": fakeBaseURL,
		"SURE_API_KEY":  fakeKey,
	})

	_, err := Load("", env)
	if err == nil {
		t.Fatal("expected error for missing START_DATE, got nil")
	}
	if !strings.Contains(err.Error(), "START_DATE") {
		t.Errorf("error %q should name START_DATE", err.Error())
	}
}

func TestStartDateInvalid(t *testing.T) {
	for _, bad := range []string{"2026-13-01", "2026-12-01T00:00:00"} {
		env := fakeEnv(map[string]string{
			"SURE_BASE_URL": fakeBaseURL,
			"SURE_API_KEY":  fakeKey,
			"START_DATE":    bad,
		})

		_, err := Load("", env)
		if err == nil {
			t.Errorf("START_DATE %q: expected error, got nil", bad)
			continue
		}
		if !strings.Contains(err.Error(), "START_DATE") {
			t.Errorf("START_DATE %q: error %q should name START_DATE", bad, err.Error())
		}
		if strings.Contains(err.Error(), bad) {
			t.Errorf("START_DATE %q: error %q echoes the value", bad, err.Error())
		}
	}
}

func TestStartDateValid(t *testing.T) {
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL": fakeBaseURL,
		"SURE_API_KEY":  fakeKey,
		"START_DATE":    fakeStartDate,
	})

	cfg, err := Load("", env)
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if cfg.StartDate != fakeStartDate {
		t.Errorf("StartDate = %q, want %q", cfg.StartDate, fakeStartDate)
	}
}

func TestStartDateEnvOverride(t *testing.T) {
	path := writeYAML(t, `
start_date: 2026-01-01
`)
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL": fakeBaseURL,
		"SURE_API_KEY":  fakeKey,
		"START_DATE":    fakeStartDate,
	})

	cfg, err := Load(path, env)
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if cfg.StartDate != fakeStartDate {
		t.Errorf("StartDate = %q, want env value %q", cfg.StartDate, fakeStartDate)
	}
}

const (
	fakeWFMCPURL   = "https://wf.example.test/mcp"
	fakeWFMCPToken = "fake-token-not-real"
)

func TestWealthfolioMapsLoadFromYAML(t *testing.T) {
	path := writeYAML(t, `
wealthfolio_account_map:
  wf-account-1: `+fakeUUID+`
wealthfolio_transfer_map:
  wf-account-1: actual-bank-account-1
investment_tax_category: Tax Lots
`)
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL": fakeBaseURL,
		"SURE_API_KEY":  fakeKey,
		"START_DATE":    fakeStartDate,
		"WF_MCP_URL":    fakeWFMCPURL,
		"WF_MCP_TOKEN":  fakeWFMCPToken,
	})

	cfg, err := Load(path, env)
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if got := cfg.WealthfolioAccountMap["wf-account-1"]; got != fakeUUID {
		t.Errorf("WealthfolioAccountMap entry = %q, want %q", got, fakeUUID)
	}
	if got := cfg.WealthfolioTransferMap["wf-account-1"]; got != "actual-bank-account-1" {
		t.Errorf("WealthfolioTransferMap entry = %q, want actual-bank-account-1", got)
	}
	if cfg.InvestmentTaxCategory != "Tax Lots" {
		t.Errorf("InvestmentTaxCategory = %q, want Tax Lots", cfg.InvestmentTaxCategory)
	}
}

func TestWealthfolioAccountMapRejectsNonUUID(t *testing.T) {
	const badValue = "not-a-uuid-value"
	path := writeYAML(t, `
wealthfolio_account_map:
  wf-account-1: `+badValue+`
`)
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL": fakeBaseURL,
		"SURE_API_KEY":  fakeKey,
		"START_DATE":    fakeStartDate,
		"WF_MCP_URL":    fakeWFMCPURL,
		"WF_MCP_TOKEN":  fakeWFMCPToken,
	})

	_, err := Load(path, env)
	if err == nil {
		t.Fatal("expected error for non-UUID wealthfolio_account_map value, got nil")
	}
	if !strings.Contains(err.Error(), "wealthfolio_account_map") {
		t.Errorf("error %q should name wealthfolio_account_map", err.Error())
	}
	if strings.Contains(err.Error(), badValue) {
		t.Errorf("error %q echoes the wealthfolio_account_map value", err.Error())
	}
}

func TestWealthfolioNeedsMCPWhenMapped(t *testing.T) {
	path := writeYAML(t, `
wealthfolio_account_map:
  wf-account-1: `+fakeUUID+`
`)
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL": fakeBaseURL,
		"SURE_API_KEY":  fakeKey,
		"START_DATE":    fakeStartDate,
	})

	_, err := Load(path, env)
	if err == nil {
		t.Fatal("expected error when MCP settings are missing, got nil")
	}
	if !strings.Contains(err.Error(), "WF_MCP_URL") || !strings.Contains(err.Error(), "WF_MCP_TOKEN") {
		t.Errorf("error %q should name WF_MCP_URL and WF_MCP_TOKEN", err.Error())
	}
}

func TestWealthfolioTaxCategoryDefault(t *testing.T) {
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL": fakeBaseURL,
		"SURE_API_KEY":  fakeKey,
		"START_DATE":    fakeStartDate,
	})

	cfg, err := Load("", env)
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if cfg.InvestmentTaxCategory != "Investment Taxes" {
		t.Errorf("InvestmentTaxCategory = %q, want default %q", cfg.InvestmentTaxCategory, "Investment Taxes")
	}
}

func TestWealthfolioTaxCategoryBlankRejected(t *testing.T) {
	path := writeYAML(t, `
investment_tax_category: "   "
`)
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL": fakeBaseURL,
		"SURE_API_KEY":  fakeKey,
		"START_DATE":    fakeStartDate,
	})

	_, err := Load(path, env)
	if err == nil || !strings.Contains(err.Error(), "investment_tax_category") {
		t.Fatalf("expected investment_tax_category error, got %v", err)
	}
}

func TestWealthfolioTransferMapEmptyRejected(t *testing.T) {
	cases := map[string]string{
		"empty value": `
wealthfolio_transfer_map:
  wf-account-1: ""
`,
		"empty key": `
wealthfolio_transfer_map:
  "": actual-bank-account-1
`,
	}
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL": fakeBaseURL,
		"SURE_API_KEY":  fakeKey,
		"START_DATE":    fakeStartDate,
	})

	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Load(writeYAML(t, body), env)
			if err == nil || !strings.Contains(err.Error(), "wealthfolio_transfer_map") {
				t.Fatalf("expected wealthfolio_transfer_map error, got %v", err)
			}
		})
	}
}

func TestWealthfolioTokenNotEchoed(t *testing.T) {
	const token = "fake-token-echo-check"
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL": fakeBaseURL,
		"SURE_API_KEY":  fakeKey,
		"START_DATE":    fakeStartDate,
		"WF_MCP_TOKEN":  token,
	})
	path := writeYAML(t, `
wealthfolio_account_map:
  wf-account-1: `+fakeUUID+`
`)

	_, err := Load(path, env)
	if err == nil {
		t.Fatal("expected error for missing WF_MCP_URL, got nil")
	}
	if strings.Contains(err.Error(), token) {
		t.Errorf("error %q echoes the WF_MCP_TOKEN value", err.Error())
	}
}

// historyEnv is a minimal valid environment plus the given overrides.
func historyEnv(extra map[string]string) func(string) string {
	vars := map[string]string{
		"SURE_BASE_URL": fakeBaseURL,
		"SURE_API_KEY":  fakeKey,
		"START_DATE":    "2026-01-01",
	}
	for k, v := range extra {
		vars[k] = v
	}
	return fakeEnv(vars)
}

func TestLoad_HistoryStartDateDefaultsToStartDate(t *testing.T) {
	cfg, err := Load("", historyEnv(nil))
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if cfg.HistoryStartDate != "2026-01-01" {
		t.Errorf("HistoryStartDate = %q, want start_date 2026-01-01", cfg.HistoryStartDate)
	}
}

func TestLoad_HistoryStartDateFromYAML(t *testing.T) {
	path := writeYAML(t, "start_date: 2026-01-01\nhistory_start_date: 2025-01-01\n")
	cfg, err := Load(path, fakeEnv(map[string]string{"SURE_BASE_URL": fakeBaseURL, "SURE_API_KEY": fakeKey}))
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if cfg.HistoryStartDate != "2025-01-01" || cfg.StartDate != "2026-01-01" {
		t.Errorf("history=%q start=%q, want 2025-01-01 and 2026-01-01", cfg.HistoryStartDate, cfg.StartDate)
	}
}

func TestLoad_HistoryStartDateEqualToStartDateIsValid(t *testing.T) {
	if _, err := Load("", historyEnv(map[string]string{"HISTORY_START_DATE": "2026-01-01"})); err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
}

func TestLoad_HistoryStartDateAfterStartDateIsError(t *testing.T) {
	_, err := Load("", historyEnv(map[string]string{"HISTORY_START_DATE": "2026-01-02"}))
	if err == nil {
		t.Fatal("Load returned nil error for history_start_date after start_date")
	}
	if !strings.Contains(err.Error(), "history_start_date") || !strings.Contains(err.Error(), "HISTORY_START_DATE") {
		t.Errorf("error %q does not name the key", err)
	}
	if strings.Contains(err.Error(), "2026-01-02") {
		t.Errorf("error %q echoes the value", err)
	}
}

func TestLoad_HistoryStartDateMalformedIsError(t *testing.T) {
	for _, v := range []string{"2025-1-1", "2025-02-30", "yesterday"} {
		_, err := Load("", historyEnv(map[string]string{"HISTORY_START_DATE": v}))
		if err == nil {
			t.Fatalf("Load accepted history_start_date %q", v)
		}
		if !strings.Contains(err.Error(), "history_start_date") {
			t.Errorf("error %q does not name history_start_date", err)
		}
	}
}

func TestLoad_HistoryStartDateEnvOverridesYAML(t *testing.T) {
	path := writeYAML(t, "start_date: 2026-01-01\nhistory_start_date: 2025-06-01\n")
	env := fakeEnv(map[string]string{
		"SURE_BASE_URL":      fakeBaseURL,
		"SURE_API_KEY":       fakeKey,
		"HISTORY_START_DATE": "2025-01-01",
	})
	cfg, err := Load(path, env)
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if cfg.HistoryStartDate != "2025-01-01" {
		t.Errorf("HistoryStartDate = %q, want env value 2025-01-01", cfg.HistoryStartDate)
	}
}
