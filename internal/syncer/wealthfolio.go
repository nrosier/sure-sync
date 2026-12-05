package syncer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"sure-sync/internal/domain"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
	"sure-sync/internal/wealthfolio"
)

// sourceWealthfolio is the source name stored on Wealthfolio-derived
// sync_entities and sync_pairs rows.
const sourceWealthfolio = "wealthfolio"

// entityTrade is the entity type for Wealthfolio trades in sync_entities. The
// source id is the Wealthfolio activity id.
const entityTrade = "trade"

// entityCashTrade is the entity type for Wealthfolio deposits and withdrawals.
// Sure stores them as transactions, so their Sure id is a transaction id and
// they are deleted through DELETE /api/v1/transactions/{id}, never /trades.
const entityCashTrade = "cash_trade"

// tradeEntity returns the sync_entities type for a Sure trade type.
func tradeEntity(sureType string) string {
	if isCashTrade(sureType) {
		return entityCashTrade
	}
	return entityTrade
}

// defaultInvestmentTaxCategory is used when Deps.InvestmentTaxCategory is empty
// (WF-D3).
const defaultInvestmentTaxCategory = "Investment Taxes"

// taxCategoryKey is the resolver key for the Investment Taxes category. It is
// never sent to Sure.
const taxCategoryKey = "wealthfolio:investment-taxes"

// wfExternalIDPrefix marks external_id values as coming from Wealthfolio.
const wfExternalIDPrefix = "wealthfolio:"

// wfPeerPrefix namespaces Wealthfolio account ids in the pair resolver, so a
// Wealthfolio account id can never collide with an Actual account id.
const wfPeerPrefix = "wf:"

// wfState holds the Wealthfolio rows read, mapped, and matched before the
// stages run. The zero value means the Wealthfolio stage is disabled.
type wfState struct {
	enabled bool
	rows    []wealthfolio.Activity
	mapped  wealthfolio.Mapped

	// resolver maps Wealthfolio account ids to Sure account ids, and the tax
	// category key to the Sure category id once it is resolved.
	resolver sure.Resolver
	// unmapped holds Wealthfolio account ids with no WFAccountMap entry.
	unmapped map[string]bool
	// keepIDs holds activity ids that must never be deleted this run: every
	// row of an unmapped account, whatever its status.
	keepIDs map[string]bool

	// guard is the duplicate-trade guard built at the start of the trade pass.
	// It is nil when Sure cannot list trades.
	guard *wfGuard

	// pairs are the matched transfers whose legs are both eligible to sync.
	pairs []transferPair
	// matchedIDs holds the Wealthfolio activity id of every pass-1 matched
	// transfer, eligible or not. A stored pair whose id is here is not gone.
	matchedIDs map[string]bool
	// keepLegs maps the Wealthfolio id of a pass-2 match to the Actual row it
	// matched. A stored pair is kept on it only when the pair's stored bank leg
	// (LegBSourceID) is that same row.
	keepLegs map[string]string
	// matchedActual holds the Actual source ids carried by an eligible matched
	// pair. The standard transactions stage skips them.
	matchedActual map[string]bool

	// Investment Taxes category, resolved or created at most once per run.
	taxTried bool
	taxID    string
	taxErr   error
}

// prepareWealthfolio maps the Wealthfolio rows, resolves the Wealthfolio
// accounts, and matches transfers to their Actual bank side (W3, WF-D1). It runs
// after resolveAccounts and before the stages. A mapping error, or a mapped
// account missing from Sure, is fatal.
func prepareWealthfolio(rs *runState) error {
	if !rs.wf.enabled {
		return nil
	}
	mapped, err := wealthfolio.MapActivities(rs.wf.rows)
	if err != nil {
		return err
	}
	rs.wf.mapped = mapped
	// Rows that are not POSTED are counted and never synced (WF-D5).
	rs.sum.Skipped += mapped.Skipped

	if err := resolveWFAccounts(rs); err != nil {
		return err
	}
	return matchWFTransfers(rs)
}

