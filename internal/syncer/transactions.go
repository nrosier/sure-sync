package syncer

import (
	"context"
	"errors"
	"net/http"
	"time"

	"sure-sync/internal/domain"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
)

// entityTransaction is the entity type for standard transactions in
// sync_entities (SPEC §5).
const entityTransaction = "transaction"

// syncStandardTransactions reconciles standard transactions against Sure (SPEC
// §4.3, §5). Only rows inside the sync window (inSyncWindow) are synced. A
// stored standard row outside the window is deleted like a removed row (case
// D), because the starting valuation counts it now. Split parents, split children, and transfer
// legs are deferred to a later stage and are never written here. A deletion
// pass follows the create and update pass. Item errors are counted with
// itemError and never stop the run.
func syncStandardTransactions(ctx context.Context, rs *runState) error {
	currencies := accountCurrencies(rs.accounts)

	// present holds every source id in the current export, including skipped and
	// deferred rows. A stored row whose id is present is never deleted.
	// A row matched to a Wealthfolio transfer is left out of present, so an
	// earlier standalone copy of it is deleted: the matched pair now carries it.
	// A standard row outside the window (for example on StartDate) is left out
	// too: the starting valuation counts it, so a synced copy would count it
	// twice. Split parents and transfer legs stay present; their own stages
	// decide.
	present := make(map[string]bool, len(rs.transactions))
	for _, t := range rs.transactions {
		if rs.wf.matchedActual[t.SourceID] {
			continue
		}
		if isStandardTransaction(t) && !rs.inSyncWindow(t.Date) {
			continue
		}
		present[t.SourceID] = true
	}

	for _, t := range rs.transactions {
		if !isStandardTransaction(t) || !rs.inSyncWindow(t.Date) {
			continue
		}
		// The Wealthfolio stage syncs this row as one leg of a matched pair, so
		// it is not synced here too (money is not counted twice).
		if rs.wf.matchedActual[t.SourceID] {
			continue
		}
		if rs.accountSkipped(t.AccountSourceID) {
			continue
		}
		if err := syncOneTransaction(ctx, rs, t, currencies); err != nil {
			logItemError(entityTransaction, err)
			rs.itemError()
		}
	}

	syncDeletedTransactions(ctx, rs, present)
	return nil
}

// isStandardTransaction reports whether a row is a plain transaction: not a
// split parent, not a split child, and not one leg of a linked transfer.
func isStandardTransaction(t domain.Transaction) bool {
	return !t.IsSplitParent && t.ParentSourceID == "" && t.TransferPairID == ""
}

// inSyncWindow reports whether a row dated date (YYYY-MM-DD) is synced. When
// HistoryStartDate is unset or equal to StartDate, only rows strictly after
// StartDate sync, because the start date itself is covered by the starting
// valuation. When HistoryStartDate is earlier, every row dated on or after it
// syncs as history, including rows on or before StartDate: Sure counts only
// transactions dated after the latest valuation toward the balance, so these
// rows do not change it. The valuation amount is always computed from every
// row on or before StartDate, whatever the window. Actual rows before the
// history start are not mapped at all (mappedExport); rows on StartDate (by
// default) and Wealthfolio rows are mapped and filtered per stage.
func (rs *runState) inSyncWindow(date string) bool {
	history := rs.historyStart()
	if history >= rs.deps.StartDate {
		return date > rs.deps.StartDate
	}
	return date >= history
}

// historyStart is HistoryStartDate, or StartDate when it is unset.
func (rs *runState) historyStart() string {
	if rs.deps.HistoryStartDate == "" {
		return rs.deps.StartDate
	}
	return rs.deps.HistoryStartDate
}

// accountCurrencies maps each Actual account id to its currency. The Actual
// transaction export carries no currency, so the account's currency is used.
func accountCurrencies(accounts []domain.Account) map[string]string {
	out := make(map[string]string, len(accounts))
	for _, a := range accounts {
		out[a.SourceID] = a.Currency
	}
	return out
}

