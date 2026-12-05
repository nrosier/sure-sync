package syncer

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"sure-sync/internal/domain"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
)

// entitySplit is the entity type for split parents in sync_entities (SPEC §5).
// The source id is the Actual parent id and the stored Sure id is the Sure
// parent id.
const entitySplit = "split"

// entityOrphanSplit is the entity type for a Sure parent whose children could
// not be attached and whose compensating delete also failed. The source id is
// the Actual parent id and the stored Sure id is the orphan parent. The next
// run deletes it before any create.
const entityOrphanSplit = "orphan_split"

// noKeptChildrenMsg is the exact error text sure.MapSplit returns when every
// child of a split parent was excluded. Such a parent is skipped, not failed.
const noKeptChildrenMsg = "split has no kept children"

// errSplitSkipped marks a split parent skipped because all its children were
// excluded. It is never an item error.
var errSplitSkipped = errors.New("split skipped: no kept children")

// splitHashPayload is the structure hashed for a split parent. It covers the
// mapped parent request and every child line, so a change to any child changes
// the hash.
type splitHashPayload struct {
	Parent sure.TransactionRequest `json:"parent"`
	Lines  []sure.SplitLine        `json:"lines"`
}

// splitParent is one Actual split parent with the children the domain layer
// kept for it.
type splitParent struct {
	parent   domain.Transaction
	children []domain.Transaction
}

// syncSplitParents reconciles split parents and their children against Sure
// (SPEC §4.3, §5). The parent is created before its children are attached. Only
// parents inside the sync window (inSyncWindow) are synced, and a stored parent
// outside it is deleted; parents in unmapped accounts are skipped and never
// deleted. A deletion pass follows
// the create and update pass. Item errors are counted with itemError and never
// stop the run.
func syncSplitParents(ctx context.Context, rs *runState) error {
	cleanupOrphanSplits(ctx, rs)

	currencies := accountCurrencies(rs.accounts)
	parents, present := collectSplitParents(rs.transactions)
	// A parent outside the window (for example on StartDate) is counted in the
	// starting valuation, so its synced copy is deleted (case D).
	for _, sp := range parents {
		if !rs.inSyncWindow(sp.parent.Date) {
			delete(present, sp.parent.SourceID)
		}
	}

	noKids := 0
	for _, sp := range parents {
		if !rs.inSyncWindow(sp.parent.Date) {
			continue
		}
		if rs.accountSkipped(sp.parent.AccountSourceID) {
			continue
		}
		err := syncOneSplit(ctx, rs, sp, currencies)
		switch {
		case errors.Is(err, errSplitSkipped):
			rs.sum.Skipped++
			noKids++
		case err != nil:
			logItemError(entitySplit, err)
			rs.itemError()
		}
	}
	if noKids > 0 {
		slog.Info("split parents skipped: all children excluded", "count", noKids)
	}

	syncDeletedSplits(ctx, rs, present)
	return nil
}

// collectSplitParents groups the children under their split parents. It also
// returns the set of every split parent source id in the export, including the
// skipped ones, so that a stored parent still present is never deleted.
func collectSplitParents(txs []domain.Transaction) ([]splitParent, map[string]bool) {
	present := make(map[string]bool)
	index := make(map[string]int)
	var parents []splitParent
	for _, t := range txs {
		if !t.IsSplitParent {
			continue
		}
		present[t.SourceID] = true
		index[t.SourceID] = len(parents)
		parents = append(parents, splitParent{parent: t})
	}
	for _, t := range txs {
		if t.ParentSourceID == "" {
			continue
		}
		if i, ok := index[t.ParentSourceID]; ok {
			parents[i].children = append(parents[i].children, t)
		}
	}
	return parents, present
}

// syncOneSplit applies cases A to C to one split parent. The hash covers the
// mapped parent request and the child lines together.
func syncOneSplit(ctx context.Context, rs *runState, sp splitParent, currencies map[string]string) error {
	parent := sp.parent
	if parent.Currency == "" {
		parent.Currency = currencies[parent.AccountSourceID]
	}
	req, lines, err := sure.MapSplit(parent, sp.children, rs.resolver)
	if err != nil {
		if err.Error() == noKeptChildrenMsg {
			return errSplitSkipped
		}
		return err
	}
	hash, err := sure.Hash(splitHashPayload{Parent: req, Lines: lines})
	if err != nil {
		return err
	}
	stored, found, err := rs.deps.Store.GetEntity(sourceActual, entitySplit, parent.SourceID)
	if err != nil {
		return err
	}

	switch {
	case !found || stored.IsDeleted:
		return createSplit(ctx, rs, parent.SourceID, req, lines, hash)
	case stored.PayloadHash == hash:
		return nil
	default:
		return updateSplit(ctx, rs, parent.SourceID, stored.SureID, req, lines, hash)
	}
}

