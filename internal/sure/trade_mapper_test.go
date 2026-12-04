package sure

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"sure-sync/internal/domain"
)

func tradeResolver() Resolver {
	return Resolver{
		Accounts: map[string]string{"wf-acc-1": "sure-acc-1"},
	}
}

func baseTrade() domain.Trade {
	return domain.Trade{
		Source:          "wealthfolio",
		SourceID:        "trade-1",
		AccountSourceID: "wf-acc-1",
		Type:            domain.TradeBuy,
		Qty:             decimal.RequireFromString("2"),
		Price:           decimal.RequireFromString("100"),
		Fee:             decimal.RequireFromString("1.5"),
		Currency:        "EUR",
		Date:            "2026-11-30",
		Ticker:          "SYNTH",
	}
}

func TestMapTradeSell(t *testing.T) {
	tr := baseTrade()
	tr.Type = domain.TradeSell
	tr.Qty = decimal.RequireFromString("0.5")

	req, err := MapTrade(tr, tradeResolver())
	if err != nil {
		t.Fatalf("sell: unexpected error: %v", err)
	}
	if req.Type != "sell" {
		t.Errorf("type = %q, want sell", req.Type)
	}
	if !req.Qty.IsPositive() {
		t.Errorf("sell qty must be positive, got %s", req.Qty)
	}
	if req.Ticker != "SYNTH" {
		t.Errorf("ticker = %q, want SYNTH", req.Ticker)
	}
}

func TestMapTradeDividendAmount(t *testing.T) {
	tr := domain.Trade{
		AccountSourceID: "wf-acc-1",
		Type:            domain.TradeDividend,
		Amount:          decimal.RequireFromString("12.34"),
		Currency:        "EUR",
		Date:            "2026-11-30",
		Ticker:          "SYNTH",
	}

	req, err := MapTrade(tr, tradeResolver())
	if err != nil {
		t.Fatalf("dividend: unexpected error: %v", err)
	}
	if req.Type != "dividend" {
		t.Errorf("type = %q, want dividend", req.Type)
	}
	if !req.Amount.Equal(decimal.RequireFromString("12.34")) {
		t.Errorf("amount = %s, want 12.34", req.Amount)
	}
	if !req.Qty.IsZero() {
		t.Errorf("dividend carries no qty, got %s", req.Qty)
	}
}

func TestMapTradeBuyPriceFee(t *testing.T) {
	req, err := MapTrade(baseTrade(), tradeResolver())
	if err != nil {
		t.Fatalf("buy: unexpected error: %v", err)
	}
	if req.Type != "buy" {
		t.Errorf("type = %q, want buy", req.Type)
	}
	if req.AccountID != "sure-acc-1" {
		t.Errorf("account_id = %q, want sure-acc-1", req.AccountID)
	}
	if !req.Price.Equal(decimal.RequireFromString("100")) {
		t.Errorf("price = %s, want 100", req.Price)
	}
	if !req.Fee.Equal(decimal.RequireFromString("1.5")) {
		t.Errorf("fee = %s, want 1.5", req.Fee)
	}
	if !req.Amount.IsZero() {
		t.Errorf("buy must not send amount, got %s", req.Amount)
	}
	if req.Currency != "EUR" {
		t.Errorf("currency = %q, want EUR", req.Currency)
	}
}

func TestMapTradeNoCurrency(t *testing.T) {
	tr := baseTrade()
	tr.Currency = ""

	_, err := MapTrade(tr, tradeResolver())
	if err == nil {
		t.Fatal("empty currency: want error, got nil")
	}
}

func TestMapTradeUnmappedAccount(t *testing.T) {
	tr := baseTrade()
	tr.AccountSourceID = "wf-acc-missing"

	_, err := MapTrade(tr, tradeResolver())
	if err == nil {
		t.Fatal("unmapped account: want error, got nil")
	}
	if !strings.Contains(err.Error(), "account") {
		t.Errorf("error %q must name account", err)
	}
	if strings.Contains(err.Error(), "wf-acc-missing") {
		t.Errorf("error %q must not name the account value", err)
	}
}

func TestMapTradeNoCategoryOrNotesOnWire(t *testing.T) {
	tr := baseTrade()
	tr.Notes = "free text kept local"

	req, err := MapTrade(tr, tradeResolver())
	if err != nil {
		t.Fatalf("buy: unexpected error: %v", err)
	}
	// newTradePayload is the exact wire form that the client sends.
	b, err := json.Marshal(newTradePayload(req))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, key := range []string{"category_id", "notes", "tag_ids"} {
		if _, ok := wire[key]; ok {
			t.Errorf("wire form must not carry %q", key)
		}
	}
}

func TestMapTradeManualTickerRejected(t *testing.T) {
	tr := baseTrade()
	tr.ManualTicker = "MANUAL"

	_, err := MapTrade(tr, tradeResolver())
	if err == nil {
		t.Fatal("manual ticker: want error, got nil")
	}
	if strings.Contains(err.Error(), "MANUAL") {
		t.Errorf("error %q must not name the value", err)
	}
}

func TestMapTradeEmptyTickerOnBuyRejected(t *testing.T) {
	tr := baseTrade()
	tr.Ticker = ""

	_, err := MapTrade(tr, tradeResolver())
	if err == nil {
		t.Fatal("empty ticker on buy: want error, got nil")
	}
}

func TestMapTradeBadDateRejected(t *testing.T) {
	tr := baseTrade()
	tr.Date = "30/11/2026"

	_, err := MapTrade(tr, tradeResolver())
	if err == nil {
		t.Fatal("bad date: want error, got nil")
	}
	if strings.Contains(err.Error(), "30/11/2026") {
		t.Errorf("error %q must not name the value", err)
	}
}

func TestMapTradeUnknownTypeNamesOnlyType(t *testing.T) {
	tr := baseTrade()
	tr.Type = domain.TradeType("swap")

	_, err := MapTrade(tr, tradeResolver())
	if err == nil {
		t.Fatal("unknown type: want error, got nil")
	}
	if !strings.Contains(err.Error(), "swap") {
		t.Errorf("error %q must name the type", err)
	}
	if strings.Contains(err.Error(), "SYNTH") || strings.Contains(err.Error(), "trade-1") {
		t.Errorf("error %q must name only the type", err)
	}
}
