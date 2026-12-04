package wealthfolio

import (
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"sure-sync/internal/domain"
)

const testDate = "2026-03-01T00:00:00.000+01:00"

// decLit parses a decimal literal for test rows.
func decLit(t *testing.T, s string) *decimal.Decimal {
	t.Helper()
	d, err := decimal.NewFromString(s)
	if err != nil {
		t.Fatalf("bad decimal literal %q: %v", s, err)
	}
	return &d
}

// strp returns a pointer to s.
func strp(s string) *string { return &s }

// actRow returns a POSTED synthetic activity with the given type. Callers adjust
// the fields they need.
func actRow(typ string) Activity {
	return Activity{
		ID:           "act-1",
		AccountID:    strp("acc-1"),
		ActivityType: strp(typ),
		Currency:     strp("EUR"),
		Date:         testDate,
		Status:       strp("POSTED"),
	}
}

func mustMap(t *testing.T, rows ...Activity) Mapped {
	t.Helper()
	m, err := MapActivities(rows)
	if err != nil {
		t.Fatalf("MapActivities: unexpected error: %v", err)
	}
	return m
}

func TestBuySell(t *testing.T) {
	buy := actRow("BUY")
	buy.Symbol = strp("VWCE")
	buy.Quantity = decLit(t, "10")
	buy.UnitPrice = decLit(t, "100.25")
	buy.Fee = decLit(t, "1.5")

	sell := actRow("SELL")
	sell.ID = "act-2"
	sell.Symbol = strp("VWCE")
	sell.Quantity = decLit(t, "-4")
	sell.UnitPrice = decLit(t, "101")

	m := mustMap(t, buy, sell)
	if len(m.Trades) != 2 {
		t.Fatalf("trades = %d, want 2", len(m.Trades))
	}
	b := m.Trades[0]
	if b.Type != domain.TradeBuy || b.SourceID != "act-1" || b.AccountSourceID != "acc-1" {
		t.Errorf("buy identity wrong: %+v", b)
	}
	if !b.Qty.Equal(decimal.NewFromInt(10)) || !b.Price.Equal(decimal.RequireFromString("100.25")) {
		t.Errorf("buy qty/price wrong: qty=%s price=%s", b.Qty, b.Price)
	}
	if !b.Fee.Equal(decimal.RequireFromString("1.5")) {
		t.Errorf("buy fee = %s, want 1.5", b.Fee)
	}
	if b.Currency != "EUR" || b.Date != "2026-03-01" || b.Ticker != "VWCE" || b.ManualTicker != "" {
		t.Errorf("buy currency/date/ticker wrong: %+v", b)
	}

	s := m.Trades[1]
	if s.Type != domain.TradeSell || !s.Qty.Equal(decimal.NewFromInt(4)) {
		t.Errorf("sell type/qty wrong: type=%s qty=%s", s.Type, s.Qty)
	}
	if len(m.TaxTxs) != 0 || len(m.Transfers) != 0 {
		t.Errorf("buy/sell produced tax or transfers: %+v", m)
	}
}

func TestDividendGross(t *testing.T) {
	r := actRow("DIVIDEND")
	r.Symbol = strp("AAPL")
	r.Amount = decLit(t, "46.36")
	r.Tax = decLit(t, "8.18")

	m := mustMap(t, r)
	if len(m.Trades) != 1 {
		t.Fatalf("trades = %d, want 1", len(m.Trades))
	}
	d := m.Trades[0]
	if d.Type != domain.TradeDividend {
		t.Errorf("type = %s, want dividend", d.Type)
	}
	if !d.Amount.Equal(decimal.RequireFromString("54.54")) {
		t.Errorf("gross amount = %s, want 54.54", d.Amount)
	}
	if d.Ticker != "AAPL" {
		t.Errorf("ticker = %q, want AAPL", d.Ticker)
	}
	if len(m.TaxTxs) != 1 {
		t.Fatalf("tax txs = %d, want 1", len(m.TaxTxs))
	}
	tax := m.TaxTxs[0]
	if tax.SourceID != "act-1:tax" || !tax.Amount.Equal(decimal.RequireFromString("8.18")) {
		t.Errorf("tax tx wrong: sourceID=%s amount=%s", tax.SourceID, tax.Amount)
	}
}