// syncOneTransaction applies cases A to C to one standard transaction. A row
// missing from sync_entities, or tombstoned there, is created. A row with an
// unchanged payload hash is skipped. A changed hash is patched.
func syncOneTransaction(ctx context.Context, rs *runState, t domain.Transaction, currencies map[string]string) error {
	if t.Currency == "" {
		t.Currency = currencies[t.AccountSourceID]
	}
	req, err := sure.MapTransaction(t, rs.resolver)
	if err != nil {
		return err
	}
	hash, err := sure.Hash(req)
	if err != nil {
		return err
	}
	stored, found, err := rs.deps.Store.GetEntity(sourceActual, entityTransaction, t.SourceID)
	if err != nil {
		return err
	}

	switch {
	case !found || stored.IsDeleted:
		return createTransaction(ctx, rs, sourceActual, t.SourceID, req, hash)
	case stored.PayloadHash == hash:
		return nil
	default:
		return updateTransaction(ctx, rs, sourceActual, t.SourceID, stored.SureID, req, hash)
	}
}

// createTransaction sends the create request and records the new Sure id. State
// is written only after Sure accepts the request.
func createTransaction(ctx context.Context, rs *runState, source, sourceID string, req sure.TransactionRequest, hash string) error {
	if !rs.writeOK() {
		rs.sum.Created++
		return nil
	}
	created, err := rs.deps.Sure.CreateTransaction(ctx, req)
	if err != nil {
		return err
	}
	if created == nil || created.ID == "" {
		return errors.New("sure returned a transaction without an id")
	}
	rs.sum.Created++
	return rs.deps.Store.UpsertEntity(state.Entity{
		Source:       source,
		EntityType:   entityTransaction,
		SourceID:     sourceID,
		SureID:       created.ID,
		PayloadHash:  hash,
		LastSyncedAt: time.Now().UTC(),
	})
}

// updateTransaction patches the stored Sure transaction. The patch body never
// carries external_id: it is set only on create. State is written only after
// Sure accepts the patch.
func updateTransaction(ctx context.Context, rs *runState, source, sourceID, sureID string, req sure.TransactionRequest, hash string) error {
	if !rs.writeOK() {
		rs.sum.Updated++
		return nil
	}
	patch := req
	patch.ExternalID = ""
	if _, err := rs.deps.Sure.UpdateTransaction(ctx, sureID, patch); err != nil {
		return err
	}
	rs.sum.Updated++
	return rs.deps.Store.UpsertEntity(state.Entity{
		Source:       source,
		EntityType:   entityTransaction,
		SourceID:     sourceID,
		SureID:       sureID,
		PayloadHash:  hash,
		LastSyncedAt: time.Now().UTC(),
	})
}

// syncDeletedTransactions applies case D: a stored, non-deleted transaction
// whose source id is absent from the export is deleted in Sure. A failed list
// read deletes nothing.
func syncDeletedTransactions(ctx context.Context, rs *runState, present map[string]bool) {
	stored, err := rs.deps.Store.ListEntities(sourceActual, entityTransaction, false)
	if err != nil {
		logItemError(entityTransaction, err)
		rs.itemError()
		return
	}
	for _, e := range stored {
		if present[e.SourceID] {
			continue
		}
		if err := deleteTransaction(ctx, rs, sourceActual, e); err != nil {
			logItemError(entityTransaction, err)
			rs.itemError()
		}
	}
}

// deleteTransaction deletes the stored Sure transaction and marks it deleted
// locally. A 404 means Sure already has no such transaction, so it counts as
// done. Any other failure writes no state.
func deleteTransaction(ctx context.Context, rs *runState, source string, e state.Entity) error {
	logRemoved(entityTransaction)
	if !rs.writeOK() {
		rs.sum.Deleted++
		return nil
	}
	if err := rs.deps.Sure.DeleteTransaction(ctx, e.SureID); err != nil && !isNotFound(err) {
		return err
	}
	rs.sum.Deleted++
	return rs.deps.Store.MarkDeleted(source, entityTransaction, e.SourceID, time.Now().UTC())
}

// isNotFound reports whether err is a Sure API 404.
func isNotFound(err error) bool {
	var apiErr *sure.APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}
