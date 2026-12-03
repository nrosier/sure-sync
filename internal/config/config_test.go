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
