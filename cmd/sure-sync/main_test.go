package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sure-sync/internal/actual"
	"sure-sync/internal/config"
	"sure-sync/internal/syncer"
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

func TestNoOnceRejected(t *testing.T) {
	_, err := parseArgs([]string{"--config", "x.yaml"}, io.Discard)
	if err == nil {
		t.Fatal("expected daemon mode to be rejected without --once")
	}
	if !strings.Contains(err.Error(), "daemon mode is not implemented yet") {
		t.Fatalf("error = %q, want the daemon-mode message", err)
	}
	if got := exitCode(err); got != exitUsage {
		t.Fatalf("exit code = %d, want %d", got, exitUsage)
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
