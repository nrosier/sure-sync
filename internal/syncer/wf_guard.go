package syncer

import (
	"context"
	"sort"
	"strings"

	"sure-sync/internal/sure"
)

// TradeLister lists the trades Sure holds on one account. *sure.Client
// satisfies it. The duplicate-trade guard is active only when the Sure
// collaborator implements it; the production client always does.
type TradeLister interface {
	ListTrades(ctx context.Context, accountID string) ([]sure.Trade, error)
}

var _ TradeLister = (*sure.Client)(nil)

// wfGuard seeds state for trades that Sure already holds, so the stage never
// creates a duplicate. It only reads; it never deletes anything.
type wfGuard struct {
	// avail maps a Sure account id to trade keys and the ids of the Sure
	// trades under each key that no state row accounts for yet.
	avail map[string]map[string][]string
	// blocked holds Sure account ids whose trade list could not be read. The
	// stage skips their trades (fail closed).
	blocked map[string]bool
}

// guardKey identifies a trade by type, date, and ticker, case-insensitively.
func guardKey(typ, date, ticker string) string {
	return strings.ToLower(typ) + "|" + date + "|" + strings.ToLower(ticker)
}

// buildWFGuard lists Sure trades once per mapped account that has a trade to
// process. A Sure trade already recorded in state is not available for seeding.
// A failed list is one item error and blocks the account. It returns nil when
// the Sure collaborator cannot list trades.
func buildWFGuard(ctx context.Context, rs *runState, items []wfItem) *wfGuard {
	lister, ok := rs.deps.Sure.(TradeLister)
	if !ok {
		return nil
	}
	g := &wfGuard{avail: map[string]map[string][]string{}, blocked: map[string]bool{}}

	var accounts []string
	seen := map[string]bool{}
	for _, it := range items {
		if it.trade == nil || !afterStartDate(it.date, rs.deps.StartDate) || rs.wf.unmapped[it.trade.AccountSourceID] {
			continue
		}
		id := rs.wf.resolver.Accounts[it.trade.AccountSourceID]
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		accounts = append(accounts, id)
	}
	if len(accounts) == 0 {
		return g
	}
	sort.Strings(accounts)

	stored, err := rs.deps.Store.ListEntities(sourceWealthfolio, entityTrade, true)
	if err != nil {
		logItemError(entityTrade)
		rs.itemError()
		for _, id := range accounts {
			g.blocked[id] = true
		}
		return g
	}
	known := make(map[string]bool, len(stored))
	for _, e := range stored {
		known[e.SureID] = true
	}

	for _, id := range accounts {
		trades, err := lister.ListTrades(ctx, id)
		if err != nil {
			logItemError(entityTrade)
			rs.itemError()
			g.blocked[id] = true
			continue
		}
		keys := map[string][]string{}
		for _, t := range trades {
			if known[t.ID] {
				continue
			}
			ticker := ""
			if t.Security != nil {
				ticker = t.Security.Ticker
			}
			k := guardKey(t.Type, t.Date, ticker)
			keys[k] = append(keys[k], t.ID)
		}
		g.avail[id] = keys
	}
	return g
}

// isBlocked reports whether the account's trade list could not be read.
func (g *wfGuard) isBlocked(sureAccountID string) bool {
	return g != nil && g.blocked[sureAccountID]
}

// take returns the id of an unclaimed Sure trade that matches req, and claims
// it so one Sure trade seeds at most one Wealthfolio trade.
func (g *wfGuard) take(req sure.TradeRequest) (string, bool) {
	if g == nil {
		return "", false
	}
	keys := g.avail[req.AccountID]
	k := guardKey(req.Type, req.Date, req.Ticker)
	ids := keys[k]
	if len(ids) == 0 {
		return "", false
	}
	keys[k] = ids[1:]
	return ids[0], true
}