// resolveWFAccounts fills the Wealthfolio resolver from WFAccountMap. Each
// unmapped account is counted once as skipped.
func resolveWFAccounts(rs *runState) error {
	known := make(map[string]bool, len(rs.sureAccounts))
	for _, a := range rs.sureAccounts {
		known[a.ID] = true
	}
	rs.wf.resolver = sure.Resolver{
		Accounts:   map[string]string{},
		Categories: map[string]string{},
		Tags:       map[string]string{},
	}
	rs.wf.unmapped = map[string]bool{}
	rs.wf.keepIDs = map[string]bool{}

	seen := map[string]bool{}
	for i, row := range rs.wf.rows {
		acct := ""
		if row.AccountID != nil {
			acct = *row.AccountID
		}
		if rs.wf.unmapped[acct] {
			rs.wf.keepIDs[row.ID] = true
			continue
		}
		if seen[acct] {
			continue
		}
		seen[acct] = true
		sureID, ok := rs.deps.WFAccountMap[acct]
		if !ok || sureID == "" {
			rs.wf.unmapped[acct] = true
			rs.wf.keepIDs[row.ID] = true
			rs.sum.Skipped++
			continue
		}
		if !known[sureID] {
			return fmt.Errorf("mapped wealthfolio account at row %d is not in the sure account list", i)
		}
		rs.wf.resolver.Accounts[acct] = sureID
	}
	return nil
}

// matchWFTransfers pairs each Wealthfolio transfer with its Actual bank side.
// Only standard Actual rows are candidates. Matching runs in two passes:
//
//   - Pass 1: only transfers whose own date is inside the sync window
//     (inSyncWindow) take part, and they are offered only Actual rows inside
//     the window. An in-window row is never taken by a transfer that cannot
//     sync, and always wins over a row outside the window (for example one on
//     StartDate by default, which the starting valuation counts). Pass 1 is the
//     only pass that creates or updates a pair.
//   - Pass 2: every transfer left unmatched (including all transfers outside
//     the window) is offered the Actual rows pass 1 did not take, from the
//     mapped set (on or after the history start, inclusive: mappedExport). A
//     pass-2 match only records which Actual row it matched (keepLegs). It
//     keeps a stored pair only when that pair's stored bank leg is this same
//     row (syncWFPairs), as when a pair's Actual leg is re-dated onto
//     StartDate. It never creates or updates a pair. When it keeps a stored
//     pair it claims that Actual row (matchedActual), so the standard stage
//     does not also post it as a plain row; otherwise the standard stage
//     handles the row.
//
// A pass-1 match is synced only when both legs are inside the sync window and
// both accounts are mapped; otherwise it is counted as skipped and its Actual
// row stays with the standard stage. An unmatched transfer is counted as
// skipped and never synced.
func matchWFTransfers(rs *runState) error {
	rs.wf.matchedIDs = map[string]bool{}
	rs.wf.keepLegs = map[string]string{}
	rs.wf.matchedActual = map[string]bool{}
	if len(rs.wf.mapped.Transfers) == 0 {
		return nil
	}
	var inWindow, outside []domain.Transaction
	for _, t := range rs.transactions {
		if !isStandardTransaction(t) {
			continue
		}
		if rs.inSyncWindow(t.Date) {
			inWindow = append(inWindow, t)
		} else {
			outside = append(outside, t)
		}
	}
	var pass1, rest []domain.Transaction
	for _, w := range rs.wf.mapped.Transfers {
		if rs.inSyncWindow(w.Date) {
			pass1 = append(pass1, w)
		} else {
			rest = append(rest, w)
		}
	}
	matches, _, err := wealthfolio.MatchTransfers(pass1, inWindow, rs.deps.WFTransferMap)
	if err != nil {
		return err
	}
	matched := make(map[string]bool, len(matches))
	taken := make(map[string]bool, len(matches))
	for _, m := range matches {
		matched[m.WF.SourceID] = true
		taken[m.Actual.SourceID] = true
	}
	for _, w := range pass1 {
		if !matched[w.SourceID] {
			rest = append(rest, w)
		}
	}
	// Pass 2 sees the in-window rows pass 1 left free and the rows outside
	// the window.
	var remaining []domain.Transaction
	for _, t := range inWindow {
		if !taken[t.SourceID] {
			remaining = append(remaining, t)
		}
	}
	remaining = append(remaining, outside...)
	keepOnly, unmatched, err := wealthfolio.MatchTransfers(rest, remaining, rs.deps.WFTransferMap)
	if err != nil {
		return err
	}
	if unmatched > 0 {
		rs.sum.Skipped += unmatched
		slog.Info("wealthfolio transfers skipped: no matching bank side", "count", unmatched)
	}
	var storedLegs map[string]string
	if len(keepOnly) > 0 {
		if storedLegs, err = storedWFBankLegs(rs); err != nil {
			return err
		}
	}
	for _, m := range keepOnly {
		// Pass 2: may keep a stored pair on this exact bank leg; syncs nothing.
		rs.wf.keepLegs[m.WF.SourceID] = m.Actual.SourceID
		rs.sum.Skipped++
		// A kept pair already carries this bank row as a leg, so the standard
		// stage must not also sync it as a plain row.
		if leg, ok := storedLegs[m.WF.SourceID]; ok && leg == m.Actual.SourceID {
			rs.wf.matchedActual[m.Actual.SourceID] = true
		}
	}

	for _, m := range matches {
		rs.wf.matchedIDs[m.WF.SourceID] = true
		// A NEW pair is created only when both legs are inside the sync window.
		// Pass-1 candidates are inside it already; the Actual-date check is a
		// guard so a StartDate leg can never start a pair. A stored pair whose
		// Actual leg is outside the window survives through pass 2 instead.
		eligible := rs.inSyncWindow(m.WF.Date) && rs.inSyncWindow(m.Actual.Date) &&
			!rs.wf.unmapped[m.WF.AccountSourceID] && !rs.accountSkipped(m.Actual.AccountSourceID)
		if _, ok := rs.resolver.Accounts[m.Actual.AccountSourceID]; !ok {
			eligible = false
		}
		if !eligible {
			rs.sum.Skipped++
			continue
		}
		rs.wf.matchedActual[m.Actual.SourceID] = true
		wfLeg := m.WF
		wfLeg.AccountSourceID = wfPeerPrefix + wfLeg.AccountSourceID
		rs.wf.pairs = append(rs.wf.pairs, transferPair{id: m.WF.SourceID, legA: wfLeg, legB: m.Actual})
	}
	return nil
}

