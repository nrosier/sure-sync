package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"sure-sync/internal/actual"
	"sure-sync/internal/config"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
	"sure-sync/internal/syncer"
)

// stateDBFileName names the temporary state file used for an empty dry-run store.
const stateDBFileName = "sync_state.db"

// readerBuilder builds the Actual Budget reader. repoRoot is the working
// directory, which holds tools/actual-helper.
type readerBuilder func(repoRoot string, cfg config.Config) (syncer.Reader, error)

// sureBuilder builds the Sure client. In dry-run it records writes instead of
// sending them.
type sureBuilder func(cfg config.Config, dryRun bool) (syncer.Sure, error)

// storeHandle is a state store that can be closed.
type storeHandle interface {
	syncer.Store
	Close() error
}

// storeBuilder opens the state store at path. In dry-run it never creates the
// file at path.
type storeBuilder func(path string, dryRun bool) (storeHandle, error)

// run parses args, loads config, wires the dependencies, runs one sync, and
// prints one summary line. It returns a non-nil error when the run failed.
func run(ctx context.Context, args []string) (err error) {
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

	deps, closeStore, err := buildDeps(cfg, repoRoot, opts.dryRun,
		helperReaderBuilder, sureClientBuilder, stateStoreBuilder)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := closeStore(); cerr != nil && err == nil {
			err = &stageError{stage: "close state store", err: cerr}
		}
	}()

	sum, runErr := syncer.New(deps).Run(ctx, opts.dryRun)

	line := sum.String()
	if opts.dryRun {
		line = "dry-run: " + line
	}
	fmt.Fprintln(os.Stdout, line)

	if runErr != nil {
		return &stageError{stage: stageOf(runErr), err: runErr}
	}
	if sum.Status == syncer.StatusFailed {
		return &stageError{stage: "sync", err: errors.New("run status failed")}
	}
	return nil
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
	}
	return deps, store.Close, nil
}

// helperReaderBuilder is the production reader builder.
func helperReaderBuilder(repoRoot string, cfg config.Config) (syncer.Reader, error) {
	r, err := actual.NewHelperReader(repoRoot, cfg.Actual, actual.WithStartDate(cfg.StartDate))
	if err != nil {
		return nil, err
	}
	return r, nil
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
