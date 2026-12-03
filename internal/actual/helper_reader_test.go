package actual

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sure-sync/internal/config"
)

const testPassword = "fake-password-not-real"

// fakeCall records what the runner received.
type fakeCall struct {
	args []string
	env  []string
}

// outArg returns the value following "--out" in args, or "" when absent.
func outArg(args []string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--out" {
			return args[i+1]
		}
	}
	return ""
}

// copyFixture copies testdata/<name> to dst with os.ReadFile and os.WriteFile.
func copyFixture(t *testing.T, name, dst string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatalf("write fixture copy: %v", err)
	}
}

// testConfig returns ActualConfig values that are fake and never used for network access.
func testConfig() config.ActualConfig {
	return config.ActualConfig{
		ServerURL: "http://actual.invalid",
		Password:  testPassword,
		SyncID:    "fake-sync-id",
	}
}

// newTestReader builds a HelperReader rooted at a temporary directory with the
// given runner. The runner is injected so that node never starts.
func newTestReader(t *testing.T, runner func(ctx context.Context, name string, args []string, env []string, dir string) error, opts ...Option) *HelperReader {
	t.Helper()
	all := append([]Option{WithNodeBinary("/fake/node"), WithRunner(runner)}, opts...)
	r, err := NewHelperReader(t.TempDir(), testConfig(), all...)
	if err != nil {
		t.Fatalf("NewHelperReader: %v", err)
	}
	return r
}

func TestHelperReadBudgetSuccess(t *testing.T) {
	var outPath string
	var outDir string
	runner := func(ctx context.Context, name string, args []string, env []string, dir string) error {
		outPath = outArg(args)
		outDir = filepath.Dir(outPath)
		copyFixture(t, "valid.json", outPath)
		return nil
	}
	r := newTestReader(t, runner)

	exp, err := r.ReadBudget(context.Background())
	if err != nil {
		t.Fatalf("ReadBudget error: %v", err)
	}
	if got := len(exp.Accounts); got != 1 {
		t.Errorf("accounts: got %d, want 1", got)
	}
	if !filepath.IsAbs(outPath) {
		t.Errorf("--out path is not absolute: %q", outPath)
	}
	if _, err := os.Stat(outDir); !os.IsNotExist(err) {
		t.Errorf("temp directory still exists after ReadBudget returned (stat err: %v)", err)
	}
}

func TestHelperReadBudgetFailureWithStage(t *testing.T) {
	runner := func(ctx context.Context, name string, args []string, env []string, dir string) error {
		copyFixture(t, "error_stage.json", outArg(args))
		return errors.New("exit status 1")
	}
	r := newTestReader(t, runner)

	_, err := r.ReadBudget(context.Background())
	if err == nil {
		t.Fatal("ReadBudget: want error, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "read") {
		t.Errorf("error %q does not name stage \"read\"", msg)
	}
	if strings.Contains(msg, "exit status 1") {
		t.Errorf("error %q leaks the runner error text", msg)
	}
}

func TestHelperReadBudgetFailureNoOutputFile(t *testing.T) {
	runner := func(ctx context.Context, name string, args []string, env []string, dir string) error {
		return errors.New("exit status 1")
	}
	r := newTestReader(t, runner)

	_, err := r.ReadBudget(context.Background())
	if err == nil {
		t.Fatal("ReadBudget: want error, got nil")
	}
	if strings.Contains(err.Error(), "stage") {
		t.Errorf("error %q should not mention a stage", err.Error())
	}
	if strings.Contains(err.Error(), "exit status 1") {
		t.Errorf("error %q leaks the runner error text", err.Error())
	}
}

func TestHelperReadBudgetTimeout(t *testing.T) {
	runner := func(ctx context.Context, name string, args []string, env []string, dir string) error {
		<-ctx.Done()
		return ctx.Err()
	}
	r := newTestReader(t, runner, WithTimeout(10*time.Millisecond))

	_, err := r.ReadBudget(context.Background())
	if err == nil {
		t.Fatal("ReadBudget: want error, got nil")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error %q does not say timed out", err.Error())
	}
}

func TestHelperReadBudgetStdoutStderrNeverInError(t *testing.T) {
	runner := func(ctx context.Context, name string, args []string, env []string, dir string) error {
		return errors.New("SECRET-MARKER-XYZ")
	}
	r := newTestReader(t, runner)

	_, err := r.ReadBudget(context.Background())
	if err == nil {
		t.Fatal("ReadBudget: want error, got nil")
	}
	if strings.Contains(err.Error(), "SECRET-MARKER-XYZ") {
		t.Errorf("error leaks child output: %q", err.Error())
	}
}

func TestHelperCredentialsInEnvironmentNotArgv(t *testing.T) {
	var call fakeCall
	runner := func(ctx context.Context, name string, args []string, env []string, dir string) error {
		call.args = args
		call.env = env
		return errors.New("exit status 1")
	}
	r := newTestReader(t, runner)

	if _, err := r.ReadBudget(context.Background()); err == nil {
		t.Fatal("ReadBudget: want error, got nil")
	}
	for _, a := range call.args {
		if strings.Contains(a, testPassword) {
			t.Errorf("password found in argv element %q", a)
		}
	}
	found := false
	for _, e := range call.env {
		if e == "ACTUAL_PASSWORD="+testPassword {
			found = true
		}
	}
	if !found {
		t.Errorf("env does not contain ACTUAL_PASSWORD")
	}
}

func TestHelperOutputDirectoryIs0700(t *testing.T) {
	var mode os.FileMode
	runner := func(ctx context.Context, name string, args []string, env []string, dir string) error {
		info, err := os.Stat(filepath.Dir(outArg(args)))
		if err != nil {
			t.Fatalf("stat output directory: %v", err)
		}
		mode = info.Mode().Perm()
		return errors.New("exit status 1")
	}
	r := newTestReader(t, runner)

	if _, err := r.ReadBudget(context.Background()); err == nil {
		t.Fatal("ReadBudget: want error, got nil")
	}
	if mode&0o077 != 0 {
		t.Errorf("output directory mode %o is accessible to group or others", mode)
	}
}

func TestNewHelperReaderRejectsRelativeRepoRoot(t *testing.T) {
	_, err := NewHelperReader("relative/path", testConfig(), WithNodeBinary("/fake/node"))
	if err == nil {
		t.Fatal("NewHelperReader: want error for relative repo root, got nil")
	}
}
