package syncer

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/shopspring/decimal"

	"sure-sync/internal/state"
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

// errGuardAmbiguous is the item error for a request that more than one unclaimed
// Sure row matches only by rounding. The account is blocked for the run.
var errGuardAmbiguous = errors.New("sure trade guard: request matches more than one Sure row by rounding; account blocked")

// errTradeNoSize is the item error for a Sure trade row whose size cannot be
// compared: a buy or sell without qty, or another type without amount. The
// account is blocked (fail closed) rather than treating the missing value as 0.
var errTradeNoSize = errors.New("sure trade list: a trade row has no qty or amount; account blocked")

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
	// reserved counts, per bucket key and exact size, the trades still to be
	// processed that may call take. A rounded match never claims a row whose
	// size one of them needs exactly.
	reserved map[string]map[string]int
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
		reserved:    map[string]map[string]int{},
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
	if err == nil {
		var cashRows []state.Entity
		cashRows, err = rs.deps.Store.ListEntities(sourceWealthfolio, entityCashTrade, true)
		stored = append(stored, cashRows...)
	}
	if err != nil {
		logItemError(entityTrade, err)
		rs.itemError()
		for _, id := range accounts {
			g.blocked[id] = true
		}
		return g
	}
	known := make(map[string]bool, len(stored))
	live := make(map[string]bool, len(stored))
	for _, e := range stored {
		known[e.SureID] = true
		if !e.IsDeleted {
			live[e.SourceID] = true
		}
	}
	// Reserve the exact size of every trade that may reach take this run (no
	// live state row). A trade that fails to map simply reserves nothing.
	var pending []sure.TradeRequest
	for _, it := range items {
		if it.trade == nil || live[it.trade.SourceID] || !afterStartDate(it.date, rs.deps.StartDate) || rs.wf.unmapped[it.trade.AccountSourceID] {
			continue
		}
		if req, err := sure.MapTrade(*it.trade, rs.wf.resolver); err == nil {
			g.reserve(req)
			pending = append(pending, req)
		}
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
		var listErr error
		for _, t := range trades {
			if known[t.ID] {
				continue
			}
			// The server filters by account, but a row for another account
			// must never be claimed if one slips through.
			if t.AccountID != "" && t.AccountID != id {
				continue
			}
			if !hasSize(t) {
				listErr = errTradeNoSize
				break
			}
			ticker := ""
			if t.Security != nil {
				ticker = t.Security.Ticker
			}
			k := guardKey(t.Type, t.Date, ticker)
			keys[k] = append(keys[k], guardTrade{id: t.ID, qty: t.Qty.Abs(), amount: t.Amount.Abs()})
		}
		if listErr != nil {
			logItemError(entityTrade, listErr)
			rs.itemError()
			g.blocked[id] = true
			continue
		}
		g.avail[id] = keys
	}

	g.buildCash(ctx, rs, cashAccounts, known)
	g.blockAmbiguous(rs, pending)
	return g
}

// blockAmbiguous runs the real assignment (take: exact pass, then the rounded
// pass with its ambiguity rule) over the pending requests, in processing order,
// on a copy of the guard. If any request is ambiguous, its account is blocked
// on the real guard before any create, with one item error per blocked scope.
// Because the real run applies the same rules in the same order to the same
// candidates, the two cannot disagree: an account that passes here never
// reaches an ambiguity in take. The simulation can still block an account that
// a different claim order would have resolved (over-blocking), never one
// that would have been matched wrongly. To clear a block, fix the duplicate or
// rename one of the rounded Sure rows, then re-run.
func (g *wfGuard) blockAmbiguous(rs *runState, pending []sure.TradeRequest) {
	sim := g.clone()
	for _, req := range pending {
		if sim.isBlocked(req.AccountID, req.Type) {
			continue
		}
		if _, _, err := sim.take(req); err == nil {
			continue
		}
		// sim.take blocked the scope on the copy; mirror it on the real guard.
		if isCashTrade(req.Type) {
			g.blockedCash[req.AccountID] = true
		} else {
			g.blocked[req.AccountID] = true
		}
		logItemError(tradeEntity(req.Type), ambiguousErr(req))
		rs.itemError()
	}
}

// clone deep-copies the parts of the guard that take reads and writes.
func (g *wfGuard) clone() *wfGuard {
	c := &wfGuard{
		avail:       copyBuckets(g.avail),
		cash:        copyBuckets(g.cash),
		blocked:     map[string]bool{},
		blockedCash: map[string]bool{},
		reserved:    map[string]map[string]int{},
	}
	for k, v := range g.blocked {
		c.blocked[k] = v
	}
	for k, v := range g.blockedCash {
		c.blockedCash[k] = v
	}
	for k, m := range g.reserved {
		c.reserved[k] = map[string]int{}
		for s, n := range m {
			c.reserved[k][s] = n
		}
	}
	return c
}

func copyBuckets(in map[string]map[string][]guardTrade) map[string]map[string][]guardTrade {
	out := make(map[string]map[string][]guardTrade, len(in))
	for acct, keys := range in {
		out[acct] = make(map[string][]guardTrade, len(keys))
		for k, rows := range keys {
			out[acct][k] = append([]guardTrade(nil), rows...)
		}
	}
	return out
}

