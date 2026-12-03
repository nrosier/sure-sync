// Package sure is the HTTP client for Sure's REST API (v1). This file holds the
// request and response DTOs.
//
// Conventions:
//   - Money (amount, qty, price, fee) is decimal.Decimal. It marshals as a JSON
//     string such as "12.34", never as a float.
//   - Dates are plain YYYY-MM-DD strings.
//   - Request bodies are wrapped by resource name ({"transaction": {...}}).
//     The wrappers are verified on the Sure playground (2026-12-03).
//   - Response shapes beyond the fields listed here are not verified. Fields
//     marked "shape assumed" must be checked against Sure's OpenAPI spec.
package sure

import "github.com/shopspring/decimal"

// Transaction natures accepted by Sure.
const (
	NatureIncome  = "income"
	NatureExpense = "expense"
)

// Trade types accepted by Sure's POST /api/v1/trades.
const (
	TradeBuy        = "buy"
	TradeSell       = "sell"
	TradeDividend   = "dividend"
	TradeInterest   = "interest"
	TradeFee        = "fee"
	TradeDeposit    = "deposit"
	TradeWithdrawal = "withdrawal"
)

// Ref is a nested object reference such as a category's parent.
type Ref struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Account is a Sure account. sure-sync reads accounts but never creates them
// (SPEC §4.1, B2).
type Account struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	AccountType string `json:"account_type"`
	Currency    string `json:"currency"`
}

// Category is a Sure category. Top-level categories have a nil Parent.
type Category struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Parent *Ref   `json:"parent"`
}

// CategoryRequest is the body of POST /api/v1/categories. A nil ParentID is
// sent as null, which creates a top-level category.
type CategoryRequest struct {
	Name     string  `json:"name"`
	ParentID *string `json:"parent_id"`
}

// categoryEnvelope wraps CategoryRequest as {"category": {...}}.
type categoryEnvelope struct {
	Category CategoryRequest `json:"category"`
}

// Tag is a Sure tag.
type Tag struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// TagRequest is the body of POST /api/v1/tags.
type TagRequest struct {
	Name string `json:"name"`
}

// tagEnvelope wraps TagRequest as {"tag": {...}}.
type tagEnvelope struct {
	Tag TagRequest `json:"tag"`
}

// Transaction is a Sure transaction as returned by the API. The Parent field
// is set on split children (shape assumed).
type Transaction struct {
	ID       string          `json:"id"`
	Date     string          `json:"date"`
	Amount   decimal.Decimal `json:"amount"`
	Currency string          `json:"currency"`
	Nature   string          `json:"nature"`
	Name     string          `json:"name"`
	Notes    string          `json:"notes"`
	Category *Ref            `json:"category"`
	Tags     []Ref           `json:"tags"`
	Excluded bool            `json:"excluded"`
	Transfer *Ref            `json:"transfer"`
	Parent   *Ref            `json:"parent"`
}

// TransactionRequest is the body of POST and PATCH /api/v1/transactions.
//
//   - Currency is always sent explicitly; sure-sync never relies on Sure's default.
//   - ExternalID dedupes replayed POSTs within account and source (verified).
//     Callers should set it, because a retried POST is only safe with it.
//   - TransferAccountID is set only for a bank-to-bank pair leg (both legs
//     point at each other). Never set it on a single leg.
type TransactionRequest struct {
	AccountID         string          `json:"account_id"`
	Date              string          `json:"date"`
	Amount            decimal.Decimal `json:"amount"`
	Name              string          `json:"name"`
	Nature            string          `json:"nature"`
	CategoryID        string          `json:"category_id,omitempty"`
	TagIDs            []string        `json:"tag_ids,omitempty"`
	Notes             string          `json:"notes,omitempty"`
	Currency          string          `json:"currency"`
	ExternalID        string          `json:"external_id,omitempty"`
	TransferAccountID string          `json:"transfer_account_id,omitempty"`
}

// transactionEnvelope wraps TransactionRequest as {"transaction": {...}}.
type transactionEnvelope struct {
	Transaction TransactionRequest `json:"transaction"`
}

// SplitLine is one child line of a split transaction. Children must sum exactly
// to the parent amount.
type SplitLine struct {
	Amount     decimal.Decimal `json:"amount"`
	Name       string          `json:"name,omitempty"`
	CategoryID string          `json:"category_id,omitempty"`
	TagIDs     []string        `json:"tag_ids,omitempty"`
}

// splitBody is the body of POST /api/v1/transactions/{id}/split.
type splitBody struct {
	Split splitPayload `json:"split"`
}

type splitPayload struct {
	Splits []SplitLine `json:"splits"`
}

// Trade is a Sure investment trade as returned by the API.
type Trade struct {
	ID       string          `json:"id"`
	Date     string          `json:"date"`
	Type     string          `json:"type"`
	Qty      decimal.Decimal `json:"qty"`
	Price    decimal.Decimal `json:"price"`
	Amount   decimal.Decimal `json:"amount"`
	Fee      decimal.Decimal `json:"fee"`
	Currency string          `json:"currency"`
}

// TradeRequest is the body of POST /api/v1/trades.
//
// Exactly one of SecurityID, Ticker, or ManualTicker must be set. CategoryID
// and Notes do not exist on this request: Sure rejects category IDs on trades,
// and it returns notes as null (SPEC §4.4).
//
// A positive Qty is required. For a sell, use TradeSell with a positive Qty.
type TradeRequest struct {
	AccountID         string          `json:"account_id"`
	Date              string          `json:"date"`
	Type              string          `json:"type"`
	Qty               decimal.Decimal `json:"qty"`
	Price             decimal.Decimal `json:"price"`
	Amount            decimal.Decimal `json:"amount"`
	Fee               decimal.Decimal `json:"fee"`
	Currency          string          `json:"currency"`
	SecurityID        string          `json:"security_id,omitempty"`
	Ticker            string          `json:"ticker,omitempty"`
	ManualTicker      string          `json:"manual_ticker,omitempty"`
	TransferAccountID string          `json:"transfer_account_id,omitempty"`
}

// tradeEnvelope wraps TradeRequest as {"trade": {...}}.
type tradeEnvelope struct {
	Trade TradeRequest `json:"trade"`
}

// Valuation is a Sure account valuation as returned by the API.
type Valuation struct {
	ID     string          `json:"id"`
	Date   string          `json:"date"`
	Amount decimal.Decimal `json:"amount"`
}

// ValuationRequest is the input to CreateValuation. Upsert is sent as the
// top-level "upsert" key, not inside the valuation object, and only when true.
// Valuations have no delete endpoint.
type ValuationRequest struct {
	AccountID string          `json:"account_id"`
	Amount    decimal.Decimal `json:"amount"`
	Date      string          `json:"date"`
	Notes     string          `json:"notes,omitempty"`
	Upsert    bool            `json:"-"`
}

// valuationEnvelope is the body of POST /api/v1/valuations.
type valuationEnvelope struct {
	Valuation valuationPayload `json:"valuation"`
	Upsert    bool             `json:"upsert,omitempty"`
}

type valuationPayload struct {
	AccountID string          `json:"account_id"`
	Amount    decimal.Decimal `json:"amount"`
	Date      string          `json:"date"`
	Notes     string          `json:"notes,omitempty"`
}

// pagination is the page metadata Sure returns with list responses (shape
// assumed: total_pages).
type pagination struct {
	TotalPages int `json:"total_pages"`
}
