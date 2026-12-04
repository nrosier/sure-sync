package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sure-sync/internal/actual"
	"sure-sync/internal/config"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
	"sure-sync/internal/syncer"
	"sure-sync/internal/wealthfolio"
)

// stateDBFileName names the temporary state file used for an empty dry-run store.
const stateDBFileName = "sync_state.db"

// readerBuilder builds the Actual Budget reader. repoRoot is the working
// directory, which holds tools/actual-helper.
type readerBuilder func(repoRoot string, cfg config.Config) (syncer.Reader, error)

// sureBuilder builds the Sure client. In dry-run it records writes instead of
// sending them.
type sureBuilder func(cfg config.Config, dryRun bool) (syncer.Sure, error)

// wfReaderBuilder builds the Wealthfolio reader. It returns a nil reader when
// Wealthfolio is not configured, which leaves the engine stage off.
type wfReaderBuilder func(cfg config.Config) (syncer.WFReader, error)

// storeHandle is a state store that can be closed.
type storeHandle interface {
	syncer.Store
	Close() error
}

// storeBuilder opens the state store at path. In dry-run it never creates the
// file at path.
type storeBuilder func(path string, dryRun bool) (storeHandle, error)

// minSyncInterval is the shortest SYNC_INTERVAL the daemon accepts.
const minSyncInterval = time.Minute

// iterationFunc runs one sync iteration.
type iterationFunc func(ctx context.Context) error

// sleepFunc waits for d. It returns a non-nil error when ctx ends first.
type sleepFunc func(ctx context.Context, d time.Duration) error

// run parses args, loads config, and selects the mode. With --once it runs one
// sync. Otherwise it runs the daemon loop at SYNC_INTERVAL. It returns a
// non-nil error when a one-shot run failed.
func run(ctx context.Context, args []string) error {
	opts, err := parseArgs(args, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}

	cfg, err := loadConfig(opts.configPath, os.Getenv)
	if err != nil {
		return err
	}

	repoRoot, err := os.Getwd()
	if err != nil {
		return &stageError{stage: "working directory", err: err}
	}

	if opts.once {
		return syncOnce(ctx, cfg, repoRoot, opts.dryRun)
	}

	interval, err := daemonInterval(cfg.SyncInterval)
	if err != nil {
		return err
	}
	return runDaemon(ctx, interval, func(ctx context.Context) error {
		return syncOnce(ctx, cfg, repoRoot, opts.dryRun)
	}, sleepContext, os.Stderr)
}

// syncOnce wires fresh dependencies, runs one sync, and prints one summary
// line. The state store is closed before it returns.
func syncOnce(ctx context.Context, cfg config.Config, repoRoot string, dryRun bool) error {
	deps, closeStore, err := buildDeps(cfg, repoRoot, dryRun,
		helperReaderBuilder, sureClientBuilder, stateStoreBuilder)
	if err != nil {
		return err
	}
	if err := wireWealthfolio(&deps, cfg, wealthfolioReaderBuilder); err != nil {
		_ = closeStore()
		return err
	}

	sum, runErr := syncer.New(deps).Run(ctx, dryRun)

	line := sum.String()
	if dryRun {
		line = "dry-run: " + line
	}
	fmt.Fprintln(os.Stdout, line)

	switch {
	case runErr != nil:
		err = &stageError{stage: stageOf(runErr), err: runErr}
	case sum.Status == syncer.StatusFailed:
		err = &stageError{stage: "sync", err: errors.New("run status failed")}
	}
	if cerr := closeStore(); cerr != nil && err == nil {
		err = &stageError{stage: "close state store", err: cerr}
	}
	return err
}

// daemonInterval returns the sync interval for daemon mode. An empty raw value
// means SYNC_INTERVAL is not set.
func daemonInterval(raw string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, &usageError{msg: "daemon mode needs SYNC_INTERVAL or --once"}
	}
	return parseSyncInterval(raw)
}

