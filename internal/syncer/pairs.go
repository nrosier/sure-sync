package syncer

import (
	"context"
	"errors"
	"sort"
	"time"

	"sure-sync/internal/domain"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
)

// entityTransferPair is the log label for a bank-to-bank transfer pair.
const entityTransferPair = "transfer_pair"

// pairHashPayload is the structure hashed for a transfer pair. It covers both
// mapped leg requests, so a change to either leg changes the hash.
type pairHashPayload struct {
	LegA sure.TransactionRequest `json:"leg_a"`
	LegB sure.TransactionRequest `json:"leg_b"`
}

// transferPair is one bank-to-bank transfer read from the export. legA is the
// leg whose source id is the pair id (the smaller id).
type transferPair struct {
	id   string
	legA domain.Transaction
	legB domain.Transaction
}

// mappedPair is a transfer pair with both legs mapped to Sure requests. source
// is the sync_pairs source the pair is stored under ("actual" or
// "wealthfolio").
type mappedPair struct {
	source string
	pair   transferPair
	reqA   sure.TransactionRequest
	reqB   sure.TransactionRequest
	accA   string
	accB   string
	hash   string
}

// syncTransferPairs reconciles bank-to-bank transfer pairs against Sure (SPEC
// §4.3, §5). A pair is two legs and is created, updated, and deleted as one
// unit. Only pairs whose legs are both dated after StartDate and both in mapped
// accounts are synced; other pairs are skipped and counted. A stored pair whose
// legs are no longer linked in the export is deleted. Item errors are counted
// with itemError and never stop the run.
func syncTransferPairs(ctx context.Context, rs *runState) error {
	currencies := accountCurrencies(rs.accounts)
	pairs, linked := collectTransferPairs(rs.transactions)

	for _, p := range pairs {
		if !eligiblePair(rs, p) {
			rs.sum.Skipped++
			continue
		}
		if err := syncOnePair(ctx, rs, p, currencies); err != nil {
			logItemError(entityTransferPair, err)
			rs.itemError()
		}
	}

	syncGonePairs(ctx, rs, sourceActual, func(p state.Pair) bool { return linked[p.PairID] >= 2 })
	return nil
}

// collectTransferPairs groups the linked rows by pair id and returns the
// complete pairs (exactly two legs). It also returns the number of linked rows
// per pair id, so a stored pair with fewer than two linked rows is known to be
// gone from the export.
func collectTransferPairs(txs []domain.Transaction) ([]transferPair, map[string]int) {
	groups := make(map[string][]domain.Transaction)
	for _, t := range txs {
		if t.TransferPairID != "" {
			groups[t.TransferPairID] = append(groups[t.TransferPairID], t)
		}
	}
	ids := make([]string, 0, len(groups))
	counts := make(map[string]int, len(groups))
	for id, legs := range groups {
		ids = append(ids, id)
		counts[id] = len(legs)
	}
	sort.Strings(ids)

	var pairs []transferPair
	for _, id := range ids {
		legs := groups[id]
		if len(legs) != 2 {
			continue
		}
		a, b := legs[0], legs[1]
		if b.SourceID < a.SourceID {
			a, b = b, a
		}
		pairs = append(pairs, transferPair{id: id, legA: a, legB: b})
	}
	return pairs, counts
}

// eligiblePair reports whether both legs are dated after StartDate and both
// accounts are mapped. An ineligible pair is never created and never deleted.
func eligiblePair(rs *runState, p transferPair) bool {
	start := rs.deps.StartDate
	if !afterStartDate(p.legA.Date, start) || !afterStartDate(p.legB.Date, start) {
		return false
	}
	return !rs.accountSkipped(p.legA.AccountSourceID) && !rs.accountSkipped(p.legB.AccountSourceID)
}

// syncOnePair applies cases A to D to one pair. A stored pair with an unchanged
// hash and unchanged accounts is skipped. A changed hash with unchanged
// accounts is patched on both legs. A changed account is handled by deleting
// both legs and recreating them, because transfer_account_id cannot be patched.
func syncOnePair(ctx context.Context, rs *runState, p transferPair, currencies map[string]string) error {
	mp, err := mapPair(p, rs.resolver, currencies)
	if err != nil {
		return err
	}
	return reconcilePair(ctx, rs, mp)
}