// ambiguousErr names the request by its key fields only.
func ambiguousErr(req sure.TradeRequest) error {
	return fmt.Errorf("%w: type=%s date=%s ticker=%s", errGuardAmbiguous, req.Type, req.Date, req.Ticker)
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
// Trades match on account, type, date, ticker, and size: qty for buy and sell,
// amount for the other types. Deposits and withdrawals match a Sure transaction
// on account, type, date, and amount. Sizes are magnitudes only, never a
// direction.
//
// Matching runs in two passes. First an exact match (decimal Equal) across all
// candidates. Only if none is found, a rounded match, where the request is
// rounded to the places Sure returned (Sure may display fewer places). The
// rounded pass never takes a row whose size exactly equals a pending request
// under the same key (see reserve), so a rounded claim cannot steal a row
// another trade needs exactly. Zero is never rounded: a zero row matches only a
// zero request, and a zero request only a zero row. There is no fallback to a
// different size: a wrong claim would record the wrong Sure id and create the
// other trade twice.
func (g *wfGuard) take(req sure.TradeRequest) (string, bool, error) {
	if g == nil {
		return "", false, nil
	}
	keys, k, rk := g.bucket(req)
	want := requestSize(req)
	g.release(rk, want)
	cands := keys[k]
	pick := -1
	for i, c := range cands {
		if c.size(req.Type).Equal(want) {
			pick = i
			break
		}
	}
	if pick < 0 {
		matches := 0
		for i, c := range cands {
			got := c.size(req.Type)
			if roundedMatch(want, got) && !g.isReserved(rk, got) {
				if matches == 0 {
					pick = i
				}
				matches++
			}
		}
		if matches > 1 {
			// More than one row rounds to the request: picking one would depend
			// on the reply order and could orphan the right row. Block the
			// account for the rest of this run (fail closed).
			if isCashTrade(req.Type) {
				g.blockedCash[req.AccountID] = true
			} else {
				g.blocked[req.AccountID] = true
			}
			return "", false, ambiguousErr(req)
		}
	}
	if pick < 0 {
		return "", false, nil
	}
	id := cands[pick].id
	keys[k] = append(cands[:pick:pick], cands[pick+1:]...)
	return id, true, nil
}

// bucket returns the per-account candidate map, the key into it, and the
// reservation key, which also carries the account so counts never mix
// accounts.
func (g *wfGuard) bucket(req sure.TradeRequest) (map[string][]guardTrade, string, string) {
	if isCashTrade(req.Type) {
		k := cashKey(req.Type, req.Date)
		return g.cash[req.AccountID], k, req.AccountID + "|" + k
	}
	k := guardKey(req.Type, req.Date, req.Ticker)
	return g.avail[req.AccountID], k, req.AccountID + "|" + k
}

// sizeKey is the reservation map key for a size. decimal's String trims
// trailing zeros, so 2.0 and 2 share one key; isReserved compares with Equal.
func sizeKey(d decimal.Decimal) string {
	return d.Abs().String()
}

// reserve records the exact size of a request that will be processed later.
func (g *wfGuard) reserve(req sure.TradeRequest) {
	_, _, rk := g.bucket(req)
	if g.reserved[rk] == nil {
		g.reserved[rk] = map[string]int{}
	}
	g.reserved[rk][sizeKey(requestSize(req))]++
}

// release removes one reservation for size under rk, when one exists.
func (g *wfGuard) release(rk string, size decimal.Decimal) {
	if n := g.reserved[rk][sizeKey(size)]; n > 0 {
		g.reserved[rk][sizeKey(size)] = n - 1
	}
}

// isReserved reports whether a pending request needs a row of exactly size.
func (g *wfGuard) isReserved(rk string, size decimal.Decimal) bool {
	for s, n := range g.reserved[rk] {
		if n > 0 && decimal.RequireFromString(s).Equal(size) {
			return true
		}
	}
	return false
}

// requestSize is the magnitude the request is matched on.
func requestSize(req sure.TradeRequest) decimal.Decimal {
	if req.Type == sure.TradeBuy || req.Type == sure.TradeSell {
		return req.Qty.Abs()
	}
	return req.Amount.Abs()
}

// size is the magnitude of the candidate for a request of type typ.
func (c guardTrade) size(typ string) decimal.Decimal {
	if typ == sure.TradeBuy || typ == sure.TradeSell {
		return c.qty
	}
	return c.amount
}

// roundedMatch reports whether want, rounded to the places of got, equals got.
// Zero on either side never matches by rounding.
func roundedMatch(want, got decimal.Decimal) bool {
	if want.IsZero() || got.IsZero() {
		return false
	}
	return want.Round(-got.Exponent()).Equal(got)
}

// hasSize reports whether a Sure trade row carries the size the guard matches
// on: qty for buy and sell, amount for the other types.
func hasSize(t sure.Trade) bool {
	if t.Type == sure.TradeBuy || t.Type == sure.TradeSell {
		return t.QtySet
	}
	return t.AmountSet
}
