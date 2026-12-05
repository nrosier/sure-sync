package sure

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
)

func TestParseDisplayDecimal(t *testing.T) {
	cases := []struct{ in, want string }{
		{"$123.45", "123.45"},
		{"2.4413", "2.4413"},
		{"$67.89", "67.89"},
		{"-$1.23", "-1.23"},
		{"€1,234.56", "1234.56"},
		{"$0.00", "0"},
		{"-€12,345,678.90", "-12345678.9"},
		{"-2.4413", "-2.4413"},
		{" $5.00 ", "5"},
		{"0.123456789012345678", "0.123456789012345678"},
		{"1,000", "1000"}, // no symbol: a plain number, comma thousands
	}
	for _, c := range cases {
		got, err := parseDisplayDecimal("trade.amount", c.in)
		if err != nil {
			t.Errorf("%q: unexpected error %v", c.in, err)
			continue
		}
		if !got.Equal(decimal.RequireFromString(c.want)) {
			t.Errorf("%q = %s, want exactly %s", c.in, got, c.want)
		}
	}
}

func TestParseDisplayDecimalRejects(t *testing.T) {
	const secret = "9876.54"
	for _, in := range []string{"", "   ", "$", "abc", "$1,00.00", "1.2.3", "--$1", "$$1", "1e5", "$" + secret + "x", "1,0000.00", ",100", "N/A",
		// With a currency symbol, exactly two fraction digits are required, so
		// a dot used as a thousands separator is rejected, never misread.
		"€1.000", "€12.345", "€1.000,00", "$5", "€1,234", "$1.5", "$1.234"} {
		_, err := parseDisplayDecimal("trade.price", in)
		var de *DecodeError
		if !errors.As(err, &de) {
			t.Errorf("%q: err = %v, want DecodeError", in, err)
			continue
		}
		if de.Field != "trade.price" || !strings.Contains(err.Error(), "trade.price") {
			t.Errorf("%q: error %q does not name the field", in, err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("%q: error leaks the value: %q", in, err)
		}
	}
}

// The dot-thousands forms from the review must never parse to a wrong value.
func TestParseDisplayDecimalDotThousandsNeverMisread(t *testing.T) {
	for _, in := range []string{"€1.000", "€12.345", "€1.000,00"} {
		got, err := parseDisplayDecimal("valuation.amount", in)
		if err == nil {
			t.Errorf("%q parsed as %s, want an error", in, got)
		}
	}
}

func TestValuationDecodeAccountID(t *testing.T) {
	var v Valuation
	if err := json.Unmarshal([]byte(`{"id":"v","date":"2026-01-01","amount":"€12.34","account":{"id":"acc-7","name":"x"}}`), &v); err != nil {
		t.Fatal(err)
	}
	if v.AccountID != "acc-7" {
		t.Fatalf("AccountID = %q, want acc-7 from account.id", v.AccountID)
	}
	if err := json.Unmarshal([]byte(`{"id":"v","date":"2026-01-01","amount":"€12.34"}`), &v); err != nil {
		t.Fatal(err)
	}
	if v.AccountID != "" {
		t.Fatalf("AccountID = %q, want empty when absent", v.AccountID)
	}
}

func TestTradeDecodeSizePresence(t *testing.T) {
	var tr Trade
	if err := json.Unmarshal([]byte(`{"id":"t","qty":null,"amount":"$0.00"}`), &tr); err != nil {
		t.Fatal(err)
	}
	if tr.QtySet || !tr.AmountSet {
		t.Fatalf("QtySet=%v AmountSet=%v, want false (null) and true", tr.QtySet, tr.AmountSet)
	}
	if err := json.Unmarshal([]byte(`{"id":"t","qty":"0.0"}`), &tr); err != nil {
		t.Fatal(err)
	}
	if !tr.QtySet || tr.AmountSet {
		t.Fatalf("QtySet=%v AmountSet=%v, want true and false (absent)", tr.QtySet, tr.AmountSet)
	}
}

func TestStrictListsMissingOrNullKeyFailClosed(t *testing.T) {
	for _, body := range []string{`{"data":[]}`, `{"trades":null,"transactions":null,"valuations":null}`} {
		f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
			okJSON(w, 200, body)
		})
		c := newTestClient(t, f.srv.URL, &sleepRecorder{})
		ctx := context.Background()
		if got, err := c.ListTrades(ctx, "acc-1"); err == nil || got != nil {
			t.Errorf("ListTrades(%s) = %v, %v; want nil and an error", body, got, err)
		}
		if got, err := c.ListValuations(ctx, "acc-1"); err == nil || got != nil {
			t.Errorf("ListValuations(%s) = %v, %v; want nil and an error", body, got, err)
		}
		if got, err := c.ListTransactions(ctx, "acc-1"); err == nil || got != nil {
			t.Errorf("ListTransactions(%s) = %v, %v; want nil and an error", body, got, err)
		}
	}
}