// reconcilePair applies cases A to C to one mapped pair, keyed by mp.source and
// the pair id in sync_pairs. Both Actual and Wealthfolio pairs use it.
func reconcilePair(ctx context.Context, rs *runState, mp mappedPair) error {
	stored, found, err := rs.deps.Store.GetPair(mp.source, mp.pair.id)
	if err != nil {
		return err
	}

	switch {
	case !found || stored.IsDeleted:
		return createPair(ctx, rs, mp)
	case stored.PayloadHash == mp.hash && stored.AccountA == mp.accA && stored.AccountB == mp.accB:
		return nil
	case stored.AccountA == mp.accA && stored.AccountB == mp.accB:
		return updatePair(ctx, rs, stored, mp)
	default:
		return replacePair(ctx, rs, stored, mp)
	}
}

// mapPair maps both legs. Each leg's transfer_account_id is the Sure account of
// the other leg.
func mapPair(p transferPair, r sure.Resolver, currencies map[string]string) (mappedPair, error) {
	a, b := p.legA, p.legB
	if a.Currency == "" {
		a.Currency = currencies[a.AccountSourceID]
	}
	if b.Currency == "" {
		b.Currency = currencies[b.AccountSourceID]
	}
	reqA, err := sure.MapTransactionWithPeer(a, b.AccountSourceID, r)
	if err != nil {
		return mappedPair{}, err
	}
	reqB, err := sure.MapTransactionWithPeer(b, a.AccountSourceID, r)
	if err != nil {
		return mappedPair{}, err
	}
	hash, err := sure.Hash(pairHashPayload{LegA: reqA, LegB: reqB})
	if err != nil {
		return mappedPair{}, err
	}
	return mappedPair{source: sourceActual, pair: p, reqA: reqA, reqB: reqB, accA: reqA.AccountID, accB: reqB.AccountID, hash: hash}, nil
}

// createPair creates both legs (case A). State is written only after both legs
// exist. The pair counts as one created unit.
func createPair(ctx context.Context, rs *runState, mp mappedPair) error {
	if !rs.writeOK() {
		rs.sum.Created++
		return nil
	}
	idA, idB, err := createPairLegs(ctx, rs, mp)
	if err != nil {
		return err
	}
	if err := rs.deps.Store.UpsertPair(pairState(mp, idA, idB)); err != nil {
		return err
	}
	rs.sum.Created++
	return nil
}

// createPairLegs sends the two create requests. If leg B fails after leg A
// succeeded, leg A is deleted again so no half pair is left behind. A failed
// compensating delete is reported without any Sure id.
func createPairLegs(ctx context.Context, rs *runState, mp mappedPair) (string, string, error) {
	idA, err := createLeg(ctx, rs, mp.reqA)
	if err != nil {
		return "", "", err
	}
	idB, err := createLeg(ctx, rs, mp.reqB)
	if err != nil {
		if derr := rs.deps.Sure.DeleteTransaction(ctx, idA); derr != nil && !isNotFound(derr) {
			return "", "", errors.New("transfer pair: leg b failed and the compensating delete of leg a failed")
		}
		return "", "", err
	}
	return idA, idB, nil
}

// createLeg sends one create request and returns the new Sure id.
func createLeg(ctx context.Context, rs *runState, req sure.TransactionRequest) (string, error) {
	created, err := rs.deps.Sure.CreateTransaction(ctx, req)
	if err != nil {
		return "", err
	}
	if created == nil || created.ID == "" {
		return "", errors.New("sure returned a transaction without an id")
	}
	return created.ID, nil
}

// updatePair patches both legs (case C). The patch body carries neither
// external_id nor transfer_account_id. The pair counts as one update.
func updatePair(ctx context.Context, rs *runState, stored state.Pair, mp mappedPair) error {
	if !rs.writeOK() {
		rs.sum.Updated++
		return nil
	}
	if err := patchLeg(ctx, rs, stored.SureIDA, mp.reqA); err != nil {
		return err
	}
	if err := patchLeg(ctx, rs, stored.SureIDB, mp.reqB); err != nil {
		return err
	}
	if err := rs.deps.Store.UpsertPair(pairState(mp, stored.SureIDA, stored.SureIDB)); err != nil {
		return err
	}
	rs.sum.Updated++
	return nil
}

// patchLeg sends one patch. transfer_account_id and external_id are never sent
// on a patch.
func patchLeg(ctx context.Context, rs *runState, sureID string, req sure.TransactionRequest) error {
	patch := req
	patch.ExternalID = ""
	patch.TransferAccountID = ""
	_, err := rs.deps.Sure.UpdateTransaction(ctx, sureID, patch)
	return err
}

// replacePair deletes both stored legs (case D) and then creates the pair again
// (case A), because an account change cannot be patched. The pair counts as one
// update.
func replacePair(ctx context.Context, rs *runState, stored state.Pair, mp mappedPair) error {
	if !rs.writeOK() {
		rs.sum.Updated++
		return nil
	}
	if err := deletePairLegs(ctx, rs, mp.source, stored, nil); err != nil {
		return err
	}
	idA, idB, err := createPairLegs(ctx, rs, mp)
	if err != nil {
		return err
	}
	if err := rs.deps.Store.UpsertPair(pairState(mp, idA, idB)); err != nil {
		return err
	}
	rs.sum.Updated++
	return nil
}