// createSplit creates the parent transaction first, then attaches the children
// with a split request. State is written only after both calls succeed.
func createSplit(ctx context.Context, rs *runState, sourceID string, req sure.TransactionRequest, lines []sure.SplitLine, hash string) error {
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
	if _, err := rs.deps.Sure.CreateSplit(ctx, created.ID, lines); err != nil {
		// Compensating delete, as for a transfer pair: the parent must not stay
		// in Sure without state. A 404 means it is already gone.
		derr := rs.deps.Sure.DeleteTransaction(ctx, created.ID)
		if derr != nil && !isNotFound(derr) {
			if oerr := recordOrphanSplit(rs, sourceID, created.ID); oerr != nil {
				return errors.New("split children failed, the compensating delete failed, and the orphan record failed")
			}
			return errors.New("split children failed and the compensating delete failed; orphan recorded")
		}
		return err
	}
	rs.sum.Created++
	return rs.deps.Store.UpsertEntity(state.Entity{
		Source:       sourceActual,
		EntityType:   entitySplit,
		SourceID:     sourceID,
		SureID:       created.ID,
		PayloadHash:  hash,
		LastSyncedAt: time.Now().UTC(),
	})
}

// updateSplit patches the stored Sure parent and replaces its children. The
// parent's own fields are patched on every structure change, because the stored
// hash cannot show which part changed. The patch body never carries external_id.
// UpdateSplit replaces all children. State is written only after both calls
// succeed.
func updateSplit(ctx context.Context, rs *runState, sourceID, sureID string, req sure.TransactionRequest, lines []sure.SplitLine, hash string) error {
	if !rs.writeOK() {
		rs.sum.Updated++
		return nil
	}
	patch := req
	patch.ExternalID = ""
	if _, err := rs.deps.Sure.UpdateTransaction(ctx, sureID, patch); err != nil {
		return err
	}
	if _, err := rs.deps.Sure.UpdateSplit(ctx, sureID, lines); err != nil {
		return err
	}
	rs.sum.Updated++
	return rs.deps.Store.UpsertEntity(state.Entity{
		Source:       sourceActual,
		EntityType:   entitySplit,
		SourceID:     sourceID,
		SureID:       sureID,
		PayloadHash:  hash,
		LastSyncedAt: time.Now().UTC(),
	})
}

// syncDeletedSplits applies case D: a stored, non-deleted split parent whose
// source id is absent from the export is deleted in Sure. A failed list read
// deletes nothing.
func syncDeletedSplits(ctx context.Context, rs *runState, present map[string]bool) {
	stored, err := rs.deps.Store.ListEntities(sourceActual, entitySplit, false)
	if err != nil {
		logItemError(entitySplit, err)
		rs.itemError()
		return
	}
	for _, e := range stored {
		if present[e.SourceID] {
			continue
		}
		if err := deleteSplit(ctx, rs, e); err != nil {
			logItemError(entitySplit, err)
			rs.itemError()
		}
	}
}

// deleteSplit removes the children, then the parent, and marks the row deleted
// locally. A 404 on either call means Sure already has no such record, so it
// counts as done. Any other failure writes no state.
func deleteSplit(ctx context.Context, rs *runState, e state.Entity) error {
	logRemoved(entitySplit)
	if !rs.writeOK() {
		rs.sum.Deleted++
		return nil
	}
	if err := rs.deps.Sure.DeleteSplit(ctx, e.SureID); err != nil && !isNotFound(err) {
		return err
	}
	if err := rs.deps.Sure.DeleteTransaction(ctx, e.SureID); err != nil && !isNotFound(err) {
		return err
	}
	rs.sum.Deleted++
	return rs.deps.Store.MarkDeleted(sourceActual, entitySplit, e.SourceID, time.Now().UTC())
}

// recordOrphanSplit stores a Sure parent that could not be removed, so the next
// run deletes it before creating anything.
func recordOrphanSplit(rs *runState, sourceID, sureID string) error {
	return rs.deps.Store.UpsertEntity(state.Entity{
		Source:       sourceActual,
		EntityType:   entityOrphanSplit,
		SourceID:     sourceID,
		SureID:       sureID,
		PayloadHash:  "",
		LastSyncedAt: time.Now().UTC(),
	})
}

// cleanupOrphanSplits deletes the Sure parents left by an earlier failed split
// create. A 404 counts as done. A failed delete keeps the orphan row and counts
// one error. In dry-run each orphan counts as a would-delete and nothing is
// called or written.
func cleanupOrphanSplits(ctx context.Context, rs *runState) {
	orphans, err := rs.deps.Store.ListEntities(sourceActual, entityOrphanSplit, false)
	if err != nil {
		logItemError(entityOrphanSplit, err)
		rs.itemError()
		return
	}
	for _, o := range orphans {
		if !rs.writeOK() {
			rs.sum.Deleted++
			continue
		}
		if err := rs.deps.Sure.DeleteTransaction(ctx, o.SureID); err != nil && !isNotFound(err) {
			logItemError(entityOrphanSplit, err)
			rs.itemError()
			continue
		}
		if err := rs.deps.Store.MarkDeleted(sourceActual, entityOrphanSplit, o.SourceID, time.Now().UTC()); err != nil {
			logItemError(entityOrphanSplit, err)
			rs.itemError()
			continue
		}
		rs.sum.Deleted++
	}
}