// parseSyncInterval parses a SYNC_INTERVAL duration. Cron expressions are
// rejected with a dedicated message because they are not implemented. Error
// messages name the variable and never echo the value.
func parseSyncInterval(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if looksLikeCron(raw) {
		return 0, &usageError{msg: "SYNC_INTERVAL: cron schedules are not implemented yet"}
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, &usageError{msg: "SYNC_INTERVAL must be a duration such as 15m or 2h"}
	}
	if d < minSyncInterval {
		return 0, &usageError{msg: "SYNC_INTERVAL must be at least 1m"}
	}
	return d, nil
}

// looksLikeCron reports whether raw has the shape of a cron expression: five
// or six whitespace-separated fields, or an @-macro such as @hourly.
func looksLikeCron(raw string) bool {
	if strings.HasPrefix(raw, "@") {
		return true
	}
	n := len(strings.Fields(raw))
	return n == 5 || n == 6
}

// runDaemon runs iterate immediately and then once every interval. The next
// iteration starts only after the sleep that follows the previous one, so
// iterations never overlap. An iteration error is logged with its stage only
// and the loop continues. When ctx ends, the loop returns nil.
func runDaemon(ctx context.Context, interval time.Duration, iterate iterationFunc, sleep sleepFunc, logw io.Writer) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		if err := iterate(ctx); err != nil {
			fmt.Fprintf(logw, "sure-sync: iteration failed at %s\n", errorStage(err))
		}
		if err := sleep(ctx, interval); err != nil {
			return nil
		}
	}
}

// sleepContext waits for d or until ctx is done. It returns ctx.Err() when
// ctx ends first.
func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// errorStage returns the stage named by err, or "sync" when err has none.
func errorStage(err error) string {
	var se *stageError
	if errors.As(err, &se) {
		return se.stage
	}
	return "sync"
}

// loadConfig reads the YAML file at path (empty path skips the file) and the
// environment through getenv. Validation errors name the field only.
func loadConfig(path string, getenv func(string) string) (config.Config, error) {
	cfg, err := config.Load(path, getenv)
	if err != nil {
		return config.Config{}, &stageError{stage: "config", err: err}
	}
	return cfg, nil
}

// buildDeps wires the engine's collaborators from cfg using the injected
// builders. It returns the engine dependencies and a function that closes the
// store and removes any temporary state. The caller must call the function.
func buildDeps(
	cfg config.Config,
	repoRoot string,
	dryRun bool,
	rb readerBuilder,
	sb sureBuilder,
	stb storeBuilder,
) (syncer.Deps, func() error, error) {
	reader, err := rb(repoRoot, cfg)
	if err != nil {
		return syncer.Deps{}, nil, &stageError{stage: "build reader", err: err}
	}
	client, err := sb(cfg, dryRun)
	if err != nil {
		return syncer.Deps{}, nil, &stageError{stage: "build sure client", err: err}
	}
	store, err := stb(cfg.StateDBPath, dryRun)
	if err != nil {
		return syncer.Deps{}, nil, &stageError{stage: "open state store", err: err}
	}

	deps := syncer.Deps{
		Reader:            reader,
		Sure:              client,
		Store:             store,
		AccountMap:        cfg.AccountMap,
		ActualCurrency:    cfg.ActualCurrency,
		ExcludeAccounts:   cfg.ExcludeAccounts,
		ExcludeCategories: cfg.ExcludeCategories,
		StartDate:         cfg.StartDate,
		HistoryStartDate:  cfg.HistoryStartDate,
		BackupDir:         defaultBackupDir(cfg),
	}
	return deps, store.Close, nil
}

// defaultBackupDir is the state backup directory: <data dir>/backups, where
// the data dir is the directory of the state database.
func defaultBackupDir(cfg config.Config) string {
	return filepath.Join(filepath.Dir(cfg.StateDBPath), "backups")
}

