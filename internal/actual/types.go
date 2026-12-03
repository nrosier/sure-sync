package actual

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Export is the validated content of the JSON file written by
// tools/actual-helper/export.mjs. Amounts are integer cents.
type Export struct {
	Version        int             `json:"version"`
	Status         string          `json:"status"`
	ExportedAt     string          `json:"exportedAt"`
	Accounts       []Account       `json:"accounts"`
	CategoryGroups []CategoryGroup `json:"categoryGroups"`
	Categories     []Category      `json:"categories"`
	Payees         []Payee         `json:"payees"`
	Transactions   []Transaction   `json:"transactions"`
	Preferences    *Preferences    `json:"preferences,omitempty"`
}

// Preferences is the optional budget preferences object from getPreferences.
// It is absent or null in exports written before it was added.
type Preferences struct {
	DefaultCurrencyCode                 string `json:"defaultCurrencyCode,omitempty"`
	NumberFormat                        string `json:"numberFormat,omitempty"`
	CurrencySymbolPosition              string `json:"currencySymbolPosition,omitempty"`
	CurrencySpaceBetweenAmountAndSymbol bool   `json:"currencySpaceBetweenAmountAndSymbol,omitempty"`
	DateFormat                          string `json:"dateFormat,omitempty"`
}

// UnmarshalJSON decodes Preferences. The spacing key is accepted as a JSON
// bool, or as a string "true", "false", "1", or "0" (case-insensitive), since
// the budget reports it as a string. Null or absent leaves it false. Any other
// value is an error that names only the field.
func (p *Preferences) UnmarshalJSON(data []byte) error {
	type plain Preferences
	aux := struct {
		*plain
		Spacing json.RawMessage `json:"currencySpaceBetweenAmountAndSymbol,omitempty"`
	}{plain: (*plain)(p)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	p.CurrencySpaceBetweenAmountAndSymbol = false
	if len(aux.Spacing) == 0 || string(aux.Spacing) == "null" {
		return nil
	}
	const field = "currencySpaceBetweenAmountAndSymbol"
	var b bool
	if err := json.Unmarshal(aux.Spacing, &b); err == nil {
		p.CurrencySpaceBetweenAmountAndSymbol = b
		return nil
	}
	var s string
	if err := json.Unmarshal(aux.Spacing, &s); err != nil {
		return fmt.Errorf("preferences: %s is not a bool or string", field)
	}
	switch strings.ToLower(s) {
	case "true", "1":
		p.CurrencySpaceBetweenAmountAndSymbol = true
	case "false", "0":
		p.CurrencySpaceBetweenAmountAndSymbol = false
	default:
		return fmt.Errorf("preferences: %s has an unrecognised value", field)
	}
	return nil
}

// Account is one Actual Budget account as returned by getAccounts.
type Account struct {
	ID             string  `json:"id"`
	Name           *string `json:"name"`
	OffBudget      *bool   `json:"offbudget"`
	Closed         *bool   `json:"closed"`
	BalanceCurrent *int64  `json:"balance_current"`
	AccountGroupID *string `json:"account_group_id"`
}

// CategoryGroup is one top-level category group as returned by getCategoryGroups.
type CategoryGroup struct {
	ID       string  `json:"id"`
	Name     *string `json:"name"`
	IsIncome *bool   `json:"is_income"`
	Hidden   *bool   `json:"hidden"`
}

// Category is one category as returned by getCategories.
type Category struct {
	ID       string  `json:"id"`
	Name     *string `json:"name"`
	GroupID  *string `json:"group_id"`
	IsIncome *bool   `json:"is_income"`
	Hidden   *bool   `json:"hidden"`
}

// Payee is one payee as returned by getPayees.
type Payee struct {
	ID           string  `json:"id"`
	Name         *string `json:"name"`
	TransferAcct *string `json:"transfer_acct"`
}

// Transaction is one transaction row. Split children are in Subtransactions.
type Transaction struct {
	ID                  string        `json:"id"`
	AccountID           *string       `json:"accountId"`
	Account             *string       `json:"account"`
	Amount              int64         `json:"amount"`
	Category            *string       `json:"category"`
	Date                string        `json:"date"`
	Payee               *string       `json:"payee"`
	Notes               *string       `json:"notes"`
	IsParent            *bool         `json:"is_parent"`
	IsChild             *bool         `json:"is_child"`
	ParentID            *string       `json:"parent_id"`
	Subtransactions     []Transaction `json:"subtransactions"`
	TransferID          *string       `json:"transfer_id"`
	Tombstone           *bool         `json:"tombstone"`
	Cleared             *bool         `json:"cleared"`
	Reconciled          *bool         `json:"reconciled"`
	StartingBalanceFlag *bool         `json:"starting_balance_flag"`
	ImportedID          *string       `json:"imported_id"`
	Error               *string       `json:"error"`
}

// rawExport is the wire form. Amounts are kept as json.Number so that a
// non-integer value can be rejected with the index of its transaction.
type rawExport struct {
	Version        int              `json:"version"`
	Status         string           `json:"status"`
	Stage          string           `json:"stage"`
	ExportedAt     string           `json:"exportedAt"`
	Accounts       []Account        `json:"accounts"`
	CategoryGroups []CategoryGroup  `json:"categoryGroups"`
	Categories     []Category       `json:"categories"`
	Payees         []Payee          `json:"payees"`
	Transactions   []rawTransaction `json:"transactions"`
	Preferences    *Preferences     `json:"preferences,omitempty"`
}

// rawTransaction mirrors Transaction with the amount left as a json.Number.
type rawTransaction struct {
	ID                  string           `json:"id"`
	AccountID           *string          `json:"accountId"`
	Account             *string          `json:"account"`
	Amount              json.Number      `json:"amount"`
	Category            *string          `json:"category"`
	Date                *string          `json:"date"`
	Payee               *string          `json:"payee"`
	Notes               *string          `json:"notes"`
	IsParent            *bool            `json:"is_parent"`
	IsChild             *bool            `json:"is_child"`
	ParentID            *string          `json:"parent_id"`
	Subtransactions     []rawTransaction `json:"subtransactions"`
	TransferID          *string          `json:"transfer_id"`
	Tombstone           *bool            `json:"tombstone"`
	Cleared             *bool            `json:"cleared"`
	Reconciled          *bool            `json:"reconciled"`
	StartingBalanceFlag *bool            `json:"starting_balance_flag"`
	ImportedID          *string          `json:"imported_id"`
	Error               *string          `json:"error"`
}
