// Package config loads sure-sync settings from an optional YAML file and
// environment variables. Environment variables override YAML values.
//
// Validation errors name the offending setting (the environment variable or
// YAML key) but never echo its value, so secrets cannot leak through logs.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Defaults applied when neither YAML nor the environment sets a value.
const (
	DefaultStateDBPath           = "./data/sync_state.db"
	DefaultRateLimitRPS          = 5.0
	DefaultInvestmentTaxCategory = "Investment Taxes"
)

// Environment variable names.
const (
	envSureBaseURL          = "SURE_BASE_URL"
	envSureAPIKey           = "SURE_API_KEY"
	envStateDBPath          = "STATE_DB_PATH"
	envStartDate            = "START_DATE"
	envHistoryStartDate     = "HISTORY_START_DATE"
	envSyncInterval         = "SYNC_INTERVAL"
	envRateLimitRPS         = "RATE_LIMIT_RPS"
	envActualServerURL      = "ACTUAL_SERVER_URL"
	envActualPassword       = "ACTUAL_PASSWORD"
	envActualSyncID         = "ACTUAL_SYNC_ID"
	envActualEncryptionPass = "ACTUAL_ENCRYPTION_PASSWORD"
	envActualDataDir        = "ACTUAL_DATA_DIR"
	envWealthfolioMCPURL    = "WF_MCP_URL"
	envWealthfolioMCPToken  = "WF_MCP_TOKEN"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

var startDatePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// Config is the fully resolved sure-sync configuration.
type Config struct {
	ConfigPath  string
	SureBaseURL string
	SureAPIKey  string
	StateDBPath string
	StartDate   string // YYYY-MM-DD; the anchor date of the starting valuation. Required, no default.
	// HistoryStartDate (YYYY-MM-DD) is the first day whose transactions and
	// Wealthfolio activities sync. It defaults to StartDate and must not be
	// after it. It never changes the anchor date or amount.
	HistoryStartDate  string
	SyncInterval      string
	RateLimitRPS      float64
	AccountMap        map[string]string // source account id -> Sure account UUID
	ActualCurrency    map[string]string // Actual account id -> ISO 4217 currency code
	ExcludeAccounts   []string
	ExcludeCategories []string
	Actual            ActualConfig
	Wealthfolio       WealthfolioConfig
	// WealthfolioAccountMap maps a Wealthfolio account id to a Sure account UUID.
	WealthfolioAccountMap map[string]string
	// WealthfolioTransferMap maps a Wealthfolio account id to the Actual account
	// id that is its bank side. Values are opaque Actual account ids.
	WealthfolioTransferMap map[string]string
	// InvestmentTaxCategory is the category used for investment tax entries.
	InvestmentTaxCategory string
}

// ActualConfig holds Actual Budget connection settings.
type ActualConfig struct {
	ServerURL          string
	Password           string
	SyncID             string
	EncryptionPassword string
	DataDir            string
}

// WealthfolioConfig holds Wealthfolio MCP connection settings.
type WealthfolioConfig struct {
	MCPURL   string
	MCPToken string
}

// fileConfig mirrors the YAML layout. Pointer fields distinguish "absent"
// from "zero value".
type fileConfig struct {
	Sure              fileSure          `yaml:"sure"`
	StateDBPath       string            `yaml:"state_db_path"`
	StartDate         string            `yaml:"start_date"`
	HistoryStartDate  string            `yaml:"history_start_date"`
	SyncInterval      string            `yaml:"sync_interval"`
	RateLimitRPS      *float64          `yaml:"rate_limit_rps"`
	AccountMap        map[string]string `yaml:"account_map"`
	ActualCurrency    map[string]string `yaml:"actual_currency"`
	ExcludeAccounts   []string          `yaml:"exclude_accounts"`
	ExcludeCategories []string          `yaml:"exclude_categories"`
	Actual            fileActual        `yaml:"actual"`
	Wealthfolio       fileWealthfolio   `yaml:"wealthfolio"`
	// Wealthfolio mapping keys are top-level, matching the other maps above.
	WealthfolioAccountMap  map[string]string `yaml:"wealthfolio_account_map"`
	WealthfolioTransferMap map[string]string `yaml:"wealthfolio_transfer_map"`
	InvestmentTaxCategory  *string           `yaml:"investment_tax_category"`
}

type fileSure struct {
	BaseURL string `yaml:"base_url"`
	APIKey  string `yaml:"api_key"`
}

type fileActual struct {
	ServerURL          string `yaml:"server_url"`
	Password           string `yaml:"password"`
	SyncID             string `yaml:"sync_id"`
	EncryptionPassword string `yaml:"encryption_password"`
	DataDir            string `yaml:"data_dir"`
}

type fileWealthfolio struct {
	MCPURL   string `yaml:"mcp_url"`
	MCPToken string `yaml:"mcp_token"`
}

// Load resolves configuration from the YAML file at path (skipped when path is
// empty) and then from getenv, where environment values win. Pass os.Getenv in
// production; tests inject a fake getenv so the real environment is never read.
func Load(path string, getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}

	cfg := Config{
		ConfigPath:             path,
		StateDBPath:            DefaultStateDBPath,
		RateLimitRPS:           DefaultRateLimitRPS,
		AccountMap:             map[string]string{},
		ActualCurrency:         map[string]string{},
		WealthfolioAccountMap:  map[string]string{},
		WealthfolioTransferMap: map[string]string{},
		InvestmentTaxCategory:  DefaultInvestmentTaxCategory,
	}

	if path != "" {
		if err := applyFile(path, &cfg); err != nil {
			return Config{}, err
		}
	}

	if err := applyEnv(&cfg, getenv); err != nil {
		return Config{}, err
	}

	// An unset history start date is the start date, so nothing changes.
	if cfg.HistoryStartDate == "" {
		cfg.HistoryStartDate = cfg.StartDate
	}

	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func applyFile(path string, cfg *Config) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config file %s: %w", path, err)
	}

	var fc fileConfig
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	// The decoder error is not wrapped: yaml type errors can echo field
	// values, and those may be secrets.
	if err := dec.Decode(&fc); err != nil {
		return fmt.Errorf("config file %s is not valid YAML or has an unknown or mistyped field", path)
	}

	setIfNotEmpty(&cfg.SureBaseURL, fc.Sure.BaseURL)
	setIfNotEmpty(&cfg.SureAPIKey, fc.Sure.APIKey)
	setIfNotEmpty(&cfg.StateDBPath, fc.StateDBPath)
	setIfNotEmpty(&cfg.StartDate, fc.StartDate)
	setIfNotEmpty(&cfg.HistoryStartDate, fc.HistoryStartDate)
	setIfNotEmpty(&cfg.SyncInterval, fc.SyncInterval)
	if fc.RateLimitRPS != nil {
		cfg.RateLimitRPS = *fc.RateLimitRPS
	}
	for k, v := range fc.AccountMap {
		cfg.AccountMap[k] = v
	}
	for k, v := range fc.ActualCurrency {
		cfg.ActualCurrency[k] = v
	}
	for k, v := range fc.WealthfolioAccountMap {
		cfg.WealthfolioAccountMap[k] = v
	}
	for k, v := range fc.WealthfolioTransferMap {
		cfg.WealthfolioTransferMap[k] = v
	}
	if fc.InvestmentTaxCategory != nil {
		cfg.InvestmentTaxCategory = *fc.InvestmentTaxCategory
	}
	if fc.ExcludeAccounts != nil {
		cfg.ExcludeAccounts = fc.ExcludeAccounts
	}
	if fc.ExcludeCategories != nil {
		cfg.ExcludeCategories = fc.ExcludeCategories
	}
	setIfNotEmpty(&cfg.Actual.ServerURL, fc.Actual.ServerURL)
	setIfNotEmpty(&cfg.Actual.Password, fc.Actual.Password)
	setIfNotEmpty(&cfg.Actual.SyncID, fc.Actual.SyncID)
	setIfNotEmpty(&cfg.Actual.EncryptionPassword, fc.Actual.EncryptionPassword)
	setIfNotEmpty(&cfg.Actual.DataDir, fc.Actual.DataDir)
	setIfNotEmpty(&cfg.Wealthfolio.MCPURL, fc.Wealthfolio.MCPURL)
	setIfNotEmpty(&cfg.Wealthfolio.MCPToken, fc.Wealthfolio.MCPToken)
	return nil
}