// storedWFBankLegs maps each stored Wealthfolio pair id to the Actual source
// id of its bank leg.
func storedWFBankLegs(rs *runState) (map[string]string, error) {
	stored, err := rs.deps.Store.ListPairs(sourceWealthfolio, false)
	if err != nil {
		return nil, err
	}
	legs := make(map[string]string, len(stored))
	for _, p := range stored {
		legs[p.PairID] = p.LegBSourceID
	}
	return legs, nil
}

// wfItem is one trade or tax expense in processing order.
type wfItem struct {
	date     string
	sourceID string
	trade    *domain.Trade
	tax      *domain.Transaction
}

// syncWealthfolioActivities reconciles Wealthfolio trades, tax expenses, and
// matched transfers against Sure (SPEC §4.4, §5). Trades and tax expenses run
// in (date, SourceID) order with cases A to C, then a deletion pass (case D).
// Rows outside the sync window (inSyncWindow), and rows in unmapped accounts, are skipped
// and never deleted. Item errors are counted with itemError and never stop the
// run.
func syncWealthfolioActivities(ctx context.Context, rs *runState) error {
	if !rs.wf.enabled {
		return nil
	}

	// presentTrades and presentCash are keyed per entity type, so a row that
	// changes between a cash and a non-cash type has its old record deleted.
	presentTrades := make(map[string]bool, len(rs.wf.mapped.Trades))
	presentCash := make(map[string]bool)
	presentTax := make(map[string]bool, len(rs.wf.mapped.TaxTxs))
	for id := range rs.wf.keepIDs {
		presentTrades[id] = true
		presentCash[id] = true
		presentTax[taxKey(id)] = true
	}

	items := make([]wfItem, 0, len(rs.wf.mapped.Trades)+len(rs.wf.mapped.TaxTxs))
	for i := range rs.wf.mapped.Trades {
		t := &rs.wf.mapped.Trades[i]
		if isCashTrade(string(t.Type)) {
			presentCash[t.SourceID] = true
		} else {
			presentTrades[t.SourceID] = true
		}
		items = append(items, wfItem{date: t.Date, sourceID: t.SourceID, trade: t})
	}
	for i := range rs.wf.mapped.TaxTxs {
		t := &rs.wf.mapped.TaxTxs[i]
		presentTax[taxKey(t.SourceID)] = true
		items = append(items, wfItem{date: t.Date, sourceID: t.SourceID, tax: t})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].date != items[j].date {
			return items[i].date < items[j].date
		}
		return items[i].sourceID < items[j].sourceID
	})

	rs.wf.guard = buildWFGuard(ctx, rs, items)

	for _, it := range items {
		if !rs.inSyncWindow(it.date) {
			continue
		}
		if it.trade != nil {
			if rs.wf.unmapped[it.trade.AccountSourceID] {
				continue
			}
			if rs.wf.guard.isBlocked(rs.wf.resolver.Accounts[it.trade.AccountSourceID], string(it.trade.Type)) {
				continue
			}
			if err := syncOneTrade(ctx, rs, *it.trade); err != nil {
				logItemError(tradeEntity(string(it.trade.Type)), err)
				rs.itemError()
			}
			continue
		}
		if rs.wf.unmapped[it.tax.AccountSourceID] {
			continue
		}
		if err := syncOneTax(ctx, rs, *it.tax); err != nil {
			logItemError(entityTransaction, err)
			rs.itemError()
		}
	}

	syncDeletedTrades(ctx, rs, entityTrade, presentTrades)
	syncDeletedTrades(ctx, rs, entityCashTrade, presentCash)
	syncDeletedWFTransactions(ctx, rs, presentTax)
	syncWFPairs(ctx, rs)
	return nil
}

