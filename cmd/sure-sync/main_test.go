package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sure-sync/internal/actual"
	"sure-sync/internal/config"
	"sure-sync/internal/syncer"
	"sure-sync/internal/wealthfolio"
)

// fakeReader satisfies syncer.Reader without touching Actual Budget.
type fakeReader struct{}

func (fakeReader) ReadBudget(context.Context) (actual.Export, error) {
	return actual.Export{}, nil
}

// fakeSure satisfies syncer.Sure. It is never called by these tests.
type fakeSure struct{ syncer.Sure }

// fakeStore satisfies storeHandle and records Close.
type fakeStore struct {
	syncer.Store
	closed *bool
}

func (s fakeStore) Close() error {
	*s.closed = true
	return nil
}

func TestFullResyncRejected(t *testing.T) {
	_, err := parseArgs([]string{"--once", "--full-resync"}, io.Discard)
	if err == nil {
		t.Fatal("expected --full-resync to be rejected")
	}
	if !strings.Contains(err.Error(), "not yet implemented") {
		t.Fatalf("error = %q, want it to say not yet implemented", err)
	}
	if got := exitCode(err); got != exitUsage {
		t.Fatalf("exit code = %d, want %d", got, exitUsage)
	}
}

func TestDaemonNeedsSyncInterval(t *testing.T) {
	// Without --once, parseArgs accepts the flags; run needs SYNC_INTERVAL.
	if _, err := parseArgs([]string{"--config", "x.yaml"}, io.Discard); err != nil {
		t.Fatalf("parseArgs without --once: %v", err)
	}
	_, err := daemonInterval("")
	if err == nil {
		t.Fatal("expected daemon mode to be rejected without SYNC_INTERVAL")
	}
	if err.Error() != "daemon mode needs SYNC_INTERVAL or --once" {
		t.Fatalf("error = %q, want the daemon-mode message", err)
	}
	if got := exitCode(err); got != exitUsage {
		t.Fatalf("exit code = %d, want %d", got, exitUsage)
	}
}

func TestParseSyncIntervalAccepts1m(t *testing.T) {
	d, err := parseSyncInterval("1m")
	if err != nil {
		t.Fatalf("parseSyncInterval(1m): %v", err)
	}
	if d != time.Minute {
		t.Fatalf("got %v, want 1m", d)
	}
}

func TestParseSyncIntervalAccepts2h(t *testing.T) {
	d, err := parseSyncInterval("2h")
	if err != nil {
		t.Fatalf("parseSyncInterval(2h): %v", err)
	}
	if d != 2*time.Hour {
		t.Fatalf("got %v, want 2h", d)
	}
}

func TestParseSyncIntervalRejectsUnder1m(t *testing.T) {
	for _, raw := range []string{"30s", "59s", "0"} {
		_, err := parseSyncInterval(raw)
		if err == nil {
			t.Fatalf("parseSyncInterval(%q) accepted a value under 1m", raw)
		}
		if !strings.Contains(err.Error(), "SYNC_INTERVAL") {
			t.Fatalf("error %q does not name SYNC_INTERVAL", err)
		}
	}
}

func TestParseSyncIntervalRejectsCron(t *testing.T) {
	for _, raw := range []string{"*/5 * * * *", "0 */2 * * * *", "@hourly"} {
		_, err := parseSyncInterval(raw)
		if err == nil {
			t.Fatalf("parseSyncInterval(%q) accepted a cron expression", raw)
		}
		if !strings.Contains(err.Error(), "cron schedules are not implemented yet") {
			t.Fatalf("error = %q, want the cron message", err)
		}
	}
}

func TestParseSyncIntervalRejectsGarbage(t *testing.T) {
	const garbage = "every-tuesday-xyz"
	_, err := parseSyncInterval(garbage)
	if err == nil {
		t.Fatal("expected garbage SYNC_INTERVAL to be rejected")
	}
	msg := err.Error()
	if !strings.Contains(msg, "SYNC_INTERVAL") {
		t.Fatalf("error %q does not name SYNC_INTERVAL", msg)
	}
	if strings.Contains(msg, garbage) {
		t.Fatalf("error %q echoes the value", msg)
	}
}