func applyEnv(cfg *Config, getenv func(string) string) error {
	env := func(name string) string { return strings.TrimSpace(getenv(name)) }

	setIfNotEmpty(&cfg.SureBaseURL, env(envSureBaseURL))
	setIfNotEmpty(&cfg.SureAPIKey, env(envSureAPIKey))
	setIfNotEmpty(&cfg.StateDBPath, env(envStateDBPath))
	setIfNotEmpty(&cfg.StartDate, env(envStartDate))
	setIfNotEmpty(&cfg.HistoryStartDate, env(envHistoryStartDate))
	setIfNotEmpty(&cfg.SyncInterval, env(envSyncInterval))
	setIfNotEmpty(&cfg.Actual.ServerURL, env(envActualServerURL))
	setIfNotEmpty(&cfg.Actual.Password, env(envActualPassword))
	setIfNotEmpty(&cfg.Actual.SyncID, env(envActualSyncID))
	setIfNotEmpty(&cfg.Actual.EncryptionPassword, env(envActualEncryptionPass))
	setIfNotEmpty(&cfg.Actual.DataDir, env(envActualDataDir))
	setIfNotEmpty(&cfg.Wealthfolio.MCPURL, env(envWealthfolioMCPURL))
	setIfNotEmpty(&cfg.Wealthfolio.MCPToken, env(envWealthfolioMCPToken))

	if raw := env(envRateLimitRPS); raw != "" {
		rps, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return fmt.Errorf("%s must be a number", envRateLimitRPS)
		}
		cfg.RateLimitRPS = rps
	}
	return nil
}