// taxKey is the sync_entities source id for a tax expense: the activity id
// plus ":tax". A dividend or interest tax row already carries the suffix.
func taxKey(sourceID string) string {
	if strings.HasSuffix(sourceID, ":tax") {
		return sourceID
	}
	return sourceID + ":tax"
}

// syncOneTrade applies cases A to C to one trade. A changed trade is deleted
// and created again (WF-D2), because trades cannot be patched.
func syncOneTrade(ctx context.Context, rs *runState, t domain.Trade) error {
	req, err := sure.MapTrade(t, rs.wf.resolver)
	if err != nil {
		return err
	}
	hash, err := sure.Hash(req)
	if err != nil {
		return err
	}
	entity := tradeEntity(req.Type)
	stored, found, err := rs.deps.Store.GetEntity(sourceWealthfolio, entity, t.SourceID)
	if err != nil {
		return err
	}
	switch {
	case !found || stored.IsDeleted:
		// Duplicate-trade guard: Sure already holds this trade, so record it
		// instead of creating it again.
		id, ok, err := rs.wf.guard.take(req)
		if err != nil {
			return err
		}
		if ok {
			rs.sum.Skipped++
			if !rs.writeOK() {
				return nil
			}
			return rs.deps.Store.UpsertEntity(state.Entity{
				Source:       sourceWealthfolio,
				EntityType:   entity,
				SourceID:     t.SourceID,
				SureID:       id,
				PayloadHash:  hash,
				LastSyncedAt: time.Now().UTC(),
			})
		}
		return createTrade(ctx, rs, t.SourceID, req, hash, false)
	case stored.PayloadHash == hash:
		return nil
	default:
		if rs.writeOK() {
			if err := removeSureTrade(ctx, rs, entity, stored.SureID); err != nil && !isNotFound(err) {
				return err
			}
		}
		// If the create below fails, the stored row still names the deleted
		// trade. The next run deletes it again (404 counts as done) and retries.
		return createTrade(ctx, rs, t.SourceID, req, hash, true)
	}
}

// createTrade creates the trade and records its Sure id. It counts one update
// when it recreates a changed trade, else one create. State is written only
// after Sure accepts the request.
func createTrade(ctx context.Context, rs *runState, sourceID string, req sure.TradeRequest, hash string, recreate bool) error {
	count := &rs.sum.Created
	if recreate {
		count = &rs.sum.Updated
	}
	if !rs.writeOK() {
		*count++
		return nil
	}
	created, err := rs.deps.Sure.CreateTrade(ctx, req)
	if err != nil {
		return err
	}
	if created == nil || created.ID == "" {
		return errors.New("sure returned a trade without an id")
	}
	*count++
	return rs.deps.Store.UpsertEntity(state.Entity{
		Source:       sourceWealthfolio,
		EntityType:   tradeEntity(req.Type),
		SourceID:     sourceID,
		SureID:       created.ID,
		PayloadHash:  hash,
		LastSyncedAt: time.Now().UTC(),
	})
}