func TestInterestTax(t *testing.T) {
	r := actRow("INTEREST")
	r.Symbol = strp("CASH")
	r.Amount = decLit(t, "20")
	r.Tax = decLit(t, "5")

	m := mustMap(t, r)
	if len(m.Trades) != 1 || m.Trades[0].Type != domain.TradeInterest {
		t.Fatalf("want one interest trade, got %+v", m.Trades)
	}
	if !m.Trades[0].Amount.Equal(decimal.NewFromInt(25)) {
		t.Errorf("interest gross = %s, want 25", m.Trades[0].Amount)
	}
	if len(m.TaxTxs) != 1 {
		t.Fatalf("tax txs = %d, want 1", len(m.TaxTxs))
	}
	tax := m.TaxTxs[0]
	if tax.Nature != domain.NatureExpense || tax.Name != "Withholding tax" ||
		tax.Notes != "Withholding Tax - CASH" || tax.AccountSourceID != "acc-1" {
		t.Errorf("tax tx wrong: %+v", tax)
	}
}

func TestTaxRow(t *testing.T) {
	r := actRow("TAX")
	r.Amount = decLit(t, "-3.20")

	m := mustMap(t, r)
	if len(m.Trades) != 0 {
		t.Fatalf("TAX must not produce trades: %+v", m.Trades)
	}
	if len(m.TaxTxs) != 1 {
		t.Fatalf("tax txs = %d, want 1", len(m.TaxTxs))
	}
	tax := m.TaxTxs[0]
	if tax.SourceID != "act-1" || !tax.Amount.Equal(decimal.RequireFromString("3.2")) {
		t.Errorf("standalone tax wrong: sourceID=%s amount=%s", tax.SourceID, tax.Amount)
	}
	if tax.Nature != domain.NatureExpense || tax.Name != "Withholding tax" || tax.AccountSourceID != "acc-1" {
		t.Errorf("standalone tax fields wrong: %+v", tax)
	}
}

func TestFee(t *testing.T) {
	r := actRow("FEE")
	r.Amount = decLit(t, "-7.5")

	m := mustMap(t, r)
	if len(m.Trades) != 1 {
		t.Fatalf("trades = %d, want 1", len(m.Trades))
	}
	f := m.Trades[0]
	if f.Type != domain.TradeFee || !f.Amount.Equal(decimal.RequireFromString("7.5")) {
		t.Errorf("fee wrong: type=%s amount=%s", f.Type, f.Amount)
	}
	if f.Currency != "EUR" || f.Ticker != "" {
		t.Errorf("fee currency/ticker wrong: %+v", f)
	}
}

func TestDepositWithdrawal(t *testing.T) {
	dep := actRow("DEPOSIT")
	dep.Amount = decLit(t, "500")

	wd := actRow("WITHDRAWAL")
	wd.ID = "act-2"
	wd.Amount = decLit(t, "-120")

	m := mustMap(t, dep, wd)
	if len(m.Trades) != 2 {
		t.Fatalf("trades = %d, want 2", len(m.Trades))
	}
	if m.Trades[0].Type != domain.TradeDeposit || !m.Trades[0].Amount.Equal(decimal.NewFromInt(500)) {
		t.Errorf("deposit wrong: %+v", m.Trades[0])
	}
	if m.Trades[1].Type != domain.TradeWithdrawal || !m.Trades[1].Amount.Equal(decimal.NewFromInt(120)) {
		t.Errorf("withdrawal wrong: %+v", m.Trades[1])
	}
	for _, tr := range m.Trades {
		if tr.Ticker != "" || tr.ManualTicker != "" {
			t.Errorf("deposit/withdrawal must have no ticker: %+v", tr)
		}
	}
}

func TestTransferInOut(t *testing.T) {
	in := actRow("TRANSFER_IN")
	in.Amount = decLit(t, "250")

	out := actRow("TRANSFER_OUT")
	out.ID = "act-2"
	out.Amount = decLit(t, "-250")

	m := mustMap(t, in, out)
	if len(m.Trades) != 0 || len(m.TaxTxs) != 0 {
		t.Fatalf("transfers must not land in Trades or TaxTxs: %+v", m)
	}
	if len(m.Transfers) != 2 {
		t.Fatalf("transfers = %d, want 2", len(m.Transfers))
	}
	ti, to := m.Transfers[0], m.Transfers[1]
	if ti.Nature != domain.NatureIncome || !ti.Amount.Equal(decimal.NewFromInt(250)) || ti.SourceID != "act-1" {
		t.Errorf("transfer in wrong: %+v", ti)
	}
	if to.Nature != domain.NatureExpense || !to.Amount.Equal(decimal.NewFromInt(250)) || to.SourceID != "act-2" {
		t.Errorf("transfer out wrong: %+v", to)
	}
	for _, tx := range m.Transfers {
		if tx.AccountSourceID != "acc-1" || tx.Name != "Wealthfolio transfer" || tx.Currency != "EUR" {
			t.Errorf("transfer leg fields wrong: %+v", tx)
		}
	}
}

