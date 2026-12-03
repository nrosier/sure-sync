package actual

import "context"

// Reader reads a budget export from Actual Budget. Implementations must be
// read-only: they never write to Actual Budget.
type Reader interface {
	ReadBudget(ctx context.Context) (Export, error)
}
