package syncer

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/shopspring/decimal"

	"sure-sync/internal/sure"
)

// TradeLister lists the trades Sure holds on one account. *sure.Client
// satisfies it. The duplicate-trade guard is active only when the Sure
// collaborator implements it; the production client always does.
type TradeLister interface {
	ListTrades(ctx context.Context, accountID string) ([]sure.Trade, error)
}

// TransactionLister lists the transactions Sure holds on one account.
// *sure.Client satisfies it. Sure stores deposit and withdrawal trades as
// transactions, not trades, so the guard reads them through this interface.
type TransactionLister interface {
	ListTransactions(ctx context.Context, accountID string) ([]sure.Transaction, error)
}

var (
	_ TradeLister       = (*sure.Client)(nil)
	_ TransactionLister = (*sure.Client)(nil)
)

// Sure transaction classifications, as returned on GET /api/v1/transactions.
// They are labels of their own and are never derived from the amount sign.
const (
	sureClassIncome  = "income"
	sureClassExpense = "expense"
)

// errNoCashLister is the item error logged when the Sure collaborator cannot
// list transactions, so deposits and withdrawals cannot be checked.
var errNoCashLister = errors.New("sure client cannot list transactions: deposits and withdrawals are not checked")

// guardTrade is one unclaimed Sure trade or cash transaction.
type guardTrade struct {
	id     string
	qty    decimal.Decimal
	amount decimal.Decimal
}

// wfGuard seeds state for trades that Sure already holds, so the stage never
// creates a duplicate. It only reads; it never deletes anything.
type wfGuard struct {
	// avail maps a Sure account id to trade keys and the Sure trades under each
	// key that no state row accounts for yet.
	avail map[string]map[string][]guardTrade
	// cash is avail for deposit and withdrawal trades, which Sure stores as
	// transactions on the investment account.
	cash map[string]map[string][]guardTrade
	// blocked holds Sure account ids whose trade list could not be read. The
	// stage skips their trades (fail closed).
	blocked map[string]bool
	// blockedCash holds Sure account ids whose transaction list could not be
	// read. The stage skips their deposits and withdrawals (fail closed).
	blockedCash map[string]bool
}

// guardKey identifies a trade by type, date, and ticker, case-insensitively.
// Sure's investment_activity_label ("Buy") is lowercased by the decoder and
// again here, so it matches the request type ("buy").
func guardKey(typ, date, ticker string) string {
	return strings.ToLower(typ) + "|" + date + "|" + strings.ToLower(ticker)
}

// cashKey identifies a deposit or withdrawal by type and date.
func cashKey(typ, date string) string {
	return strings.ToLower(typ) + "|" + date
}

// isCashTrade reports whether Sure stores the trade type as a transaction.
func isCashTrade(typ string) bool {
	return typ == sure.TradeDeposit || typ == sure.TradeWithdrawal
}

// buildWFGuard lists Sure trades once per mapped account that has a trade to
// process, and Sure transactions once per mapped account that has a deposit or
// withdrawal. A Sure record already in state is not available for seeding. A
// failed list is one item error and blocks the account. It returns nil when
// the Sure collaborator cannot list trades.
func buildWFGuard(ctx context.Context, rs *runState, items []wfItem) *wfGuard {
	lister, ok := rs.deps.Sure.(TradeLister)
	if !ok {
		return nil
	}
	g := &wfGuard{
		avail:       map[string]map[string][]guardTrade{},
		cash:        map[string]map[string][]guardTrade{},
		blocked:     map[string]bool{},
		blockedCash: map[string]bool{},
	}

	var accounts, cashAccounts []string
	seen, seenCash := map[string]bool{}, map[string]bool{}
	for _, it := range items {
		if it.trade == nil || !afterStartDate(it.date, rs.deps.StartDate) || rs.wf.unmapped[it.trade.AccountSourceID] {
			continue
		}
		id := rs.wf.resolver.Accounts[it.trade.AccountSourceID]
		if id == "" {
			continue
		}
		if !seen[id] {
			seen[id] = true
			accounts = append(accounts, id)
		}
		if isCashTrade(string(it.trade.Type)) && !seenCash[id] {
			seenCash[id] = true
			cashAccounts = append(cashAccounts, id)
		}
	}
	if len(accounts) == 0 {
		return g
	}
	sort.Strings(accounts)
	sort.Strings(cashAccounts)

	stored, err := rs.deps.Store.ListEntities(sourceWealthfolio, entityTrade, true)
	if err != nil {
		logItemError(entityTrade, err)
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
			logItemError(entityTrade, err)
			rs.itemError()
			g.blocked[id] = true
			continue
		}
		keys := map[string][]guardTrade{}
		for _, t := range trades {
			if known[t.ID] {
				continue
			}
			ticker := ""
			if t.Security != nil {
				ticker = t.Security.Ticker
			}
			k := guardKey(t.Type, t.Date, ticker)
			keys[k] = append(keys[k], guardTrade{id: t.ID, qty: t.Qty.Abs(), amount: t.Amount.Abs()})
		}
		g.avail[id] = keys
	}

	g.buildCash(ctx, rs, cashAccounts, known)
	return g
}

