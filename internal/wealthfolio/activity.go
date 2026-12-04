package wealthfolio

import (
	"encoding/json"
	"errors"

	"github.com/shopspring/decimal"
)

// Activity is one row of the search_activities result. Money and quantity
// fields are decimal.Decimal; Date is kept exactly as the server sent it.
type Activity struct {
	ID             string           `json:"id"`
	AccountID      *string          `json:"accountId"`
	AccountName    *string          `json:"accountName"`
	ActivityType   *string          `json:"activityType"`
	Amount         *decimal.Decimal `json:"amount"`
	AssetID        *string          `json:"assetId"`
	AssetName      *string          `json:"assetName"`
	Currency       *string          `json:"currency"`
	Date           string           `json:"date"`
	Fee            *decimal.Decimal `json:"fee"`
	FXRate         *decimal.Decimal `json:"fxRate"`
	InstrumentType *string          `json:"instrumentType"`
	IsUserModified *bool            `json:"isUserModified"`
	NeedsReview    *bool            `json:"needsReview"`
	Notes          *string          `json:"notes"`
	Quantity       *decimal.Decimal `json:"quantity"`
	SourceSystem   *string          `json:"sourceSystem"`
	Status         *string          `json:"status"`
	Symbol         *string          `json:"symbol"`
	Tax            *decimal.Decimal `json:"tax"`
	UnitPrice      *decimal.Decimal `json:"unitPrice"`
}

// UnmarshalJSON reads every numeric field as json.Number and converts it with
// decimal.NewFromString, so no value ever passes through float64.
func (a *Activity) UnmarshalJSON(data []byte) error {
	// plain has the same fields but no methods, so decoding it cannot recurse.
	// The shadowing json.Number fields below take precedence over plain's
	// decimal fields because they sit at a shallower depth.
	type plain Activity
	var aux struct {
		plain
		Amount    *json.Number `json:"amount"`
		Fee       *json.Number `json:"fee"`
		FXRate    *json.Number `json:"fxRate"`
		Quantity  *json.Number `json:"quantity"`
		Tax       *json.Number `json:"tax"`
		UnitPrice *json.Number `json:"unitPrice"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*a = Activity(aux.plain)

	var err error
	if a.Amount, err = toDecimal(aux.Amount); err != nil {
		return err
	}
	if a.Fee, err = toDecimal(aux.Fee); err != nil {
		return err
	}
	if a.FXRate, err = toDecimal(aux.FXRate); err != nil {
		return err
	}
	if a.Quantity, err = toDecimal(aux.Quantity); err != nil {
		return err
	}
	if a.Tax, err = toDecimal(aux.Tax); err != nil {
		return err
	}
	if a.UnitPrice, err = toDecimal(aux.UnitPrice); err != nil {
		return err
	}
	return nil
}

// toDecimal converts a JSON number's text to a decimal. A nil input (absent or
// null) stays nil. The error text does not echo the value.
func toDecimal(n *json.Number) (*decimal.Decimal, error) {
	if n == nil {
		return nil, nil
	}
	d, err := decimal.NewFromString(n.String())
	if err != nil {
		return nil, errors.New("wealthfolio: numeric activity field is not a decimal")
	}
	return &d, nil
}
