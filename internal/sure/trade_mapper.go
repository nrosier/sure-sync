package sure

import (
	"errors"
	"fmt"

	"sure-sync/internal/domain"
)

// MapTrade maps a Wealthfolio trade to a TradeRequest. It is pure: it makes no
// network calls. The error text names a field or a type, never a value, except
// for an unknown trade type, where the type value is named.
//
// The request never carries category_id, notes, or tag_ids. Symbols go to Sure
// as ticker, and manual_ticker is rejected.
func MapTrade(t domain.Trade, r Resolver) (TradeRequest, error) {
	accountID, ok := r.Accounts[t.AccountSourceID]
	if !ok {
		return TradeRequest{}, errors.New("unresolved account")
	}
	tradeType, err := mapTradeType(t.Type)
	if err != nil {
		return TradeRequest{}, err
	}
	if t.Currency == "" {
		return TradeRequest{}, errors.New("trade currency is empty")
	}
	date, err := formatDate(t.Date)
	if err != nil {
		return TradeRequest{}, err
	}
	if t.ManualTicker != "" {
		return TradeRequest{}, errors.New("trade manual ticker is not supported")
	}

	quantityType := tradeType == TradeBuy || tradeType == TradeSell
	if quantityType && t.Ticker == "" {
		return TradeRequest{}, errors.New("trade ticker is empty")
	}
	if t.Qty.IsNegative() {
		return TradeRequest{}, errors.New("trade qty must not be negative")
	}
	if quantityType && !t.Qty.IsPositive() {
		return TradeRequest{}, errors.New("trade qty must be positive")
	}

	req := TradeRequest{
		AccountID: accountID,
		Date:      date,
		Type:      tradeType,
		Fee:       t.Fee,
		Currency:  t.Currency,
		Ticker:    t.Ticker,
	}
	// Qty is zero for types that carry no quantity. The wire form still encodes
	// the zero value because tradePayload has no omitempty on qty.
	if t.Qty.IsPositive() {
		req.Qty = t.Qty
	}
	if quantityType {
		req.Price = t.Price
	} else {
		req.Amount = t.Amount
	}
	return req, nil
}

// mapTradeType maps a domain trade type to the Sure type string.
func mapTradeType(t domain.TradeType) (string, error) {
	switch t {
	case domain.TradeBuy:
		return TradeBuy, nil
	case domain.TradeSell:
		return TradeSell, nil
	case domain.TradeDividend:
		return TradeDividend, nil
	case domain.TradeInterest:
		return TradeInterest, nil
	case domain.TradeFee:
		return TradeFee, nil
	case domain.TradeDeposit:
		return TradeDeposit, nil
	case domain.TradeWithdrawal:
		return TradeWithdrawal, nil
	}
	return "", fmt.Errorf("unknown trade type %q", string(t))
}