// syncOneTax applies cases A to C to one tax expense. It carries the
// Investment Taxes category, which is resolved or created on first use.
func syncOneTax(ctx context.Context, rs *runState, t domain.Transaction) error {
	if _, err := taxCategory(ctx, rs); err != nil {
		return err
	}
	key := taxKey(t.SourceID)
	t.CategorySourceID = taxCategoryKey
	req, err := sure.MapTransaction(t, rs.wf.resolver)
	if err != nil {
		return err
	}
	req.ExternalID = wfExternalIDPrefix + key
	hash, err := sure.Hash(req)
	if err != nil {
		return err
	}
	stored, found, err := rs.deps.Store.GetEntity(sourceWealthfolio, entityTransaction, key)
	if err != nil {
		return err
	}
	switch {
	case !found || stored.IsDeleted:
		return createTransaction(ctx, rs, sourceWealthfolio, key, req, hash)
	case stored.PayloadHash == hash:
		return nil
	default:
		return updateTransaction(ctx, rs, sourceWealthfolio, key, stored.SureID, req, hash)
	}
}

// taxCategory returns the Sure id of the Investment Taxes category. It looks
// the name up in Sure's category list and creates the category when it is
// missing (WF-D3). The lookup and the create run at most once per run; a failed
// create is returned for every later tax row too. In dry-run a missing category
// is counted as created and a placeholder id is used.
func taxCategory(ctx context.Context, rs *runState) (string, error) {
	if rs.wf.taxTried {
		return rs.wf.taxID, rs.wf.taxErr
	}
	rs.wf.taxTried = true

	name := rs.deps.InvestmentTaxCategory
	if strings.TrimSpace(name) == "" {
		name = defaultInvestmentTaxCategory
	}
	resolve := rs.deps.CategoryResolver
	if resolve == nil {
		resolve = defaultCategoryResolver
	}

	id, found := resolve(name, rs.sureCategories)
	switch {
	case found:
	case !rs.writeOK():
		rs.sum.Created++
		id = dryRunID(taxCategoryKey)
	default:
		created, err := rs.deps.Sure.CreateCategory(ctx, sure.CategoryRequest{Name: name})
		switch {
		case err != nil:
			rs.wf.taxErr = fmt.Errorf("create investment tax category failed: %w", err)
			return "", rs.wf.taxErr
		case created == nil || created.ID == "":
			rs.wf.taxErr = errors.New("sure returned a category without an id")
			return "", rs.wf.taxErr
		}
		id = created.ID
		rs.sum.Created++
	}
	rs.wf.taxID = id
	rs.wf.resolver.Categories[taxCategoryKey] = id
	return id, nil
}

// defaultCategoryResolver matches a top-level Sure category by name,
// case-insensitively.
func defaultCategoryResolver(name string, list []sure.Category) (string, bool) {
	return findSureCategory(list, sure.CategoryRequest{Name: name}, nil)
}

// syncDeletedTrades applies case D: a stored, live trade whose activity is gone
// from Wealthfolio is deleted in Sure and marked deleted. A 404 counts as done.
// A failed list read deletes nothing.
func syncDeletedTrades(ctx context.Context, rs *runState, entity string, present map[string]bool) {
	stored, err := rs.deps.Store.ListEntities(sourceWealthfolio, entity, false)
	if err != nil {
		logItemError(entity, err)
		rs.itemError()
		return
	}
	for _, e := range stored {
		if present[e.SourceID] {
			continue
		}
		if err := deleteTrade(ctx, rs, e); err != nil {
			logItemError(e.EntityType, err)
			rs.itemError()
		}
	}
}