// loopEvents records the order of iterations and sleeps.
type loopEvents struct {
	events []string
}

// fakeSleep records each sleep and cancels the context after cancelAfter
// sleeps. It never waits in real time.
type fakeSleep struct {
	ev          *loopEvents
	cancel      context.CancelFunc
	cancelAfter int
	count       int
}

func (f *fakeSleep) sleep(ctx context.Context, d time.Duration) error {
	f.count++
	f.ev.events = append(f.ev.events, "sleep "+d.String())
	if f.count >= f.cancelAfter {
		f.cancel()
	}
	return ctx.Err()
}

func TestDaemonRunsImmediatelyThenEachInterval(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ev := &loopEvents{}
	fs := &fakeSleep{ev: ev, cancel: cancel, cancelAfter: 3}
	iterate := func(context.Context) error {
		ev.events = append(ev.events, "iter")
		return nil
	}

	err := runDaemon(ctx, 5*time.Minute, iterate, fs.sleep, io.Discard)
	if err != nil {
		t.Fatalf("runDaemon: %v", err)
	}
	want := []string{
		"iter", "sleep 5m0s",
		"iter", "sleep 5m0s",
		"iter", "sleep 5m0s",
	}
	if strings.Join(ev.events, "|") != strings.Join(want, "|") {
		t.Fatalf("events = %v, want %v", ev.events, want)
	}
}

func TestDaemonSurvivesIterationError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ev := &loopEvents{}
	fs := &fakeSleep{ev: ev, cancel: cancel, cancelAfter: 2}
	var logs strings.Builder
	calls := 0
	iterate := func(context.Context) error {
		calls++
		if calls == 1 {
			return &stageError{stage: "read budget", err: errors.New("read budget: boom")}
		}
		return nil
	}

	if err := runDaemon(ctx, time.Minute, iterate, fs.sleep, &logs); err != nil {
		t.Fatalf("runDaemon: %v", err)
	}
	if calls != 2 {
		t.Fatalf("iterations = %d, want 2 (the loop must continue after an error)", calls)
	}
	if !strings.Contains(logs.String(), "read budget") {
		t.Fatalf("log %q does not name the stage", logs.String())
	}
	if strings.Contains(logs.String(), "boom") {
		t.Fatalf("log %q echoes the error detail", logs.String())
	}
}

func TestDaemonStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ev := &loopEvents{}
	// Cancel on the first sleep: the loop must not iterate again.
	fs := &fakeSleep{ev: ev, cancel: cancel, cancelAfter: 1}
	calls := 0
	iterate := func(context.Context) error {
		calls++
		return nil
	}

	if err := runDaemon(ctx, time.Minute, iterate, fs.sleep, io.Discard); err != nil {
		t.Fatalf("runDaemon returned %v, want nil on cancel", err)
	}
	if calls != 1 {
		t.Fatalf("iterations = %d, want 1 after cancel during the first sleep", calls)
	}
}

func TestDaemonDoesNotOverlap(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ev := &loopEvents{}
	fs := &fakeSleep{ev: ev, cancel: cancel, cancelAfter: 4}
	active, maxActive := 0, 0
	iterate := func(context.Context) error {
		active++
		if active > maxActive {
			maxActive = active
		}
		active--
		return nil
	}

	if err := runDaemon(ctx, time.Minute, iterate, fs.sleep, io.Discard); err != nil {
		t.Fatalf("runDaemon: %v", err)
	}
	if maxActive != 1 {
		t.Fatalf("max concurrent iterations = %d, want 1", maxActive)
	}
}

