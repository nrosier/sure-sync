// Package domain holds the canonical, source-agnostic models that readers
// produce and the mapper converts into Sure API payloads. The types are plain
// data: no methods here perform I/O.
package domain

import (
	"github.com/shopspring/decimal"
)

// Nature is the direction of a standard transaction in Sure.
type Nature string

const (
	NatureIncome  Nature = "income"
	NatureExpense Nature = "expense"
)

// TradeType is the kind of investment ledger entry in Sure.
type TradeType string

const (
	TradeBuy        TradeType = "buy"
	TradeSell       TradeType = "sell"
	TradeDividend   TradeType = "dividend"
	TradeInterest   TradeType = "interest"
	TradeFee        TradeType = "fee"
	TradeDeposit    TradeType = "deposit"
	TradeWithdrawal TradeType = "withdrawal"
)

// Account is a source account (Actual Budget or Wealthfolio).
type Account struct {
	Source    string // "actual" | "wealthfolio"
	SourceID  string
	Name      string
	Currency  string // ISO 4217 code, for example "EUR"
	Closed    bool
	OffBudget bool
}

// Category is a source category or category group.
type Category struct {
	Source   string
	SourceID string
	Name     string
	// ParentSourceID is empty for top-level groups.
	ParentSourceID string
	// Hidden marks a category or group hidden in the source budget.
	Hidden bool
}

// Transaction is a standard cash transaction (bank or budget account).
type Transaction struct {
	Source   string // "actual"
	SourceID string

	// AccountSourceID is the Actual account id this transaction came from.
	// The syncer resolves it to a Sure account via account_map.
	AccountSourceID string

	AccountID string // Sure account UUID after mapping

	// Amount is always non-negative; Nature carries the direction.
	Amount   decimal.Decimal
	Nature   Nature
	Currency string

	// Date is a plain calendar date, YYYY-MM-DD in the source's calendar.
	Date string

	Name       string
	Notes      string
	CategoryID string
	TagIDs     []string

	// CategorySourceID is the Actual category id, empty when uncategorized.
	// The syncer resolves it to a Sure category.
	CategorySourceID string

	// TagNames are tag names parsed from notes (#word), as written.
	// The syncer resolves them to Sure tag ids.
	TagNames []string

	// ParentSourceID is the Source (Actual) id of the split parent, set on
	// split children only.
	ParentSourceID string
	IsSplitParent  bool

	// ChildrenExcluded is true on a split parent when one or more of its
	// children were dropped by an exclusion. The signed child sum then cannot
	// be checked against the parent, so the sum check is skipped for it.
	ChildrenExcluded bool

	// TransferPairID is the shared id for both legs of a linked Actual
	// transfer; empty when not a linked pair. The smaller source id is used.
	TransferPairID string
}

// Trade is an investment ledger entry (buy, sell, dividend, interest, fee,
// deposit, withdrawal).
type Trade struct {
	Source   string // "wealthfolio"
	SourceID string

	// AccountSourceID is the Wealthfolio account id this trade came from.
	// The syncer resolves it to a Sure account via account_map.
	AccountSourceID string

	Type      TradeType
	AccountID string // Sure account UUID after mapping

	Qty   decimal.Decimal
	Price decimal.Decimal
	Fee   decimal.Decimal

	// Amount is the gross amount in the account's currency, used by dividend
	// and interest trades.
	Amount decimal.Decimal

	// Notes is free text kept local. It is not sent to Sure, whose trade
	// endpoint returns null for notes.
	Notes string

	Currency string
	// Date is a plain calendar date, YYYY-MM-DD in the source's calendar.
	Date string

	// Ticker is set for listed securities; ManualTicker for unlisted ones.
	Ticker       string
	ManualTicker string

	// TransferAccountID is set for investment-to-bank transfers.
	TransferAccountID string
}