// deleteTrade deletes one stored trade and marks it deleted locally. Any
// failure other than a 404 writes no state.
func deleteTrade(ctx context.Context, rs *runState, e state.Entity) error {
	logRemoved(e.EntityType)
	if !rs.writeOK() {
		rs.sum.Deleted++
		return nil
	}
	if err := removeSureTrade(ctx, rs, e.EntityType, e.SureID); err != nil && !isNotFound(err) {
		return err
	}
	rs.sum.Deleted++
	return rs.deps.Store.MarkDeleted(sourceWealthfolio, e.EntityType, e.SourceID, time.Now().UTC())
}

// removeSureTrade deletes a stored Sure record through the right endpoint: a
// deposit or withdrawal is a Sure transaction (DELETE /transactions/{id}),
// any other trade is DELETE /trades/{id}.
func removeSureTrade(ctx context.Context, rs *runState, entity, sureID string) error {
	if entity == entityCashTrade {
		return rs.deps.Sure.DeleteTransaction(ctx, sureID)
	}
	return rs.deps.Sure.DeleteTrade(ctx, sureID)
}

// syncDeletedWFTransactions applies case D to stored Wealthfolio tax expenses
// whose source row is gone.
func syncDeletedWFTransactions(ctx context.Context, rs *runState, present map[string]bool) {
	stored, err := rs.deps.Store.ListEntities(sourceWealthfolio, entityTransaction, false)
	if err != nil {
		logItemError(entityTransaction, err)
		rs.itemError()
		return
	}
	for _, e := range stored {
		if present[e.SourceID] {
			continue
		}
		if err := deleteTransaction(ctx, rs, sourceWealthfolio, e); err != nil {
			logItemError(entityTransaction, err)
			rs.itemError()
		}
	}
}

// syncWFPairs syncs each eligible matched transfer as a two-leg pair through
// the pair logic in pairs.go, stored in sync_pairs under source "wealthfolio".
// A stored pair is deleted when its transfer is gone or no longer matched; a
// pair whose transfer is in an unmapped account is never deleted.
func syncWFPairs(ctx context.Context, rs *runState) {
	resolver := wfPairResolver(rs)
	currencies := accountCurrencies(rs.accounts)
	for _, p := range rs.wf.pairs {
		mp, err := mapWFPair(p, resolver, currencies)
		if err == nil {
			err = reconcilePair(ctx, rs, mp)
		}
		if err != nil {
			logItemError(entityTransferPair, err)
			rs.itemError()
		}
	}
	syncGonePairs(ctx, rs, sourceWealthfolio, func(p state.Pair) bool {
		if rs.wf.matchedIDs[p.PairID] || rs.wf.keepIDs[p.PairID] {
			return true
		}
		// A pass-2 match keeps the pair only on the bank leg it already holds.
		leg, ok := rs.wf.keepLegs[p.PairID]
		return ok && leg == p.LegBSourceID
	})
}

// wfPairResolver joins the Actual account resolver with the Wealthfolio
// accounts, the latter under wfPeerPrefix.
func wfPairResolver(rs *runState) sure.Resolver {
	accounts := make(map[string]string, len(rs.resolver.Accounts)+len(rs.wf.resolver.Accounts))
	for k, v := range rs.resolver.Accounts {
		accounts[k] = v
	}
	for k, v := range rs.wf.resolver.Accounts {
		accounts[wfPeerPrefix+k] = v
	}
	return sure.Resolver{Accounts: accounts, Categories: rs.resolver.Categories, Tags: rs.resolver.Tags}
}

// mapWFPair maps a matched pair with mapPair, then gives the Wealthfolio leg a
// Wealthfolio external id and stores the pair under source "wealthfolio".
func mapWFPair(p transferPair, r sure.Resolver, currencies map[string]string) (mappedPair, error) {
	mp, err := mapPair(p, r, currencies)
	if err != nil {
		return mappedPair{}, err
	}
	mp.source = sourceWealthfolio
	mp.reqA.ExternalID = wfExternalIDPrefix + p.id
	// The bank leg gets its own external id, so Sure's POST dedupe cannot hand
	// back an earlier standalone copy of the Actual row.
	mp.reqB.ExternalID = wfExternalIDPrefix + p.id + ":bank"
	hash, err := sure.Hash(pairHashPayload{LegA: mp.reqA, LegB: mp.reqB})
	if err != nil {
		return mappedPair{}, err
	}
	mp.hash = hash
	return mp, nil
}