// An empty array is a real "no rows" answer and is not an error.
func TestStrictListsEmptyArrayIsEmpty(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `{"trades":[],"valuations":[],"pagination":{"total_pages":1}}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})
	if got, err := c.ListTrades(context.Background(), "acc-1"); err != nil || len(got) != 0 {
		t.Fatalf("ListTrades = %v, %v", got, err)
	}
	if got, err := c.ListValuations(context.Background(), "acc-1"); err != nil || len(got) != 0 {
		t.Fatalf("ListValuations = %v, %v", got, err)
	}
}

// Accounts and categories keep the lenient behaviour.
func TestAccountsMissingKeyStillEmpty(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `{"data":[]}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})
	if got, err := c.Accounts(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("Accounts = %v, %v", got, err)
	}
}

func TestTradeDecodeDisplayStrings(t *testing.T) {
	body := `{"id":"t-1","date":"2026-03-02","amount":"$123.45","currency":"USD","qty":"2.4413",
		"price":"$67.89","investment_activity_label":"Buy","fee":"$0.00","fee_decimal":"0.0",
		"account":{"id":"acc-9","name":"Inv","account_type":"investment"},
		"security":{"id":"sec-1","ticker":"TICK.B","name":"TICK.B"}}`
	var tr Trade
	if err := json.Unmarshal([]byte(body), &tr); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if tr.Type != TradeBuy || tr.AccountID != "acc-9" || tr.Date != "2026-03-02" || tr.Security.Ticker != "TICK.B" {
		t.Fatalf("trade = %+v", tr)
	}
	for name, pair := range map[string][2]decimal.Decimal{
		"qty":    {tr.Qty, decimal.RequireFromString("2.4413")},
		"price":  {tr.Price, decimal.RequireFromString("67.89")},
		"amount": {tr.Amount, decimal.RequireFromString("123.45")},
		"fee":    {tr.Fee, decimal.Zero},
	} {
		if !pair[0].Equal(pair[1]) {
			t.Errorf("%s = %s, want %s", name, pair[0], pair[1])
		}
	}
}

func TestTradeDecodePrefersMachineField(t *testing.T) {
	var tr Trade
	if err := json.Unmarshal([]byte(`{"id":"t","amount":"$1.00","amount_decimal":"1.004","fee":"garbage","fee_decimal":"0.5"}`), &tr); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !tr.Amount.Equal(decimal.RequireFromString("1.004")) || !tr.Fee.Equal(decimal.RequireFromString("0.5")) {
		t.Fatalf("amount=%s fee=%s, want machine values", tr.Amount, tr.Fee)
	}
}

// The sign is kept as Sure returns it; the decoder never flips it. Callers
// must never derive a direction from it (SPEC §4.4 item 2).
func TestTradeDecodeKeepsReturnedSign(t *testing.T) {
	var tr Trade
	if err := json.Unmarshal([]byte(`{"id":"t","amount":"-$1.23","investment_activity_label":"Dividend"}`), &tr); err != nil {
		t.Fatal(err)
	}
	if !tr.Amount.Equal(decimal.RequireFromString("-1.23")) || tr.Type != TradeDividend {
		t.Fatalf("amount=%s type=%s", tr.Amount, tr.Type)
	}
}