// buildCash fills g.cash from Sure's transaction list. Only transactions that
// look like a sure-sync deposit or withdrawal trade are candidates: no
// external_id (every transaction sure-sync creates directly carries one), no
// transfer, not a split child, and an income (deposit) or expense (withdrawal)
// classification.
func (g *wfGuard) buildCash(ctx context.Context, rs *runState, accounts []string, known map[string]bool) {
	if len(accounts) == 0 {
		return
	}
	lister, ok := rs.deps.Sure.(TransactionLister)
	if !ok {
		logItemError(entityTrade, errNoCashLister)
		rs.itemError()
		for _, id := range accounts {
			g.blockedCash[id] = true
		}
		return
	}
	for _, id := range accounts {
		txs, err := lister.ListTransactions(ctx, id)
		if err != nil {
			logItemError(entityTrade, err)
			rs.itemError()
			g.blockedCash[id] = true
			continue
		}
		keys := map[string][]guardTrade{}
		for _, t := range txs {
			if known[t.ID] || t.ExternalID != "" || t.Transfer != nil || t.Parent != nil {
				continue
			}
			if t.Account != nil && t.Account.ID != "" && t.Account.ID != id {
				continue
			}
			var typ string
			switch strings.ToLower(t.Classification) {
			case sureClassIncome:
				typ = sure.TradeDeposit
			case sureClassExpense:
				typ = sure.TradeWithdrawal
			default:
				continue
			}
			k := cashKey(typ, t.Date)
			keys[k] = append(keys[k], guardTrade{id: t.ID, amount: t.Amount.Abs()})
		}
		g.cash[id] = keys
	}
}

// isBlocked reports whether a trade of type typ on the account must be skipped
// because a Sure list it depends on could not be read.
func (g *wfGuard) isBlocked(sureAccountID, typ string) bool {
	if g == nil {
		return false
	}
	return g.blocked[sureAccountID] || (isCashTrade(typ) && g.blockedCash[sureAccountID])
}

// take returns the id of an unclaimed Sure record that matches req, and claims
// it so one Sure record seeds at most one Wealthfolio trade.
//
// Trades match on type, date, ticker, and size: qty for buy and sell, amount
// for the other types. Deposits and withdrawals match a Sure transaction on
// type, date, and amount. Sizes are magnitudes only, never a direction, and are
// compared at the precision Sure returned. There is no fallback to a
// different size: a wrong claim would record the wrong Sure id and create the
// other trade twice.
func (g *wfGuard) take(req sure.TradeRequest) (string, bool) {
	if g == nil {
		return "", false
	}
	var keys map[string][]guardTrade
	var k string
	if isCashTrade(req.Type) {
		keys, k = g.cash[req.AccountID], cashKey(req.Type, req.Date)
	} else {
		keys, k = g.avail[req.AccountID], guardKey(req.Type, req.Date, req.Ticker)
	}
	cands := keys[k]
	for i, c := range cands {
		if sameSize(req, c) {
			keys[k] = append(cands[:i:i], cands[i+1:]...)
			return c.id, true
		}
	}
	return "", false
}

// sameSize compares magnitudes: qty for buy and sell, else amount. The request
// value is rounded to the places Sure returned, so "2.4413" matches a request
// of 2.44134 and "$0.20" matches 0.2. A zero Sure value matches only zero.
func sameSize(req sure.TradeRequest, c guardTrade) bool {
	want, got := req.Amount.Abs(), c.amount
	if req.Type == sure.TradeBuy || req.Type == sure.TradeSell {
		want, got = req.Qty.Abs(), c.qty
	}
	return want.Round(-got.Exponent()).Equal(got)
}
