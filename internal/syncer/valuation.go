package syncer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/shopspring/decimal"

	"sure-sync/internal/actual"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
)

// entityValuation is the sync_entities entity type for starting-balance
// valuations. The source id is the Actual account id.
const entityValuation = "valuation"

// isoDate is the only accepted date layout (YYYY-MM-DD).
const isoDate = "2006-01-02"

// syncValuations creates or updates one starting-balance valuation per mapped
// account at the start date (SPEC §4.1, E5). Valuations are never deleted.
func syncValuations(ctx context.Context, rs *runState) error {
	for _, a := range rs.accounts {
		if rs.accountSkipped(a.SourceID) {
			continue
		}
		if _, ok := rs.resolver.Accounts[a.SourceID]; !ok {
			continue
		}
		if err := syncOneValuation(ctx, rs, a.SourceID); err != nil {
			logItemError(entityValuation, err)
			rs.itemError()
		}
	}
	return nil
}

// syncOneValuation creates the valuation when none is stored. It PATCHes the
// stored valuation when the payload hash differs (start date or balance
// changed). An unchanged payload makes no call.
func syncOneValuation(ctx context.Context, rs *runState, actualAccountID string) error {
	amount, err := StartingBalance(rs.export, actualAccountID, rs.deps.StartDate)
	if err != nil {
		return err
	}
	req, err := sure.MapValuation(actualAccountID, amount, rs.deps.StartDate, rs.resolver)
	if err != nil {
		return err
	}
	hash, err := sure.Hash(req)
	if err != nil {
		return err
	}
	stored, found, err := rs.deps.Store.GetEntity(sourceActual, entityValuation, actualAccountID)
	if err != nil {
		return err
	}
	if found && stored.PayloadHash == hash {
		return nil
	}

	// oldAmount is the amount Sure holds now, for the change log. Empty means
	// it could not be read.
	oldAmount := ""
	if found {
		oldAmount = currentValuationAmount(ctx, rs, req.AccountID, stored.SureID)
	}

	// Adopt a valuation an earlier run created but did not record. The lookup
	// is a read, so it also runs in dry-run to keep the counts exact.
	if !found {
		adopted, err := adoptValuation(ctx, rs, req)
		if err != nil {
			return err
		}
		if adopted != nil {
			found = true
			stored = state.Entity{SureID: adopted.ID}
			oldAmount = adopted.Amount.String()
			if adopted.Amount.Equal(req.Amount) {
				// Sure already holds this exact valuation: record it, so the
				// next run is case B.
				rs.sum.Skipped++
				if !rs.writeOK() {
					return nil
				}
				return upsertValuationState(rs, actualAccountID, adopted.ID, hash)
			}
		}
	}

	if found {
		logValuationChange(actualAccountID, oldAmount, req.Amount, rs.dryRun)
	}

	if !rs.writeOK() {
		if found {
			rs.sum.Updated++
		} else {
			rs.sum.Created++
		}
		return nil
	}

	var sureID string
	if found {
		// The stored row keeps no date, so an earlier start date cannot be
		// compared here. Every change is logged before the PATCH.
		if _, err := rs.deps.Sure.UpdateValuation(ctx, stored.SureID, req); err != nil {
			return err
		}
		sureID = stored.SureID
		rs.sum.Updated++
	} else {
		created, err := rs.deps.Sure.CreateValuation(ctx, req)
		if err != nil {
			return err
		}
		if created == nil || created.ID == "" {
			return errors.New("sure returned a valuation without an id")
		}
		sureID = created.ID
		rs.sum.Created++
	}
	return upsertValuationState(rs, actualAccountID, sureID, hash)
}

// logValuationChange logs a starting-valuation PATCH (case C) at info level
// with the first 8 characters of the Actual account id and both amounts. An
// unchanged valuation is never logged, because it is never PATCHed.
func logValuationChange(actualAccountID, oldAmount string, newAmount decimal.Decimal, dryRun bool) {
	if oldAmount == "" {
		oldAmount = "unknown"
	}
	slog.Info("starting valuation changed: updating in place",
		"entity", entityValuation,
		"account", shortID(actualAccountID),
		"old_amount", oldAmount,
		"new_amount", newAmount.String(),
		"dry_run", dryRun)
}