func TestDryRunDaemonWritesNothing(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "data", "sync_state.db")
	cfg := config.Config{StateDBPath: statePath}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Each daemon iteration wires its deps with dryRun=true. The real store
	// builder must take the read-only path and create nothing on disk.
	var storeDryRun []bool
	stb := func(path string, dryRun bool) (storeHandle, error) {
		storeDryRun = append(storeDryRun, dryRun)
		return stateStoreBuilder(path, dryRun)
	}
	rb := func(string, config.Config) (syncer.Reader, error) { return fakeReader{}, nil }
	sb := func(config.Config, bool) (syncer.Sure, error) { return fakeSure{}, nil }
	iterate := func(context.Context) error {
		_, closeStore, err := buildDeps(cfg, dir, true, rb, sb, stb)
		if err != nil {
			return err
		}
		return closeStore()
	}
	ev := &loopEvents{}
	fs := &fakeSleep{ev: ev, cancel: cancel, cancelAfter: 2}

	if err := runDaemon(ctx, time.Minute, iterate, fs.sleep, io.Discard); err != nil {
		t.Fatalf("runDaemon: %v", err)
	}
	if len(storeDryRun) != 2 {
		t.Fatalf("store builder calls = %d, want 2", len(storeDryRun))
	}
	for i, dr := range storeDryRun {
		if !dr {
			t.Fatalf("iteration %d opened the store without dry-run", i)
		}
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state file exists after dry-run daemon (stat err = %v)", err)
	}
	if _, err := os.Stat(filepath.Dir(statePath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state directory exists after dry-run daemon (stat err = %v)", err)
	}
}

func TestConfigMissingFieldNamesFieldOnly(t *testing.T) {
	const baseURL = "https://sure.example.invalid"
	const otherSecret = "secret-value-should-not-appear"
	env := map[string]string{
		"SURE_BASE_URL":     baseURL,
		"START_DATE":        "2026-01-01",
		"ACTUAL_SERVER_URL": "https://actual.example.invalid",
		"ACTUAL_PASSWORD":   otherSecret,
		"ACTUAL_SYNC_ID":    "sync-id-value",
	}
	getenv := func(name string) string { return env[name] }

	_, err := loadConfig("", getenv)
	if err == nil {
		t.Fatal("expected a missing SURE_API_KEY to fail validation")
	}
	msg := err.Error()
	if !strings.Contains(msg, "SURE_API_KEY") {
		t.Fatalf("error %q does not name SURE_API_KEY", msg)
	}
	for _, value := range []string{baseURL, otherSecret, "sync-id-value"} {
		if strings.Contains(msg, value) {
			t.Fatalf("error %q leaks a config value", msg)
		}
	}
}

