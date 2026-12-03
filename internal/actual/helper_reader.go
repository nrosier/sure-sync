package actual

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"time"

	"sure-sync/internal/config"
)

const (
	defaultHelperTimeout   = 180 * time.Second
	defaultHelperStartDate = "1900-01-01"
	fallbackNodeBinary     = "/opt/homebrew/bin/node"
	helperScriptRelPath    = "tools/actual-helper/export.mjs"
)

var (
	startDatePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	// stagePattern limits the stage name read from the helper's output file to a
	// short lowercase identifier, so file contents never reach an error message.
	stagePattern = regexp.MustCompile(`^[a-z]{1,32}$`)
)

// runnerFunc runs the helper command. Its error text is never surfaced.
type runnerFunc func(ctx context.Context, name string, args []string, env []string, dir string) error

// HelperReader runs tools/actual-helper/export.mjs and parses its JSON output.
// Credentials are passed only through Env, never in argv.
type HelperReader struct {
	RepoRoot   string
	NodeBinary string
	Timeout    time.Duration
	StartDate  string
	Env        []string

	runner runnerFunc
}

// Option configures a HelperReader in NewHelperReader.
type Option func(*HelperReader)

// WithNodeBinary sets the node executable to run.
func WithNodeBinary(path string) Option {
	return func(r *HelperReader) { r.NodeBinary = path }
}

// WithTimeout sets the maximum duration of one export run.
func WithTimeout(d time.Duration) Option {
	return func(r *HelperReader) { r.Timeout = d }
}

// WithStartDate sets the earliest transaction date (YYYY-MM-DD) to export.
func WithStartDate(date string) Option {
	return func(r *HelperReader) { r.StartDate = date }
}

// WithRunner replaces the command runner. Tests use it so no Node process starts.
func WithRunner(fn func(ctx context.Context, name string, args []string, env []string, dir string) error) Option {
	return func(r *HelperReader) { r.runner = fn }
}

// NewHelperReader validates repoRoot and the options, and builds the child
// environment from cfg. Errors name the setting but never echo its value.
func NewHelperReader(repoRoot string, cfg config.ActualConfig, opts ...Option) (*HelperReader, error) {
	if !filepath.IsAbs(repoRoot) {
		return nil, errors.New("repo root must be an absolute path")
	}
	info, err := os.Stat(repoRoot)
	if err != nil || !info.IsDir() {
		return nil, errors.New("repo root must be an existing directory")
	}

	nodeBinary := fallbackNodeBinary
	if p, err := exec.LookPath("node"); err == nil {
		nodeBinary = p
	}

	r := &HelperReader{
		RepoRoot:   repoRoot,
		NodeBinary: nodeBinary,
		Timeout:    defaultHelperTimeout,
		StartDate:  defaultHelperStartDate,
		runner:     defaultRunner,
	}
	for _, opt := range opts {
		opt(r)
	}

	if r.Timeout <= 0 {
		return nil, errors.New("helper timeout must be greater than zero")
	}
	if !startDatePattern.MatchString(r.StartDate) {
		return nil, errors.New("helper start date must be YYYY-MM-DD")
	}
	if r.NodeBinary == "" {
		return nil, errors.New("node binary must not be empty")
	}

	r.Env = []string{
		"ACTUAL_SERVER_URL=" + cfg.ServerURL,
		"ACTUAL_PASSWORD=" + cfg.Password,
		"ACTUAL_SYNC_ID=" + cfg.SyncID,
	}
	if cfg.EncryptionPassword != "" {
		r.Env = append(r.Env, "ACTUAL_ENCRYPTION_PASSWORD="+cfg.EncryptionPassword)
	}
	if cfg.DataDir != "" {
		r.Env = append(r.Env, "ACTUAL_DATA_DIR="+cfg.DataDir)
	}
	return r, nil
}

// ReadBudget runs the helper into a private temporary directory, parses the
// output file, and removes the directory on every path.
func (r *HelperReader) ReadBudget(ctx context.Context) (Export, error) {
	dir, err := os.MkdirTemp("", "sure-sync-actual-")
	if err != nil {
		return Export{}, errors.New("actual export could not create a temporary directory")
	}
	defer os.RemoveAll(dir)

	if err := os.Chmod(dir, 0o700); err != nil {
		return Export{}, errors.New("actual export could not restrict the temporary directory")
	}

	outPath := filepath.Join(dir, "export.json")
	args := []string{
		filepath.Join(r.RepoRoot, helperScriptRelPath),
		"--out", outPath,
		"--start", r.StartDate,
	}

	runCtx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()

	if err := r.runner(runCtx, r.NodeBinary, args, r.Env, r.RepoRoot); err != nil {
		// Timeout is checked first: a killed helper may leave a partial file.
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return Export{}, errors.New("actual export timed out")
		}
		if stage, ok := readFailureStage(outPath); ok {
			return Export{}, fmt.Errorf("actual export failed at stage %s", stage)
		}
		return Export{}, errors.New("actual export failed")
	}

	f, err := os.Open(outPath)
	if err != nil {
		return Export{}, errors.New("actual export produced no output")
	}
	defer f.Close()

	return ParseExport(f)
}

// readFailureStage returns the stage name when the file holds a helper error
// object with a well-formed stage. Any other content yields ok=false.
func readFailureStage(path string) (string, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	var failure struct {
		Status string `json:"status"`
		Stage  string `json:"stage"`
	}
	if err := json.Unmarshal(raw, &failure); err != nil {
		return "", false
	}
	if failure.Status != "error" || !stagePattern.MatchString(failure.Stage) {
		return "", false
	}
	return failure.Stage, true
}

// defaultRunner runs the helper with a context-bound command. The child's
// stdout and stderr are discarded so that nothing it prints reaches logs or errors.
func defaultRunner(ctx context.Context, name string, args []string, env []string, dir string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run()
}