func TestTradeDecodeMalformedNamesField(t *testing.T) {
	for field, body := range map[string]string{
		"trade.price":  `{"id":"t","price":"$12,34.00"}`,
		"trade.qty":    `{"id":"t","qty":""}`,
		"trade.amount": `{"id":"t","amount":"USD"}`,
	} {
		var tr Trade
		err := json.Unmarshal([]byte(body), &tr)
		var de *DecodeError
		if !errors.As(err, &de) || de.Field != field {
			t.Errorf("%s: err = %v, want DecodeError for the field", field, err)
		}
	}
}

func TestValuationDecodeDisplayString(t *testing.T) {
	var v Valuation
	if err := json.Unmarshal([]byte(`{"id":"v","date":"2026-01-01","amount":"€1,234.56","notes":"n","kind":"reconciliation"}`), &v); err != nil {
		t.Fatal(err)
	}
	if !v.Amount.Equal(decimal.RequireFromString("1234.56")) || v.Notes != "n" {
		t.Fatalf("valuation = %+v", v)
	}
	err := json.Unmarshal([]byte(`{"id":"v","amount":" "}`), &v)
	var de *DecodeError
	if !errors.As(err, &de) || de.Field != "valuation.amount" {
		t.Fatalf("blank amount err = %v, want DecodeError naming valuation.amount", err)
	}
}

func TestCreateTradeDecodesDisplayReply(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 201, `{"id":"trade-9","date":"2026-03-02","amount":"$123.45","qty":"2.4413","price":"$67.89","fee":"$0.00","investment_activity_label":"Buy"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})
	got, err := c.CreateTrade(context.Background(), TradeRequest{AccountID: "a", Date: "2026-03-02", Type: TradeBuy, Currency: "USD", Ticker: "TICK.B"})
	if err != nil {
		t.Fatalf("CreateTrade: %v", err)
	}
	if got.ID != "trade-9" || !got.Amount.Equal(decimal.RequireFromString("123.45")) {
		t.Fatalf("trade = %+v", got)
	}
}

func TestCreateTradeMalformedReplyNamesField(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 201, `{"id":"trade-9","price":"$9x9"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})
	_, err := c.CreateTrade(context.Background(), TradeRequest{AccountID: "a", Date: "2026-03-02", Type: TradeBuy, Currency: "USD", Ticker: "TICK.B"})
	var de *DecodeError
	if !errors.As(err, &de) || de.Field != "trade.price" {
		t.Fatalf("err = %v, want DecodeError for trade.price", err)
	}
	if strings.Contains(err.Error(), "9x9") {
		t.Fatalf("error leaks the value: %v", err)
	}
	if !strings.Contains(err.Error(), "POST /api/v1/trades") {
		t.Errorf("error lacks method and path: %v", err)
	}
}