func TestNonPostedSkipped(t *testing.T) {
	pending := actRow("BUY")
	pending.Status = strp("PENDING")
	pending.Symbol = strp("VWCE")
	pending.Quantity = decLit(t, "1")
	pending.UnitPrice = decLit(t, "10")

	m := mustMap(t, pending)
	if m.Skipped != 1 {
		t.Errorf("skipped = %d, want 1", m.Skipped)
	}
	if len(m.Trades)+len(m.TaxTxs)+len(m.Transfers) != 0 {
		t.Errorf("non-posted row emitted output: %+v", m)
	}
}

func TestMissingStatus(t *testing.T) {
	r := actRow("DEPOSIT")
	r.Status = nil
	r.Amount = decLit(t, "1")

	if _, err := MapActivities([]Activity{r}); err == nil {
		t.Fatal("want error for missing status")
	}
}

func TestMissingSymbol(t *testing.T) {
	for _, typ := range []string{"BUY", "SELL", "DIVIDEND", "INTEREST"} {
		r := actRow(typ)
		r.Quantity = decLit(t, "1")
		r.UnitPrice = decLit(t, "1")
		r.Amount = decLit(t, "1")

		_, err := MapActivities([]Activity{r})
		if err == nil {
			t.Errorf("%s: want error for missing symbol", typ)
			continue
		}
		if !strings.Contains(err.Error(), typ) || !strings.Contains(err.Error(), "row 0") {
			t.Errorf("%s: error should name row and type: %v", typ, err)
		}
	}
}

func TestMissingCurrency(t *testing.T) {
	r := actRow("DEPOSIT")
	r.Currency = nil
	r.Amount = decLit(t, "1")

	_, err := MapActivities([]Activity{r})
	if err == nil {
		t.Fatal("want error for missing currency")
	}
	if !strings.Contains(err.Error(), "row 0") || !strings.Contains(err.Error(), "DEPOSIT") {
		t.Errorf("error should name row and type: %v", err)
	}
}

func TestUnknownType(t *testing.T) {
	r := actRow("SPLIT_ADJUST")
	r.Amount = decLit(t, "123.45")

	_, err := MapActivities([]Activity{r})
	if err == nil {
		t.Fatal("want error for unknown type")
	}
	msg := err.Error()
	if !strings.Contains(msg, "SPLIT_ADJUST") {
		t.Errorf("error should name the type: %v", err)
	}
	if strings.Contains(msg, "123.45") || strings.Contains(msg, "act-1") || strings.Contains(msg, "acc-1") {
		t.Errorf("error must not echo values or ids: %v", err)
	}
}

func TestDateOffset(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"2026-03-01T00:00:00.000+01:00", "2026-03-01"},
		{"2026-03-01T23:30:00.000-05:00", "2026-03-01"},
		{"2026-12-31T23:59:59.999+14:00", "2026-12-31"},
	}
	for _, tc := range cases {
		r := actRow("DEPOSIT")
		r.Date = tc.in
		r.Amount = decLit(t, "1")
		m := mustMap(t, r)
		if got := m.Trades[0].Date; got != tc.want {
			t.Errorf("date %q: got %q, want %q", tc.in, got, tc.want)
		}
	}

	bad := []string{
		"2026-03-01",
		"2026-03-01T00:00:00+01:00",
		"2026-03-01 00:00:00.000+01:00",
		"2026-03-01T00:00:00.000Z",
		"2026-13-01T00:00:00.000+01:00",
	}
	for _, b := range bad {
		r := actRow("DEPOSIT")
		r.Date = b
		r.Amount = decLit(t, "1")
		if _, err := MapActivities([]Activity{r}); err == nil {
			t.Errorf("date %q: want error", b)
		}
	}
}