// shortID returns the first 8 characters of an id.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// currentValuationAmount reads the amount of the stored valuation from Sure,
// for the change log only. It is a read, so it runs in dry-run too. Any
// failure, or a collaborator that cannot list valuations, yields "".
func currentValuationAmount(ctx context.Context, rs *runState, sureAccountID, sureID string) string {
	lister, ok := rs.deps.Sure.(ValuationLister)
	if !ok || sureID == "" {
		return ""
	}
	list, err := lister.ListValuations(ctx, sureAccountID)
	if err != nil {
		return ""
	}
	for _, v := range list {
		if v.ID == sureID {
			return v.Amount.String()
		}
	}
	return ""
}

// ValuationLister lists the valuations Sure holds on one account. *sure.Client
// satisfies it. The valuation adopt path is active only when the Sure
// collaborator implements it.
type ValuationLister interface {
	ListValuations(ctx context.Context, accountID string) ([]sure.Valuation, error)
}

var _ ValuationLister = (*sure.Client)(nil)

// adoptValuation finds a valuation that an earlier run created in Sure but did
// not record, so a re-run does not create a second one (there is no valuation
// DELETE). It matches only a valuation on the same account (account.id from
// the reply, required) and the same date that carries sure-sync's own notes,
// so a user's or Sure's own valuation, or another account's, is never adopted.
// A failed list is returned as an error, so the item fails closed and nothing
// is created. It returns nil when nothing matches or the collaborator cannot
// list valuations.
func adoptValuation(ctx context.Context, rs *runState, req sure.ValuationRequest) (*sure.Valuation, error) {
	lister, ok := rs.deps.Sure.(ValuationLister)
	if !ok {
		return nil, nil
	}
	list, err := lister.ListValuations(ctx, req.AccountID)
	if err != nil {
		return nil, err
	}
	for i := range list {
		v := list[i]
		// Every sure-sync valuation shares the start date and note, so the
		// account must match too. A row with no account id never matches.
		if v.ID != "" && v.AccountID != "" && v.AccountID == req.AccountID && v.Date == req.Date && v.Notes == req.Notes {
			return &v, nil
		}
	}
	return nil, nil
}

// upsertValuationState records the valuation's Sure id and payload hash.
// Callers must check writeOK first.
func upsertValuationState(rs *runState, actualAccountID, sureID, hash string) error {
	return rs.deps.Store.UpsertEntity(state.Entity{
		Source:       sourceActual,
		EntityType:   entityValuation,
		SourceID:     actualAccountID,
		SureID:       sureID,
		PayloadHash:  hash,
		LastSyncedAt: time.Now().UTC(),
	})
}

// StartingBalance returns the Actual balance of one account on startDate. It
// sums the signed amounts of top-level parent rows (split children live inside
// subtransactions and are not summed) dated on or before startDate. Tombstoned
// rows are skipped. The sum is over the raw export, before any exclusion
// filter, so exclusions do not change it.
func StartingBalance(e actual.Export, actualAccountID string, startDate string) (decimal.Decimal, error) {
	if _, err := time.Parse(isoDate, startDate); err != nil {
		return decimal.Zero, errors.New("start date is not YYYY-MM-DD")
	}
	var cents int64
	for i, tx := range e.Transactions {
		if boolVal(tx.Tombstone) || boolVal(tx.IsChild) {
			continue
		}
		if strVal(tx.AccountID) != actualAccountID {
			continue
		}
		if _, err := time.Parse(isoDate, tx.Date); err != nil {
			return decimal.Zero, fmt.Errorf("transactions[%d]: date is not a valid YYYY-MM-DD date", i)
		}
		if tx.Date > startDate {
			continue
		}
		cents += tx.Amount
	}
	return decimal.New(cents, -2), nil
}

// strVal dereferences an optional string; nil yields "".
func strVal(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// boolVal dereferences an optional bool; nil yields false.
func boolVal(b *bool) bool {
	return b != nil && *b
}
