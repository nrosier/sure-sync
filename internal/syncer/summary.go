package syncer

import (
	"fmt"

	"sure-sync/internal/state"
)

// Run statuses. The values match the sync_runs CHECK constraint (SPEC §5).
const (
	StatusSuccess      = state.RunSuccess
	StatusPartialError = state.RunPartialError
	StatusFailed       = state.RunFailed
)

// Summary holds the per-run totals. It carries counts and status only: no
// account, category, or transaction names and no Sure or Actual ids.
type Summary struct {
	Created int
	Updated int
	Deleted int
	Skipped int
	Errors  int
	Status  string
	DryRun  bool
}

// String prints the counts and status. It never includes names or ids.
func (s Summary) String() string {
	return fmt.Sprintf(
		"status=%s created=%d updated=%d deleted=%d skipped=%d errors=%d dry_run=%t",
		s.Status, s.Created, s.Updated, s.Deleted, s.Skipped, s.Errors, s.DryRun,
	)
}