func TestCreateAndUpdateValuationDecodeDisplayReply(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `{"id":"val-1","date":"2026-01-01","amount":"-€1,234.56","kind":"reconciliation"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})
	req := ValuationRequest{AccountID: "a", Amount: decimal.RequireFromString("-1234.56"), Date: "2026-01-01"}
	created, err := c.CreateValuation(context.Background(), req)
	if err != nil || created.ID != "val-1" || !created.Amount.Equal(req.Amount) {
		t.Fatalf("CreateValuation = %+v, %v", created, err)
	}
	updated, err := c.UpdateValuation(context.Background(), "val-1", req)
	if err != nil || !updated.Amount.Equal(req.Amount) {
		t.Fatalf("UpdateValuation = %+v, %v", updated, err)
	}
}

const displayTradeRow = `{"id":"%s","date":"2026-03-02","amount":"$123.45","currency":"USD","qty":"2.4413","price":"$67.89",
	"investment_activity_label":"%s","fee":"$0.00","fee_decimal":"0.0","account":{"id":"acc-1"},"security":{"ticker":"TICK.B"}}`

func displayRow(id, label string) string {
	return strings.Replace(strings.Replace(displayTradeRow, "%s", id, 1), "%s", label, 1)
}

func TestListTradesDecodesDisplayStringsAllPages(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		switch r.URL.Query().Get("page") {
		case "1":
			okJSON(w, 200, tradePageBody(2, displayRow("t-1", "Buy")+","+displayRow("t-2", "Dividend")))
		default:
			okJSON(w, 200, tradePageBody(2, displayRow("t-3", "Sell")))
		}
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})
	trades, err := c.ListTrades(context.Background(), "acc-1")
	if err != nil {
		t.Fatalf("ListTrades: %v", err)
	}
	if len(trades) != 3 {
		t.Fatalf("trades = %d, want 3", len(trades))
	}
	wantTypes := []string{TradeBuy, TradeDividend, TradeSell}
	for i, tr := range trades {
		if tr.Type != wantTypes[i] || tr.AccountID != "acc-1" || !tr.Price.Equal(decimal.RequireFromString("67.89")) {
			t.Errorf("trade %d = %+v", i, tr)
		}
	}
}

func TestListTradesMalformedFailsClosed(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		switch r.URL.Query().Get("page") {
		case "1":
			okJSON(w, 200, tradePageBody(2, displayRow("t-1", "Buy")))
		default:
			okJSON(w, 200, tradePageBody(2, `{"id":"t-2","amount":"$4,71.34","investment_activity_label":"Buy"}`))
		}
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})
	trades, err := c.ListTrades(context.Background(), "acc-1")
	if err == nil {
		t.Fatalf("ListTrades returned %d trades and no error, want an error", len(trades))
	}
	if trades != nil {
		t.Errorf("trades = %+v, want nil on error", trades)
	}
	var de *DecodeError
	if !errors.As(err, &de) || de.Field != "trade.amount" {
		t.Errorf("err = %v, want DecodeError for trade.amount", err)
	}
}

func TestListTradesMissingKeyFailsClosed(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `{"data":[]}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})
	if _, err := c.ListTrades(context.Background(), "acc-1"); err == nil {
		t.Fatal("ListTrades with no trades key returned nil error")
	}
}

func TestListTransactionsAndValuationsSendAccountFilter(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		if r.URL.Path == "/api/v1/transactions" {
			okJSON(w, 200, `{"transactions":[{"id":"x","date":"2026-03-01","amount":"-$1,000.00","amount_decimal":"-1000.0","classification":"income","external_id":null,"account":{"id":"acc-1"}}],"pagination":{"total_pages":1}}`)
			return
		}
		okJSON(w, 200, `{"valuations":[{"id":"v","date":"2026-01-01","amount":"€12.34","notes":"sure-sync reconciliation"}],"pagination":{"total_pages":1}}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{}, WithDryRun(true))
	txs, err := c.ListTransactions(context.Background(), "acc-1")
	if err != nil || len(txs) != 1 || txs[0].Classification != "income" || txs[0].Account.ID != "acc-1" {
		t.Fatalf("ListTransactions = %+v, %v", txs, err)
	}
	if !strings.Contains(f.last().Query, "account_id=acc-1") {
		t.Errorf("transactions query %q lacks account_id", f.last().Query)
	}
	vals, err := c.ListValuations(context.Background(), "acc-1")
	if err != nil || len(vals) != 1 || !vals[0].Amount.Equal(decimal.RequireFromString("12.34")) {
		t.Fatalf("ListValuations = %+v, %v", vals, err)
	}
	if !strings.Contains(f.last().Query, "account_id=acc-1") {
		t.Errorf("valuations query %q lacks account_id", f.last().Query)
	}
	for _, r := range f.requests {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET only", r.Method)
		}
	}
}
