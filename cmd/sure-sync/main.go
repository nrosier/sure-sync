// Command sure-sync copies budget data from Actual Budget into Sure.
//
// This first version supports --config, --once, and --dry-run. Daemon mode,
// --full-resync, Docker, and signal handling beyond SIGINT are not implemented.
//
// Errors print the failing stage only. Config values, ids, names, and URLs
// never reach stdout or stderr.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
)

const defaultConfigPath = "config.yaml"

// Exit codes.
const (
	exitFailed = 1
	exitUsage  = 2
)

// options holds the parsed command-line flags.
type options struct {
	configPath string
	once       bool
	dryRun     bool
	fullResync bool
}

// usageError is a rejected command line. Its message is a fixed string that
// never contains a user-supplied value.
type usageError struct {
	msg string
}

func (e *usageError) Error() string { return e.msg }

// stageError names the stage that failed. Only stage is printed by main; err
// is kept for tests and debugging and may include field names but no values.
type stageError struct {
	stage string
	err   error
}

func (e *stageError) Error() string { return e.stage + ": " + e.err.Error() }

func (e *stageError) Unwrap() error { return e.err }

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, errorLine(err))
		os.Exit(exitCode(err))
	}
}

// parseArgs parses and validates the command line. Help output goes to usage.
// It returns flag.ErrHelp when help was requested.
func parseArgs(args []string, usage io.Writer) (options, error) {
	fs := flag.NewFlagSet("sure-sync", flag.ContinueOnError)
	// Parser messages can echo the rejected value, so they are discarded.
	fs.SetOutput(io.Discard)

	var o options
	fs.StringVar(&o.configPath, "config", defaultConfigPath, "path to the YAML config file")
	fs.BoolVar(&o.once, "once", false, "run one sync and exit")
	fs.BoolVar(&o.dryRun, "dry-run", false, "plan the sync without writing to Sure or the state store")
	fs.BoolVar(&o.fullResync, "full-resync", false, "rebuild sync state from scratch (not yet implemented)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(usage)
			fs.PrintDefaults()
			return o, flag.ErrHelp
		}
		return o, &usageError{msg: "invalid arguments; run with -h for usage"}
	}
	if fs.NArg() > 0 {
		return o, &usageError{msg: "unexpected positional arguments; run with -h for usage"}
	}
	if o.fullResync {
		return o, &usageError{msg: "--full-resync is not yet implemented"}
	}
	if !o.once {
		return o, &usageError{msg: "daemon mode is not implemented yet; pass --once"}
	}
	return o, nil
}

// exitCode maps an error from run to a process exit code.
func exitCode(err error) int {
	var ue *usageError
	if errors.As(err, &ue) {
		return exitUsage
	}
	return exitFailed
}

// errorLine is the single line printed to stderr. It names the stage only.
func errorLine(err error) string {
	var ue *usageError
	if errors.As(err, &ue) {
		return "sure-sync: " + ue.msg
	}
	var se *stageError
	if errors.As(err, &se) {
		return "sure-sync: " + se.stage + " failed"
	}
	return "sure-sync: failed"
}