// syncGonePairs applies case D to each stored pair of the source for which keep
// reports false. For Actual, keep reports whether the pair is still linked in
// the export (two linked rows remain for its id); a pair that is linked but
// ineligible is still in the export and is never deleted here.
func syncGonePairs(ctx context.Context, rs *runState, source string, keep func(state.Pair) bool) {
	stored, err := rs.deps.Store.ListPairs(source, false)
	if err != nil {
		logItemError(entityTransferPair, err)
		rs.itemError()
		return
	}
	var gone []state.Pair
	for _, p := range stored {
		if !keep(p) {
			gone = append(gone, p)
		}
	}
	if len(gone) == 0 {
		return
	}
	// Survivors are decided once, before any delete. A failed read deletes
	// nothing, so a live record is never removed on a guess.
	survivors, err := liveSureIDs(rs)
	if err != nil {
		logItemError(entityTransferPair, err)
		rs.itemError()
		return
	}
	for _, p := range gone {
		if err := removePair(ctx, rs, source, p, survivors); err != nil {
			logItemError(entityTransferPair, err)
			rs.itemError()
		}
	}
}

// liveSureIDs returns the Sure ids that a live standard-row state entry claims
// (sync_entities, entity transaction, not deleted). When a stored pair is
// removed, a leg still inside the sync window is synced by the standard stage,
// which runs first. Sure dedupes that create on external_id to the pair leg's
// record, so the entry holds the pair leg's Sure id. That record must survive.
func liveSureIDs(rs *runState) (map[string]bool, error) {
	out := make(map[string]bool)
	for _, src := range []string{sourceActual, sourceWealthfolio} {
		entities, err := rs.deps.Store.ListEntities(src, entityTransaction, false)
		if err != nil {
			return nil, err
		}
		for _, e := range entities {
			if e.SureID != "" {
				out[e.SureID] = true
			}
		}
	}
	return out, nil
}

// pairSurvivors returns the Sure ids of the stored pair that must not be
// deleted: the ids claimed by a live state entry. They are decided before any
// delete of the pair, so the order of the two deletes cannot matter.
func pairSurvivors(p state.Pair, claimed map[string]bool) map[string]bool {
	keep := make(map[string]bool, 2)
	for _, id := range []string{p.SureIDA, p.SureIDB} {
		if claimed[id] {
			keep[id] = true
		}
	}
	return keep
}

// removePair deletes a stored pair that is gone from the source (case D). A leg
// whose Sure id is claimed by a live standard-row entry is kept, and only the
// other leg is deleted. The pair row is then marked deleted, so the surviving
// record is tracked by its standard-row entry alone.
func removePair(ctx context.Context, rs *runState, source string, p state.Pair, claimed map[string]bool) error {
	logRemoved(entityTransferPair)
	if !rs.writeOK() {
		rs.sum.Deleted++
		return nil
	}
	if err := deletePairLegs(ctx, rs, source, p, pairSurvivors(p, claimed)); err != nil {
		return err
	}
	rs.sum.Deleted++
	return nil
}

// deletePairLegs deletes the stored legs in Sure, except the ids in keep. A 404
// on a leg counts as done. A non-404 failure stops before the state is written,
// so the next run retries. The pair is marked deleted only after every leg that
// is not kept is gone.
func deletePairLegs(ctx context.Context, rs *runState, source string, p state.Pair, keep map[string]bool) error {
	for _, id := range []string{p.SureIDA, p.SureIDB} {
		if keep[id] {
			continue
		}
		if err := rs.deps.Sure.DeleteTransaction(ctx, id); err != nil && !isNotFound(err) {
			return err
		}
	}
	return rs.deps.Store.MarkPairDeleted(source, p.PairID)
}

// pairState builds the sync_pairs row for a mapped pair and its Sure ids.
func pairState(mp mappedPair, sureA, sureB string) state.Pair {
	return state.Pair{
		Source:       mp.source,
		PairID:       mp.pair.id,
		LegASourceID: mp.pair.legA.SourceID,
		LegBSourceID: mp.pair.legB.SourceID,
		SureIDA:      sureA,
		SureIDB:      sureB,
		AccountA:     mp.accA,
		AccountB:     mp.accB,
		PayloadHash:  mp.hash,
		LastSyncedAt: time.Now().UTC(),
	}
}