// helperReaderBuilder is the production reader builder. It exports the full
// Actual history (the helper's default start), never from start_date or
// history_start_date: the starting valuation is the balance on start_date, so
// it must sum every row on or before it (SPEC §4.1, §7.7). The engine applies
// the history window when it syncs rows.
func helperReaderBuilder(repoRoot string, cfg config.Config) (syncer.Reader, error) {
	r, err := actual.NewHelperReader(repoRoot, cfg.Actual)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// wireWealthfolio adds the Wealthfolio stage to deps when wb returns a reader.
// The account map, transfer map, and investment tax category are copied only
// in that case, so an unconfigured run leaves deps unchanged. Errors name the
// stage only and never include the MCP token.
func wireWealthfolio(deps *syncer.Deps, cfg config.Config, wb wfReaderBuilder) error {
	r, err := wb(cfg)
	if err != nil {
		return &stageError{stage: "build wealthfolio reader", err: err}
	}
	if r == nil {
		return nil
	}
	deps.WFReader = r
	deps.WFAccountMap = cfg.WealthfolioAccountMap
	deps.WFTransferMap = cfg.WealthfolioTransferMap
	deps.InvestmentTaxCategory = cfg.InvestmentTaxCategory
	return nil
}

// wealthfolioReaderBuilder is the production Wealthfolio reader builder. It
// returns nil when wealthfolio_account_map is empty. The config loader has
// already checked the MCP settings when the map is set.
func wealthfolioReaderBuilder(cfg config.Config) (syncer.WFReader, error) {
	if len(cfg.WealthfolioAccountMap) == 0 {
		return nil, nil
	}
	c, err := wealthfolio.New(cfg.Wealthfolio.MCPURL, cfg.Wealthfolio.MCPToken)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// sureClientBuilder is the production Sure client builder.
func sureClientBuilder(cfg config.Config, dryRun bool) (syncer.Sure, error) {
	c, err := sure.New(cfg, sure.WithDryRun(dryRun))
	if err != nil {
		return nil, err
	}
	return c, nil
}

// ownedStore is a state store that also removes a temporary directory on Close.
type ownedStore struct {
	*state.Store
	dir string
}

// Close closes the database and removes the temporary directory, if any.
func (s ownedStore) Close() error {
	err := s.Store.Close()
	if s.dir != "" {
		err = errors.Join(err, os.RemoveAll(s.dir))
	}
	return err
}

// stateStoreBuilder is the production store builder. In dry-run it opens an
// existing state file read-only. When no state file exists, it opens an empty
// schema in a temporary directory that is removed on Close, so the configured
// path is never created. Outside dry-run it opens or creates the file.
func stateStoreBuilder(path string, dryRun bool) (storeHandle, error) {
	if !dryRun {
		if err := state.EnsureStateDir(path); err != nil {
			return nil, err
		}
		st, err := state.Open(path)
		if err != nil {
			return nil, err
		}
		return ownedStore{Store: st}, nil
	}

	_, statErr := os.Stat(path)
	switch {
	case statErr == nil:
		st, err := state.OpenReadOnly(path)
		if err != nil {
			return nil, err
		}
		return ownedStore{Store: st}, nil
	case !errors.Is(statErr, os.ErrNotExist):
		return nil, errors.New("state file check failed")
	}

	dir, err := os.MkdirTemp("", "sure-sync-dryrun-")
	if err != nil {
		return nil, errors.New("create temporary state directory failed")
	}
	st, err := state.Open(filepath.Join(dir, stateDBFileName))
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return ownedStore{Store: st, dir: dir}, nil
}

// engineStages lists the phase names the engine uses in its error prefixes.
// stageOf accepts only these, so no id from a wrapped cause can reach output.
var engineStages = map[string]bool{
	"read budget":      true,
	"map":              true,
	"resolve accounts": true,
	"backup":           true,
	"start run":        true,
	"finish run":       true,
	"categories":       true,
	"tags":             true,
	"valuations":       true,
	"transactions":     true,
	"split_parents":    true,
	"transfer_pairs":   true,
	"deletions":        true,
}

// stageOf returns the engine phase named at the start of err, or "sync" when
// the prefix is not a known phase.
func stageOf(err error) string {
	head, _, found := strings.Cut(err.Error(), ": ")
	if found && engineStages[head] {
		return head
	}
	return "sync"
}
