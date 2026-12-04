package wealthfolio

import (
	"fmt"
	"regexp"
	"time"

	"github.com/shopspring/decimal"

	"sure-sync/internal/domain"
)

// statusPosted is the only Wealthfolio status that maps. Other statuses are
// counted in Mapped.Skipped and produce nothing (WF-D5).
const statusPosted = "POSTED"

// Mapped is the result of MapActivities, split by the Sure endpoint each
// group is sent to.
type Mapped struct {
	Trades    []domain.Trade
	TaxTxs    []domain.Transaction
	Transfers []domain.Transaction
	// Skipped counts rows whose status is not POSTED.
	Skipped int
}

// dateTimeShape is the Wealthfolio date form: local date and time with
// milliseconds and a numeric offset, for example 2026-03-01T00:00:00.000+01:00.
var dateTimeShape = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}[+-]\d{2}:\d{2}$`)

// MapActivities converts Wealthfolio activity rows into Sure trades, tax
// expense transactions, and transfer legs. Only POSTED rows map. An error
// names the row index and the activity type, never an amount, name, or id.
func MapActivities(rows []Activity) (Mapped, error) {
	var out Mapped
	for i, row := range rows {
		if row.Status == nil {
			return Mapped{}, fmt.Errorf("wealthfolio: row %d: missing status", i)
		}
		if *row.Status != statusPosted {
			out.Skipped++
			continue
		}
		if err := mapRow(&out, i, row); err != nil {
			return Mapped{}, err
		}
	}
	return out, nil
}

// mapRow maps one POSTED row into out.
func mapRow(out *Mapped, i int, row Activity) error {
	if row.ActivityType == nil || *row.ActivityType == "" {
		return fmt.Errorf("wealthfolio: row %d: missing activity type", i)
	}
	typ := *row.ActivityType
	switch typ {
	case "BUY", "SELL", "DIVIDEND", "INTEREST", "FEE", "DEPOSIT", "WITHDRAWAL",
		"TAX", "TRANSFER_IN", "TRANSFER_OUT":
	default:
		return fmt.Errorf("wealthfolio: row %d: unknown activity type %s", i, typ)
	}

	if row.Currency == nil || *row.Currency == "" {
		return rowErr(i, typ, "missing currency")
	}
	date, ok := calendarDate(row.Date)
	if !ok {
		return rowErr(i, typ, "date is not YYYY-MM-DDTHH:MM:SS.mmm+HH:MM")
	}

	id := row.ID
	accountID := ""
	if row.AccountID != nil {
		accountID = *row.AccountID
	}
	currency := *row.Currency
	symbol := ""
	if row.Symbol != nil {
		symbol = *row.Symbol
	}

	switch typ {
	case "BUY", "SELL":
		if symbol == "" {
			return rowErr(i, typ, "missing symbol")
		}
		qty, err := requireDecimal(row.Quantity)
		if err != nil {
			return rowErr(i, typ, "missing quantity")
		}
		qty = qty.Abs()
		price, err := requireDecimal(row.UnitPrice)
		if err != nil {
			return rowErr(i, typ, "missing unit price")
		}
		tt := domain.TradeBuy
		if typ == "SELL" {
			tt = domain.TradeSell
		}
		out.Trades = append(out.Trades, domain.Trade{
			Source:          "wealthfolio",
			SourceID:        id,
			AccountSourceID: accountID,
			Type:            tt,
			Qty:             qty,
			Price:           price,
			Fee:             optionalDecimal(row.Fee),
			Currency:        currency,
			Date:            date,
			Ticker:          symbol,
		})

	case "DIVIDEND", "INTEREST":
		if symbol == "" {
			return rowErr(i, typ, "missing symbol")
		}
		amount, err := requireDecimal(row.Amount)
		if err != nil {
			return rowErr(i, typ, "missing amount")
		}
		tax := optionalDecimal(row.Tax)
		// Gross amount: Wealthfolio reports the net amount (WF-D4).
		tt := domain.TradeDividend
		if typ == "INTEREST" {
			tt = domain.TradeInterest
		}
		out.Trades = append(out.Trades, domain.Trade{
			Source:          "wealthfolio",
			SourceID:        id,
			AccountSourceID: accountID,
			Type:            tt,
			Amount:          amount.Add(tax),
			Currency:        currency,
			Date:            date,
			Ticker:          symbol,
		})
		if tax.IsPositive() {
			out.TaxTxs = append(out.TaxTxs, taxTransaction(id+":tax", accountID, currency, date, tax, symbol))
		}

	case "TAX":
		amount, err := requireDecimal(row.Amount)
		if err != nil {
			return rowErr(i, typ, "missing amount")
		}
		amount = amount.Abs()
		out.TaxTxs = append(out.TaxTxs, taxTransaction(id, accountID, currency, date, amount, symbol))

	case "FEE":
		amount, err := requireDecimal(row.Amount)
		if err != nil {
			return rowErr(i, typ, "missing amount")
		}
		out.Trades = append(out.Trades, domain.Trade{
			Source:          "wealthfolio",
			SourceID:        id,
			AccountSourceID: accountID,
			Type:            domain.TradeFee,
			Amount:          amount.Abs(),
			Currency:        currency,
			Date:            date,
		})

	case "DEPOSIT", "WITHDRAWAL":
		amount, err := requireDecimal(row.Amount)
		if err != nil {
			return rowErr(i, typ, "missing amount")
		}
		tt := domain.TradeDeposit
		if typ == "WITHDRAWAL" {
			tt = domain.TradeWithdrawal
		}
		out.Trades = append(out.Trades, domain.Trade{
			Source:          "wealthfolio",
			SourceID:        id,
			AccountSourceID: accountID,
			Type:            tt,
			Amount:          amount.Abs(),
			Currency:        currency,
			Date:            date,
		})

	case "TRANSFER_IN", "TRANSFER_OUT":
		amount, err := requireDecimal(row.Amount)
		if err != nil {
			return rowErr(i, typ, "missing amount")
		}
		nature := domain.NatureIncome
		if typ == "TRANSFER_OUT" {
			nature = domain.NatureExpense
		}
		// Legs are not paired here; the transfer matcher pairs them later.
		out.Transfers = append(out.Transfers, domain.Transaction{
			Source:          "wealthfolio",
			SourceID:        id,
			AccountSourceID: accountID,
			Amount:          amount.Abs(),
			Nature:          nature,
			Currency:        currency,
			Date:            date,
			Name:            "Wealthfolio transfer",
		})
	}
	return nil
}

// taxTransaction builds a withholding tax expense. Its category is left empty
// so the engine assigns Investment Taxes (WF-D3).
func taxTransaction(sourceID, accountID, currency, date string, amount decimal.Decimal, symbol string) domain.Transaction {
	notes := "Withholding Tax"
	if symbol != "" {
		notes = "Withholding Tax - " + symbol
	}
	return domain.Transaction{
		Source:          "wealthfolio",
		SourceID:        sourceID,
		AccountSourceID: accountID,
		Amount:          amount.Abs(),
		Nature:          domain.NatureExpense,
		Currency:        currency,
		Date:            date,
		Name:            "Withholding tax",
		Notes:           notes,
	}
}

// calendarDate returns the calendar date written in the row's own offset.
// It reports false unless the string has the exact YYYY-MM-DDTHH:MM:SS.mmm+HH:MM
// shape and is a valid time. The returned value is the first 10 characters.
func calendarDate(s string) (string, bool) {
	if !dateTimeShape.MatchString(s) {
		return "", false
	}
	if _, err := time.Parse("2006-01-02T15:04:05.000-07:00", s); err != nil {
		return "", false
	}
	return s[:10], true
}

// requireDecimal returns the value of a required numeric field. A nil value is
// an error.
func requireDecimal(d *decimal.Decimal) (decimal.Decimal, error) {
	if d == nil {
		return decimal.Zero, fmt.Errorf("missing numeric field")
	}
	return *d, nil
}

// optionalDecimal returns the value of an optional numeric field, or zero when
// it is absent.
func optionalDecimal(d *decimal.Decimal) decimal.Decimal {
	if d == nil {
		return decimal.Zero
	}
	return *d
}

// rowErr names the row index and the activity type. It never includes a value.
func rowErr(i int, typ, msg string) error {
	return fmt.Errorf("wealthfolio: row %d (%s): %s", i, typ, msg)
}