func (c Config) validate() error {
	var errs []error

	switch {
	case c.SureBaseURL == "":
		errs = append(errs, fmt.Errorf("%s is required", envSureBaseURL))
	default:
		u, err := url.Parse(c.SureBaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			// The raw value is deliberately not included in the message.
			errs = append(errs, fmt.Errorf("%s must be an http or https URL with a host", envSureBaseURL))
		}
	}

	if c.SureAPIKey == "" {
		errs = append(errs, fmt.Errorf("%s is required", envSureAPIKey))
	}

	// The value is never echoed: only the field name appears in the message.
	startOK := false
	if c.StartDate == "" {
		errs = append(errs, fmt.Errorf("%s (start_date) is required", envStartDate))
	} else if err := checkDate(envStartDate, "start_date", c.StartDate); err != nil {
		errs = append(errs, err)
	} else {
		startOK = true
	}
	// HistoryStartDate is empty only when StartDate is empty too (Load fills
	// it), and that case is reported above.
	if c.HistoryStartDate != "" {
		if err := checkDate(envHistoryStartDate, "history_start_date", c.HistoryStartDate); err != nil {
			errs = append(errs, err)
		} else if startOK && c.HistoryStartDate > c.StartDate {
			errs = append(errs, fmt.Errorf("%s (history_start_date) must be on or before start_date", envHistoryStartDate))
		}
	}

	if !(c.RateLimitRPS > 0) || math.IsInf(c.RateLimitRPS, 0) {
		errs = append(errs, fmt.Errorf("%s must be a finite number greater than 0", envRateLimitRPS))
	}

	keys := make([]string, 0, len(c.AccountMap))
	for k := range c.AccountMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !uuidPattern.MatchString(c.AccountMap[k]) {
			errs = append(errs, fmt.Errorf("account_map entry for source account %q must map to a UUID", k))
		}
	}

	wfKeys := make([]string, 0, len(c.WealthfolioAccountMap))
	for k := range c.WealthfolioAccountMap {
		wfKeys = append(wfKeys, k)
	}
	sort.Strings(wfKeys)
	for _, k := range wfKeys {
		if !uuidPattern.MatchString(c.WealthfolioAccountMap[k]) {
			errs = append(errs, fmt.Errorf("wealthfolio_account_map entry for Wealthfolio account %q must map to a UUID", k))
		}
	}

	// The MCP settings are needed only when the sync has accounts to read.
	// Only the variable names appear in these messages, never their values.
	if len(c.WealthfolioAccountMap) > 0 {
		if c.Wealthfolio.MCPURL == "" {
			errs = append(errs, fmt.Errorf("%s is required when wealthfolio_account_map is set", envWealthfolioMCPURL))
		}
		if c.Wealthfolio.MCPToken == "" {
			errs = append(errs, fmt.Errorf("%s is required when wealthfolio_account_map is set", envWealthfolioMCPToken))
		}
	}

	transferKeys := make([]string, 0, len(c.WealthfolioTransferMap))
	for k := range c.WealthfolioTransferMap {
		transferKeys = append(transferKeys, k)
	}
	sort.Strings(transferKeys)
	for _, k := range transferKeys {
		if strings.TrimSpace(k) == "" {
			errs = append(errs, fmt.Errorf("wealthfolio_transfer_map has an empty Wealthfolio account id key"))
		}
		if strings.TrimSpace(c.WealthfolioTransferMap[k]) == "" {
			errs = append(errs, fmt.Errorf("wealthfolio_transfer_map entry for Wealthfolio account %q must name an Actual account id", k))
		}
	}

	if strings.TrimSpace(c.InvestmentTaxCategory) == "" {
		errs = append(errs, fmt.Errorf("investment_tax_category must not be blank"))
	}

	return errors.Join(errs...)
}

// checkDate reports a date that is not a real YYYY-MM-DD calendar date. The
// message names the setting only, never its value.
func checkDate(envName, key, v string) error {
	if !startDatePattern.MatchString(v) {
		return fmt.Errorf("%s (%s) must be a date in YYYY-MM-DD form", envName, key)
	}
	if _, err := time.Parse("2006-01-02", v); err != nil {
		return fmt.Errorf("%s (%s) must be a real calendar date in YYYY-MM-DD form", envName, key)
	}
	return nil
}

func setIfNotEmpty(dst *string, v string) {
	if v != "" {
		*dst = v
	}
}
