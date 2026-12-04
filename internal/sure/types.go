// Package sure is the HTTP client for Sure's REST API (v1). This file holds the
// request and response DTOs.
//
// Conventions:
//   - Money (amount, price, fee) is decimal.Decimal in these DTOs. On the wire it
//     is sent as a JSON string with exactly two decimal places ("5.00") through
//     MoneyString. Qty uses QtyString, which keeps the places it needs.
//   - Dates are plain YYYY-MM-DD strings.
//   - Request bodies are wrapped by resource name ({"transaction": {...}}).
//     The wrappers are verified on the Sure playground (2026-12-03).
//   - List envelopes and split responses were checked against Sure's OpenAPI
//     spec (AccountCollection, CategoryCollection, TagCollection, Split).
//   - Response fields not named in that check are still unverified.
package sure

import (
	"encoding/json"
	"strings"

	"github.com/shopspring/decimal"
)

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
// is set on split children (shape assumed). ExternalID and Account are read by
// the deposit and withdrawal guard.
type Transaction struct {
	ID   string `json:"id"`
	Date string `json:"date"`
	// Exact value from amount_decimal; amount is display-rounded and must not be used for comparison (SPEC §5, user decision).
	Amount     decimal.Decimal `json:"-"`
	Currency   string          `json:"currency"`
	Nature     string          `json:"nature"`
	Name       string          `json:"name"`
	Notes      string          `json:"notes"`
	Category   *Ref            `json:"category"`
	Tags       []Ref           `json:"tags"`
	Excluded   bool            `json:"excluded"`
	Transfer   *Ref            `json:"transfer"`
	Parent     *Ref            `json:"parent"`
	ExternalID string          `json:"external_id,omitempty"`
	Account    *Ref            `json:"account,omitempty"`
	// Classification is Sure's own income or expense label. It is a field of
	// its own and is not derived from the amount sign.
	Classification string `json:"classification,omitempty"`
}

// UnmarshalJSON decodes a Transaction and sets Amount from amount_decimal. The
// display amount field is ignored. A response without amount_decimal is an
// error, so the sync never compares against a rounded value. Errors name the
// field, never the value.
func (t *Transaction) UnmarshalJSON(b []byte) error {
	type plain Transaction
	var aux struct {
		plain
		AmountDecimal json.RawMessage `json:"amount_decimal"`
	}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	if !present(aux.AmountDecimal) {
		return &DecodeError{Field: "transaction.amount_decimal", Reason: "is missing"}
	}
	amount, err := decodeDecimalField("transaction.amount_decimal", aux.AmountDecimal)
	if err != nil {
		return err
	}
	*t = Transaction(aux.plain)
	t.Amount = amount
	return nil
}