func TestDryRunSelectsReadOnlyStore(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "data", "sync_state.db")
	cfg := config.Config{StateDBPath: statePath}

	// The store builder is injected so the test can see the dry-run flag.
	var gotDryRun bool
	var closed bool
	stb := func(path string, dryRun bool) (storeHandle, error) {
		gotDryRun = dryRun
		return fakeStore{closed: &closed}, nil
	}
	rb := func(string, config.Config) (syncer.Reader, error) { return fakeReader{}, nil }
	sb := func(config.Config, bool) (syncer.Sure, error) { return fakeSure{}, nil }

	_, closeStore, err := buildDeps(cfg, dir, true, rb, sb, stb)
	if err != nil {
		t.Fatalf("buildDeps: %v", err)
	}
	if !gotDryRun {
		t.Fatal("store builder was not asked for dry-run")
	}
	if err := closeStore(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if !closed {
		t.Fatal("store was not closed")
	}

	// The real dry-run store builder must not create the configured file, nor
	// its parent directory, when no state file exists yet.
	st, err := stateStoreBuilder(statePath, true)
	if err != nil {
		t.Fatalf("stateStoreBuilder dry-run: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close dry-run store: %v", err)
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state file exists after dry-run wiring (stat err = %v)", err)
	}
	if _, err := os.Stat(filepath.Dir(statePath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state directory exists after dry-run wiring (stat err = %v)", err)
	}
}

// fakeWFReader satisfies syncer.WFReader without touching Wealthfolio.
type fakeWFReader struct{}

func (fakeWFReader) SearchActivities(context.Context) ([]wealthfolio.Activity, error) {
	return nil, nil
}

// wfTestToken is a token-shaped value that must never appear in wiring errors.
const wfTestToken = "tok-wf9-secret-value"

// wfTestConfig returns a config with Wealthfolio MCP settings and maps set.
func wfTestConfig() config.Config {
	return config.Config{
		Wealthfolio: config.WealthfolioConfig{
			MCPURL:   "https://wf.example.invalid/mcp",
			MCPToken: wfTestToken,
		},
		WealthfolioAccountMap:  map[string]string{"wf-acct-1": "11111111-2222-3333-4444-555555555555"},
		WealthfolioTransferMap: map[string]string{"wf-acct-1": "actual-acct-1"},
		InvestmentTaxCategory:  "Investment Taxes",
	}
}

func TestWiringOffWithoutWealthfolioMap(t *testing.T) {
	cfg := wfTestConfig()
	cfg.WealthfolioAccountMap = nil
	deps := syncer.Deps{}
	if err := wireWealthfolio(&deps, cfg, wealthfolioReaderBuilder); err != nil {
		t.Fatalf("wireWealthfolio: %v", err)
	}
	if deps.WFReader != nil {
		t.Fatal("WFReader is set without wealthfolio_account_map; the stage must stay off")
	}
	if deps.WFAccountMap != nil || deps.WFTransferMap != nil {
		t.Fatal("Wealthfolio maps were copied into deps while the stage is off")
	}
}

func TestWiringOnWithWealthfolioMap(t *testing.T) {
	cfg := wfTestConfig()
	// The fake builder stands in for the MCP client; the production builder is
	// checked separately below.
	fakeBuild := func(config.Config) (syncer.WFReader, error) { return fakeWFReader{}, nil }
	deps := syncer.Deps{}
	if err := wireWealthfolio(&deps, cfg, fakeBuild); err != nil {
		t.Fatalf("wireWealthfolio: %v", err)
	}
	if deps.WFReader == nil {
		t.Fatal("WFReader is nil with a valid wealthfolio_account_map")
	}
	if deps.WFAccountMap["wf-acct-1"] != cfg.WealthfolioAccountMap["wf-acct-1"] || len(deps.WFAccountMap) != 1 {
		t.Fatalf("WFAccountMap = %v, want a copy of the configured map", deps.WFAccountMap)
	}
	if deps.WFTransferMap["wf-acct-1"] != "actual-acct-1" || len(deps.WFTransferMap) != 1 {
		t.Fatalf("WFTransferMap = %v, want a copy of the configured map", deps.WFTransferMap)
	}

	// The production builder builds a real client from valid settings without
	// any network call, so it must yield a non-nil reader.
	r, err := wealthfolioReaderBuilder(cfg)
	if err != nil {
		t.Fatalf("wealthfolioReaderBuilder: %v", err)
	}
	if r == nil {
		t.Fatal("production builder returned nil reader with a valid map")
	}
}

func TestWiringPassesTaxCategory(t *testing.T) {
	cfg := wfTestConfig()
	cfg.InvestmentTaxCategory = config.DefaultInvestmentTaxCategory
	deps := syncer.Deps{}
	if err := wireWealthfolio(&deps, cfg, func(config.Config) (syncer.WFReader, error) {
		return fakeWFReader{}, nil
	}); err != nil {
		t.Fatalf("wireWealthfolio: %v", err)
	}
	if deps.InvestmentTaxCategory != "Investment Taxes" {
		t.Fatalf("InvestmentTaxCategory = %q, want the default \"Investment Taxes\"", deps.InvestmentTaxCategory)
	}

	cfg.InvestmentTaxCategory = "Custom Tax"
	deps = syncer.Deps{}
	if err := wireWealthfolio(&deps, cfg, func(config.Config) (syncer.WFReader, error) {
		return fakeWFReader{}, nil
	}); err != nil {
		t.Fatalf("wireWealthfolio: %v", err)
	}
	if deps.InvestmentTaxCategory != "Custom Tax" {
		t.Fatalf("InvestmentTaxCategory = %q, want \"Custom Tax\"", deps.InvestmentTaxCategory)
	}
}

func TestDefaultBackupDirWiring(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{StateDBPath: filepath.Join(dir, "data", "sync_state.db")}
	rb := func(string, config.Config) (syncer.Reader, error) { return fakeReader{}, nil }
	sb := func(config.Config, bool) (syncer.Sure, error) { return fakeSure{}, nil }
	stb := func(string, bool) (storeHandle, error) { return fakeStore{closed: new(bool)}, nil }

	deps, closeStore, err := buildDeps(cfg, dir, false, rb, sb, stb)
	if err != nil {
		t.Fatalf("buildDeps: %v", err)
	}
	defer func() { _ = closeStore() }()
	if want := filepath.Join(dir, "data", "backups"); deps.BackupDir != want {
		t.Fatalf("BackupDir = %q, want %q", deps.BackupDir, want)
	}
}

func TestWiringDoesNotEchoToken(t *testing.T) {
	// A bad URL makes wealthfolio.New fail. Its error must not carry the token.
	cfg := wfTestConfig()
	cfg.Wealthfolio.MCPURL = "ftp://wf.example.invalid/mcp"
	deps := syncer.Deps{}
	err := wireWealthfolio(&deps, cfg, wealthfolioReaderBuilder)
	if err == nil {
		t.Fatal("expected an invalid MCP URL to fail wiring")
	}
	if strings.Contains(err.Error(), wfTestToken) {
		t.Fatalf("wiring error %q echoes the token", err)
	}
	if !strings.HasPrefix(err.Error(), "build wealthfolio reader: ") {
		t.Fatalf("wiring error %q does not name the stage", err)
	}
	if deps.WFReader != nil {
		t.Fatal("WFReader was set after a failed build")
	}

	// A valid URL with a blank token must also fail without echoing anything.
	cfg = wfTestConfig()
	cfg.Wealthfolio.MCPToken = "   "
	err = wireWealthfolio(&deps, cfg, wealthfolioReaderBuilder)
	if err == nil {
		t.Fatal("expected a blank token to fail wiring")
	}
	if strings.Contains(err.Error(), wfTestToken) {
		t.Fatalf("wiring error %q echoes the token", err)
	}
}

// The production reader exports the full Actual history, not from start_date
// or history_start_date, so the starting valuation sums every row up to the
// anchor (SPEC §4.1).
func TestHelperReaderExportsFullHistory(t *testing.T) {
	cfg := config.Config{StartDate: "2026-01-01", HistoryStartDate: "2025-01-01"}
	r, err := helperReaderBuilder(t.TempDir(), cfg)
	if err != nil {
		t.Fatalf("helperReaderBuilder: %v", err)
	}
	hr, ok := r.(*actual.HelperReader)
	if !ok {
		t.Fatalf("reader is %T, want *actual.HelperReader", r)
	}
	if hr.StartDate != "1900-01-01" {
		t.Fatalf("helper start = %q, want the full-history default 1900-01-01", hr.StartDate)
	}
}

func TestWiringPassesHistoryStartDate(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{
		StateDBPath:      filepath.Join(dir, "sync_state.db"),
		StartDate:        "2026-01-01",
		HistoryStartDate: "2025-01-01",
	}
	rb := func(string, config.Config) (syncer.Reader, error) { return fakeReader{}, nil }
	sb := func(config.Config, bool) (syncer.Sure, error) { return fakeSure{}, nil }
	stb := func(string, bool) (storeHandle, error) { return fakeStore{closed: new(bool)}, nil }

	deps, closeStore, err := buildDeps(cfg, dir, false, rb, sb, stb)
	if err != nil {
		t.Fatalf("buildDeps: %v", err)
	}
	defer func() { _ = closeStore() }()
	if deps.StartDate != "2026-01-01" || deps.HistoryStartDate != "2025-01-01" {
		t.Fatalf("deps start=%q history=%q, want 2026-01-01 and 2025-01-01", deps.StartDate, deps.HistoryStartDate)
	}
}