// MarshalJSON encodes Transaction with its exact Amount as amount_decimal. It
// keeps dry-run synthetic results decodable through UnmarshalJSON.
func (t Transaction) MarshalJSON() ([]byte, error) {
	type plain Transaction
	return json.Marshal(struct {
		plain
		AmountDecimal string `json:"amount_decimal"`
	}{plain(t), t.Amount.String()})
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

// transactionEnvelope wraps transactionPayload as {"transaction": {...}}.
type transactionEnvelope struct {
	Transaction transactionPayload `json:"transaction"`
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
	Splits []splitLinePayload `json:"splits"`
}

// Split is the response of POST and PATCH /api/v1/transactions/{id}/split (Split
// schema, spec line 92). The children are the split's child transactions.
type Split struct {
	TransactionID string        `json:"transaction_id"`
	Children      []Transaction `json:"children"`
}

// Trade is a Sure investment trade as returned by the API. Sure returns money
// as display strings with a currency sign ("$471.34") and qty as a plain
// decimal; UnmarshalJSON parses both. Sure sends no "type" key: the activity is
// in investment_activity_label ("Buy", "Sell", "Dividend", "Interest"), which
// is lowercased into Type so it compares with the request type ("buy"). The
// account is a nested object. Amount keeps the sign Sure returned and must
// never be used to infer a trade direction (SPEC §4.4 item 2).
type Trade struct {
	ID        string          `json:"id"`
	AccountID string          `json:"account_id"`
	Date      string          `json:"date"`
	Type      string          `json:"type"`
	Security  *TradeSecurity  `json:"security"`
	Qty       decimal.Decimal `json:"qty"`
	Price     decimal.Decimal `json:"price"`
	Amount    decimal.Decimal `json:"amount"`
	Fee       decimal.Decimal `json:"fee"`
	Currency  string          `json:"currency"`
	// QtySet and AmountSet report whether the reply carried a non-null qty or
	// amount. An absent or null value decodes to zero, and the guard must not
	// treat that zero as a real size.
	QtySet    bool `json:"-"`
	AmountSet bool `json:"-"`
}

// UnmarshalJSON decodes a Trade. A machine field (qty_decimal, price_decimal,
// amount_decimal, fee_decimal) is used when Sure sends it; otherwise the
// display string is parsed. An absent or null money field decodes to zero and
// its *Set flag stays false. A blank or malformed value is a DecodeError that
// names the field.
func (t *Trade) UnmarshalJSON(b []byte) error {
	var aux struct {
		ID            string          `json:"id"`
		AccountID     string          `json:"account_id"`
		Account       *Ref            `json:"account"`
		Date          string          `json:"date"`
		Type          string          `json:"type"`
		Label         string          `json:"investment_activity_label"`
		Security      *TradeSecurity  `json:"security"`
		Currency      string          `json:"currency"`
		Qty           json.RawMessage `json:"qty"`
		QtyDecimal    json.RawMessage `json:"qty_decimal"`
		Price         json.RawMessage `json:"price"`
		PriceDecimal  json.RawMessage `json:"price_decimal"`
		Amount        json.RawMessage `json:"amount"`
		AmountDecimal json.RawMessage `json:"amount_decimal"`
		Fee           json.RawMessage `json:"fee"`
		FeeDecimal    json.RawMessage `json:"fee_decimal"`
	}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	out := Trade{
		ID: aux.ID, AccountID: aux.AccountID, Date: aux.Date, Security: aux.Security, Currency: aux.Currency,
		Type: strings.ToLower(strings.TrimSpace(aux.Type)),
	}
	if out.AccountID == "" && aux.Account != nil {
		out.AccountID = aux.Account.ID
	}
	if out.Type == "" {
		out.Type = strings.ToLower(strings.TrimSpace(aux.Label))
	}
	fields := []struct {
		dst          *decimal.Decimal
		name         string
		display, dec json.RawMessage
	}{
		{&out.Qty, "qty", aux.Qty, aux.QtyDecimal},
		{&out.Price, "price", aux.Price, aux.PriceDecimal},
		{&out.Amount, "amount", aux.Amount, aux.AmountDecimal},
		{&out.Fee, "fee", aux.Fee, aux.FeeDecimal},
	}
	for _, f := range fields {
		name, raw := "trade."+f.name, f.display
		if present(f.dec) {
			name, raw = "trade."+f.name+"_decimal", f.dec
		}
		d, err := decodeDecimalField(name, raw)
		if err != nil {
			return err
		}
		*f.dst = d
	}
	out.QtySet = present(aux.Qty) || present(aux.QtyDecimal)
	out.AmountSet = present(aux.Amount) || present(aux.AmountDecimal)
	*t = out
	return nil
}

// TradeSecurity is the security a trade refers to. Only the ticker is read.
type TradeSecurity struct {
	Ticker string `json:"ticker"`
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

// tradeEnvelope wraps tradePayload as {"trade": {...}}.
type tradeEnvelope struct {
	Trade tradePayload `json:"trade"`
}

// Valuation is a Sure account valuation as returned by the API. Sure returns
// amount as a display string with a currency sign ("€1,000.00");
// UnmarshalJSON parses it.
type Valuation struct {
	ID string `json:"id"`
	// AccountID comes from the nested account.id (or a top-level account_id).
	// It is empty when Sure sends neither.
	AccountID string          `json:"account_id,omitempty"`
	Date      string          `json:"date"`
	Amount    decimal.Decimal `json:"amount"`
	Notes     string          `json:"notes,omitempty"`
}

// UnmarshalJSON decodes a Valuation. amount_decimal is used when Sure sends
// it; otherwise the display amount is parsed. A blank or malformed value is a
// DecodeError that names the field.
func (v *Valuation) UnmarshalJSON(b []byte) error {
	var aux struct {
		ID            string          `json:"id"`
		AccountID     string          `json:"account_id"`
		Account       *Ref            `json:"account"`
		Date          string          `json:"date"`
		Notes         *string         `json:"notes"`
		Amount        json.RawMessage `json:"amount"`
		AmountDecimal json.RawMessage `json:"amount_decimal"`
	}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	name, raw := "valuation.amount", aux.Amount
	if present(aux.AmountDecimal) {
		name, raw = "valuation.amount_decimal", aux.AmountDecimal
	}
	amount, err := decodeDecimalField(name, raw)
	if err != nil {
		return err
	}
	*v = Valuation{ID: aux.ID, AccountID: aux.AccountID, Date: aux.Date, Amount: amount}
	if v.AccountID == "" && aux.Account != nil {
		v.AccountID = aux.Account.ID
	}
	if aux.Notes != nil {
		v.Notes = *aux.Notes
	}
	return nil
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
	AccountID string      `json:"account_id"`
	Amount    MoneyString `json:"amount"`
	Date      string      `json:"date"`
	Notes     string      `json:"notes,omitempty"`
}

// valuationUpdateEnvelope is the body of PATCH /api/v1/valuations/{id}.
type valuationUpdateEnvelope struct {
	Valuation valuationUpdatePayload `json:"valuation"`
}

// valuationUpdatePayload carries the fields of a valuation update. Amount and
// Date are always sent together, because Sure returns 422 when either is missing.
type valuationUpdatePayload struct {
	Amount MoneyString `json:"amount"`
	Date   string      `json:"date"`
	Notes  string      `json:"notes,omitempty"`
}

// pagination is the page metadata Sure returns with list responses (Pagination
// schema, spec line 139: total_pages).
type pagination struct {
	TotalPages int `json:"total_pages"`
}

// MoneyString encodes a decimal.Decimal as a JSON string with exactly two
// decimal places, via decimal.StringFixed(2). For example 5 is sent as "5.00"
// and 12.3 as "12.30". Go's decimal trims trailing zeros by default, which would
// send "5". Values with more than two places are rounded to two.
type MoneyString decimal.Decimal

// MarshalJSON implements json.Marshaler.
func (m MoneyString) MarshalJSON() ([]byte, error) {
	return json.Marshal(decimal.Decimal(m).StringFixed(2))
}

// QtyString encodes a quantity as a JSON string with the decimal places the value
// needs, and never fewer than two. It never rounds, because the places come from
// the value's exponent. For example 2 is sent as "2.00", 0.5 as "0.50", and 0.123
// as "0.123".
type QtyString decimal.Decimal

// MarshalJSON implements json.Marshaler.
func (q QtyString) MarshalJSON() ([]byte, error) {
	d := decimal.Decimal(q)
	places := -d.Exponent()
	if places < 2 {
		places = 2
	}
	return json.Marshal(d.StringFixed(places))
}

// transactionPayload is the wire form of TransactionRequest. Its fields match
// TransactionRequest, with Amount encoded by MoneyString.
type transactionPayload struct {
	AccountID         string      `json:"account_id"`
	Date              string      `json:"date"`
	Amount            MoneyString `json:"amount"`
	Name              string      `json:"name"`
	Nature            string      `json:"nature"`
	CategoryID        string      `json:"category_id,omitempty"`
	TagIDs            []string    `json:"tag_ids,omitempty"`
	Notes             string      `json:"notes,omitempty"`
	Currency          string      `json:"currency"`
	ExternalID        string      `json:"external_id,omitempty"`
	TransferAccountID string      `json:"transfer_account_id,omitempty"`
}

// tradePayload is the wire form of TradeRequest. Qty uses QtyString, and Price,
// Amount, and Fee use MoneyString.
type tradePayload struct {
	AccountID         string      `json:"account_id"`
	Date              string      `json:"date"`
	Type              string      `json:"type"`
	Qty               QtyString   `json:"qty"`
	Price             MoneyString `json:"price"`
	Amount            MoneyString `json:"amount"`
	Fee               MoneyString `json:"fee"`
	Currency          string      `json:"currency"`
	SecurityID        string      `json:"security_id,omitempty"`
	Ticker            string      `json:"ticker,omitempty"`
	ManualTicker      string      `json:"manual_ticker,omitempty"`
	TransferAccountID string      `json:"transfer_account_id,omitempty"`
}

// splitLinePayload is the wire form of SplitLine, with Amount encoded by
// MoneyString.
type splitLinePayload struct {
	Amount     MoneyString `json:"amount"`
	Name       string      `json:"name,omitempty"`
	CategoryID string      `json:"category_id,omitempty"`
	TagIDs     []string    `json:"tag_ids,omitempty"`
}

func newTransactionPayload(r TransactionRequest) transactionPayload {
	return transactionPayload{
		AccountID: r.AccountID, Date: r.Date, Amount: MoneyString(r.Amount), Name: r.Name,
		Nature: r.Nature, CategoryID: r.CategoryID, TagIDs: r.TagIDs, Notes: r.Notes,
		Currency: r.Currency, ExternalID: r.ExternalID, TransferAccountID: r.TransferAccountID,
	}
}

func newTradePayload(r TradeRequest) tradePayload {
	return tradePayload{
		AccountID: r.AccountID, Date: r.Date, Type: r.Type, Qty: QtyString(r.Qty),
		Price: MoneyString(r.Price), Amount: MoneyString(r.Amount), Fee: MoneyString(r.Fee),
		Currency: r.Currency, SecurityID: r.SecurityID, Ticker: r.Ticker,
		ManualTicker: r.ManualTicker, TransferAccountID: r.TransferAccountID,
	}
}

func newSplitLinePayloads(lines []SplitLine) []splitLinePayload {
	out := make([]splitLinePayload, 0, len(lines))
	for _, l := range lines {
		out = append(out, splitLinePayload{
			Amount: MoneyString(l.Amount), Name: l.Name, CategoryID: l.CategoryID, TagIDs: l.TagIDs,
		})
	}
	return out
}
