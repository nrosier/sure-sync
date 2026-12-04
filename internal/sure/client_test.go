package sure

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"sure-sync/internal/config"
)

const fakeKey = "test-key-not-real"

// fakeServer is an httptest server that records every request it receives.
type fakeServer struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	requests []capturedReq
}

type capturedReq struct {
	Method string
	Path   string
	Query  string
	Header http.Header
	Body   []byte
}

// newFakeServer serves responses from handler, and records every request.
func newFakeServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, n int)) *fakeServer {
	t.Helper()
	f := &fakeServer{t: t}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, capturedReq{
			Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Header: r.Header.Clone(), Body: body,
		})
		n := len(f.requests)
		f.mu.Unlock()
		handler(w, r, n)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeServer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakeServer) last() capturedReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[len(f.requests)-1]
}

// okJSON writes a 200 response with the given JSON body.
func okJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// sleepRecorder is an injectable sleep that records each requested wait.
type sleepRecorder struct {
	mu    sync.Mutex
	waits []time.Duration
}

func (s *sleepRecorder) sleep(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waits = append(s.waits, d)
}

func (s *sleepRecorder) all() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Duration(nil), s.waits...)
}

// newTestClient builds a Client against the fake server. The rate limit is high
// and the limiter sleep is a no-op, so only backoff waits reach the recorder.
func newTestClient(t *testing.T, base string, rec *sleepRecorder, opts ...Option) *Client {
	t.Helper()
	cfg := config.Config{SureBaseURL: base, SureAPIKey: fakeKey, RateLimitRPS: 100000}
	all := append([]Option{
		WithSleep(rec.sleep),
		WithLimiterSleep(func(time.Duration) {}),
	}, opts...)
	c, err := New(cfg, all...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func sampleTxRequest() TransactionRequest {
	return TransactionRequest{
		AccountID:  "11111111-1111-1111-1111-111111111111",
		Date:       "2026-12-03",
		Amount:     decimal.RequireFromString("12.34"),
		Name:       "Coffee",
		Nature:     NatureExpense,
		Currency:   "EUR",
		ExternalID: "actual-tx-1",
	}
}

func TestAuthHeaderOnEveryRequest(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		switch {
		case r.Method == http.MethodGet:
			okJSON(w, 200, `{"accounts":[],"pagination":{"total_pages":1}}`)
		case r.Method == http.MethodPost:
			okJSON(w, 201, `{"id":"tx-1","amount_decimal":"12.34"}`)
		default:
			okJSON(w, 204, ``)
		}
	})
	rec := &sleepRecorder{}
	c := newTestClient(t, f.srv.URL, rec)
	ctx := context.Background()

	if _, err := c.Accounts(ctx); err != nil {
		t.Fatalf("Accounts: %v", err)
	}
	if _, err := c.CreateTransaction(ctx, sampleTxRequest()); err != nil {
		t.Fatalf("CreateTransaction: %v", err)
	}
	if err := c.DeleteTransaction(ctx, "tx-1"); err != nil {
		t.Fatalf("DeleteTransaction: %v", err)
	}

	if f.count() != 3 {
		t.Fatalf("expected 3 requests, got %d", f.count())
	}
	for i, req := range f.requests {
		if got := req.Header.Get("X-Api-Key"); got != fakeKey {
			t.Errorf("request %d: X-Api-Key = %q, want fake key", i, got)
		}
		if req.Header.Get("Authorization") != "" {
			t.Errorf("request %d: unexpected Authorization header (Bearer is not used)", i)
		}
	}
}

func TestRetryOn503ThenSuccess(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, n int) {
		if n <= 2 {
			okJSON(w, 503, `{"error":"unavailable"}`)
			return
		}
		okJSON(w, 201, `{"id":"tx-9","amount":"12.34","amount_decimal":"12.34","currency":"EUR"}`)
	})
	rec := &sleepRecorder{}
	c := newTestClient(t, f.srv.URL, rec)

	got, err := c.CreateTransaction(context.Background(), sampleTxRequest())
	if err != nil {
		t.Fatalf("CreateTransaction: %v", err)
	}
	if got.ID != "tx-9" {
		t.Errorf("ID = %q, want tx-9", got.ID)
	}
	if f.count() != 3 {
		t.Errorf("attempts = %d, want exactly 3", f.count())
	}
	want := []time.Duration{500 * time.Millisecond, 1000 * time.Millisecond}
	if waits := rec.all(); !reflect.DeepEqual(waits, want) {
		t.Errorf("backoff waits = %v, want %v", waits, want)
	}
}

func TestNoRetryOn400(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 400, `{"error":"amount is invalid"}`)
	})
	rec := &sleepRecorder{}
	c := newTestClient(t, f.srv.URL, rec)

	_, err := c.CreateTransaction(context.Background(), sampleTxRequest())
	if f.count() != 1 {
		t.Errorf("attempts = %d, want 1", f.count())
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if apiErr.Status != 400 {
		t.Errorf("Status = %d, want 400", apiErr.Status)
	}
	if len(rec.all()) != 0 {
		t.Errorf("unexpected sleeps on 400: %v", rec.all())
	}
}

func TestRetryAfterHonoredOn429(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, n int) {
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			okJSON(w, 429, `{"error":"slow down"}`)
			return
		}
		okJSON(w, 200, `{"accounts":[],"pagination":{"total_pages":1}}`)
	})
	rec := &sleepRecorder{}
	c := newTestClient(t, f.srv.URL, rec)

	if _, err := c.Accounts(context.Background()); err != nil {
		t.Fatalf("Accounts: %v", err)
	}
	if f.count() != 2 {
		t.Errorf("attempts = %d, want 2", f.count())
	}
	want := []time.Duration{time.Second}
	if waits := rec.all(); !reflect.DeepEqual(waits, want) {
		t.Errorf("waits = %v, want %v (Retry-After: 1)", waits, want)
	}
}

func TestMaxAttemptsOn500(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 500, `{"error":"boom"}`)
	})
	rec := &sleepRecorder{}
	c := newTestClient(t, f.srv.URL, rec)

	_, err := c.Accounts(context.Background())
	if f.count() != 6 {
		t.Errorf("attempts = %d, want 6", f.count())
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 500 {
		t.Fatalf("err = %v, want APIError with Status 500", err)
	}
	// Five waits between six attempts: 0.5s, 1s, 2s, 4s, 8s.
	want := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	if waits := rec.all(); !reflect.DeepEqual(waits, want) {
		t.Errorf("waits = %v, want %v", waits, want)
	}
}

func TestBackoffCapsAtMax(t *testing.T) {
	if got := backoffFor(20); got != maxBackoff {
		t.Errorf("backoffFor(20) = %v, want %v", got, maxBackoff)
	}
}

func TestRateLimitSpacesCalls(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `{"accounts":[],"pagination":{"total_pages":1}}`)
	})
	now := time.Unix(1_000_000, 0)
	var limiterWaits []time.Duration
	cfg := config.Config{SureBaseURL: f.srv.URL, SureAPIKey: fakeKey, RateLimitRPS: 2}
	c, err := New(cfg,
		WithNow(func() time.Time { return now }),
		WithLimiterSleep(func(d time.Duration) { limiterWaits = append(limiterWaits, d) }),
		WithSleep(func(time.Duration) {}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if _, err := c.Accounts(ctx); err != nil {
		t.Fatalf("first Accounts: %v", err)
	}
	if _, err := c.Accounts(ctx); err != nil {
		t.Fatalf("second Accounts: %v", err)
	}
	// Frozen clock, 2 req/s: the first call goes out now, the second waits 500ms.
	if len(limiterWaits) != 1 || limiterWaits[0] != 500*time.Millisecond {
		t.Errorf("limiter waits = %v, want [500ms]", limiterWaits)
	}
}

func TestRateLimitRejectsNonPositiveRPS(t *testing.T) {
	cfg := config.Config{SureBaseURL: "http://127.0.0.1:1", SureAPIKey: fakeKey, RateLimitRPS: 0}
	if _, err := New(cfg); err == nil {
		t.Fatal("New with RateLimitRPS 0 returned nil error")
	}
}

func TestDryRunSendsNoWrites(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `{"accounts":[],"pagination":{"total_pages":1}}`)
	})
	rec := &sleepRecorder{}
	c := newTestClient(t, f.srv.URL, rec, WithDryRun(true))
	ctx := context.Background()

	got, err := c.CreateTransaction(ctx, sampleTxRequest())
	if err != nil {
		t.Fatalf("CreateTransaction in dry-run: %v", err)
	}
	if got == nil || got.ID == "" {
		t.Errorf("dry-run result = %+v, want synthetic ID", got)
	}
	if err := c.DeleteTrade(ctx, "trade-1"); err != nil {
		t.Fatalf("DeleteTrade in dry-run: %v", err)
	}
	if _, err := c.CreateValuation(ctx, ValuationRequest{AccountID: "a", Amount: decimal.NewFromInt(1), Date: "2026-12-03"}); err != nil {
		t.Fatalf("CreateValuation in dry-run: %v", err)
	}

	writes := 0
	for _, r := range f.requests {
		if r.Method != http.MethodGet {
			writes++
		}
	}
	if writes != 0 {
		t.Fatalf("dry-run sent %d write requests, want 0", writes)
	}

	if _, err := c.Accounts(ctx); err != nil {
		t.Fatalf("Accounts in dry-run: %v", err)
	}
	if f.count() != 1 {
		t.Errorf("server saw %d requests, want exactly 1 (the GET)", f.count())
	}

	ops := c.DryRunOperations()
	if len(ops) != 3 {
		t.Fatalf("recorded %d operations, want 3", len(ops))
	}
	if ops[0].Method != http.MethodPost || ops[0].Path != "/api/v1/transactions" {
		t.Errorf("op[0] = %+v, want POST /api/v1/transactions", ops[0])
	}
	if len(ops[0].BodySHA256) != 64 {
		t.Errorf("op[0] body hash = %q, want 64 hex chars", ops[0].BodySHA256)
	}
	for _, op := range ops {
		if strings.Contains(op.BodySHA256+op.Path+op.Method, fakeKey) {
			t.Errorf("recorded operation leaks the API key: %+v", op)
		}
	}
}

func TestTransactionEnvelopeAndAmountString(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 201, `{"id":"tx-1","amount_decimal":"12.34"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	if _, err := c.CreateTransaction(context.Background(), sampleTxRequest()); err != nil {
		t.Fatalf("CreateTransaction: %v", err)
	}
	body := decodeBody(t, f.last().Body)
	tx, ok := body["transaction"].(map[string]any)
	if !ok {
		t.Fatalf("body has no top-level transaction object: %v", body)
	}
	if tx["currency"] != "EUR" {
		t.Errorf("currency = %v, want EUR", tx["currency"])
	}
	if tx["amount"] != "12.34" {
		t.Errorf("amount = %#v, want string \"12.34\"", tx["amount"])
	}
	if _, present := tx["transfer_account_id"]; present {
		t.Error("transfer_account_id sent on a single transaction leg")
	}
}

func TestUpdateAndDeleteTransactionPaths(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `{"id":"tx-7","amount_decimal":"12.34"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})
	ctx := context.Background()

	if _, err := c.UpdateTransaction(ctx, "tx-7", sampleTxRequest()); err != nil {
		t.Fatalf("UpdateTransaction: %v", err)
	}
	if got := f.last(); got.Method != http.MethodPatch || got.Path != "/api/v1/transactions/tx-7" {
		t.Errorf("update went to %s %s", got.Method, got.Path)
	}
	if err := c.DeleteTransaction(ctx, "tx-7"); err != nil {
		t.Fatalf("DeleteTransaction: %v", err)
	}
	if got := f.last(); got.Method != http.MethodDelete || got.Path != "/api/v1/transactions/tx-7" {
		t.Errorf("delete went to %s %s", got.Method, got.Path)
	}
}

func TestCreateSplitPostsSplitEnvelope(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `{"transaction_id":"parent-1","amount":"12.34","amount_decimal":"12.34","amount_cents":1234,"currency":"EUR","children":[{"id":"c1","amount":"5.00","amount_decimal":"5.00"},{"id":"c2","amount":"7.34","amount_decimal":"7.34"}]}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})
	lines := []SplitLine{
		{Amount: decimal.RequireFromString("5.00"), CategoryID: "cat-1"},
		{Amount: decimal.RequireFromString("7.34"), Name: "Snacks"},
	}
	if _, err := c.CreateSplit(context.Background(), "parent-1", lines); err != nil {
		t.Fatalf("CreateSplit: %v", err)
	}
	got := f.last()
	if got.Method != http.MethodPost || got.Path != "/api/v1/transactions/parent-1/split" {
		t.Errorf("split went to %s %s", got.Method, got.Path)
	}
	body := decodeBody(t, got.Body)
	split, ok := body["split"].(map[string]any)
	if !ok {
		t.Fatalf("body has no top-level split object: %v", body)
	}
	splits, ok := split["splits"].([]any)
	if !ok || len(splits) != 2 {
		t.Fatalf("splits = %v, want 2 children", split["splits"])
	}
	first := splits[0].(map[string]any)
	assertDecimalString(t, first["amount"], "5.00")
}

func TestCreateTradeEnvelopeHasNoCategoryOrNotes(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 201, `{"id":"trade-1"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	_, err := c.CreateTrade(context.Background(), TradeRequest{
		AccountID: "acc-1",
		Date:      "2026-12-03",
		Type:      TradeBuy,
		Qty:       decimal.RequireFromString("3"),
		Price:     decimal.RequireFromString("10.50"),
		Amount:    decimal.RequireFromString("31.50"),
		Fee:       decimal.RequireFromString("0.10"),
		Currency:  "USD",
		Ticker:    "TICK.D",
	})
	if err != nil {
		t.Fatalf("CreateTrade: %v", err)
	}
	body := decodeBody(t, f.last().Body)
	trade, ok := body["trade"].(map[string]any)
	if !ok {
		t.Fatalf("body has no top-level trade object: %v", body)
	}
	if _, present := trade["category_id"]; present {
		t.Error("trade body contains category_id")
	}
	if _, present := trade["notes"]; present {
		t.Error("trade body contains notes")
	}
	if trade["qty"] != "3.00" {
		t.Errorf("qty = %#v, want string \"3.00\"", trade["qty"])
	}
}

func TestCreateValuationEnvelope(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 201, `{"id":"val-1","date":"2026-01-01","amount":"100.00"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	_, err := c.CreateValuation(context.Background(), ValuationRequest{
		AccountID: "acc-1",
		Amount:    decimal.RequireFromString("100.00"),
		Date:      "2026-01-01",
		Upsert:    true,
	})
	if err != nil {
		t.Fatalf("CreateValuation: %v", err)
	}
	body := decodeBody(t, f.last().Body)
	val, ok := body["valuation"].(map[string]any)
	if !ok {
		t.Fatalf("body has no top-level valuation object: %v", body)
	}
	assertDecimalString(t, val["amount"], "100.00")
	if body["upsert"] != true {
		t.Errorf("top-level upsert = %#v, want true", body["upsert"])
	}
}

// wireString returns the JSON string at key in obj, or fails the test.
func wireString(t *testing.T, obj map[string]any, key string) string {
	t.Helper()
	v, ok := obj[key]
	if !ok {
		t.Fatalf("key %q missing from %v", key, obj)
	}
	s, ok := v.(string)
	if !ok {
		t.Fatalf("key %q = %#v, want a JSON string", key, v)
	}
	return s
}

func TestTransactionAmountFixedTwoDecimals(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 201, `{"id":"tx-1","amount_decimal":"12.34"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	req := sampleTxRequest()
	req.Amount = decimal.NewFromInt(5)
	if _, err := c.CreateTransaction(context.Background(), req); err != nil {
		t.Fatalf("CreateTransaction: %v", err)
	}
	tx := decodeBody(t, f.last().Body)["transaction"].(map[string]any)
	if got := wireString(t, tx, "amount"); got != "5.00" {
		t.Errorf("amount = %q, want \"5.00\"", got)
	}
}

func TestTransactionAmountUsesAmountDecimal(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 201, `{"id":"tx-5","amount":"5.00","amount_decimal":"5.004","currency":"EUR"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	got, err := c.CreateTransaction(context.Background(), sampleTxRequest())
	if err != nil {
		t.Fatalf("CreateTransaction: %v", err)
	}
	want := decimal.RequireFromString("5.004")
	if !got.Amount.Equal(want) {
		t.Errorf("Amount = %s, want exact %s (from amount_decimal, not display amount)", got.Amount, want)
	}
}

func TestTransactionMissingAmountDecimalIsError(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 201, `{"id":"tx-6","amount":"5.00","currency":"EUR"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	got, err := c.CreateTransaction(context.Background(), sampleTxRequest())
	if err == nil {
		t.Fatalf("CreateTransaction with no amount_decimal returned nil error, Amount = %v", got)
	}
	if got != nil {
		t.Errorf("result = %+v, want nil on decode error", got)
	}
}

func TestTradeMoneyAndQtyFixedDecimals(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 201, `{"id":"trade-1"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	_, err := c.CreateTrade(context.Background(), TradeRequest{
		AccountID: "acc-1",
		Date:      "2026-12-03",
		Type:      TradeBuy,
		Qty:       decimal.NewFromInt(2),
		Price:     decimal.RequireFromString("10.5"),
		Amount:    decimal.RequireFromString("21"),
		Fee:       decimal.Zero,
		Currency:  "USD",
		Ticker:    "TICK.D",
	})
	if err != nil {
		t.Fatalf("CreateTrade: %v", err)
	}
	trade := decodeBody(t, f.last().Body)["trade"].(map[string]any)
	if got := wireString(t, trade, "qty"); got != "2.00" {
		t.Errorf("qty = %q, want \"2.00\"", got)
	}
	if got := wireString(t, trade, "price"); got != "10.50" {
		t.Errorf("price = %q, want \"10.50\"", got)
	}
	if got := wireString(t, trade, "fee"); got != "0.00" {
		t.Errorf("fee = %q, want \"0.00\"", got)
	}
}

func TestTradeQtyKeepsNeededDecimals(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 201, `{"id":"trade-1"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	_, err := c.CreateTrade(context.Background(), TradeRequest{
		AccountID: "acc-1",
		Date:      "2026-12-03",
		Type:      TradeBuy,
		Qty:       decimal.RequireFromString("0.123"),
		Price:     decimal.RequireFromString("10"),
		Amount:    decimal.RequireFromString("1.23"),
		Fee:       decimal.Zero,
		Currency:  "USD",
		Ticker:    "TICK.D",
	})
	if err != nil {
		t.Fatalf("CreateTrade: %v", err)
	}
	trade := decodeBody(t, f.last().Body)["trade"].(map[string]any)
	if got := wireString(t, trade, "qty"); got != "0.123" {
		t.Errorf("qty = %q, want \"0.123\"", got)
	}
}

func TestValuationAmountFixedTwoDecimals(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 201, `{"id":"val-1"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	_, err := c.CreateValuation(context.Background(), ValuationRequest{
		AccountID: "acc-1",
		Amount:    decimal.NewFromInt(1000),
		Date:      "2026-01-01",
	})
	if err != nil {
		t.Fatalf("CreateValuation: %v", err)
	}
	val := decodeBody(t, f.last().Body)["valuation"].(map[string]any)
	if got := wireString(t, val, "amount"); got != "1000.00" {
		t.Errorf("amount = %q, want \"1000.00\"", got)
	}
}

func TestSplitChildAmountFixedTwoDecimals(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `{"transaction_id":"parent-1","children":[{"id":"c1","amount":"30.00","amount_decimal":"30.00"}]}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	lines := []SplitLine{{Amount: decimal.NewFromInt(30), Name: "Rent"}}
	if _, err := c.CreateSplit(context.Background(), "parent-1", lines); err != nil {
		t.Fatalf("CreateSplit: %v", err)
	}
	split := decodeBody(t, f.last().Body)["split"].(map[string]any)
	first := split["splits"].([]any)[0].(map[string]any)
	if got := wireString(t, first, "amount"); got != "30.00" {
		t.Errorf("split child amount = %q, want \"30.00\"", got)
	}
}

func TestCreateSplitReturnsChildren(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `{"transaction_id":"parent-1","amount":"12.34","amount_decimal":"12.34","amount_cents":1234,"currency":"EUR","children":[{"id":"c1","amount":"5.00","amount_decimal":"5.00"},{"id":"c2","amount":"7.34","amount_decimal":"7.34"}]}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	got, err := c.CreateSplit(context.Background(), "parent-1", []SplitLine{{Amount: decimal.NewFromInt(5)}})
	if err != nil {
		t.Fatalf("CreateSplit: %v", err)
	}
	if len(got) != 2 || got[0].ID != "c1" || got[1].ID != "c2" {
		t.Fatalf("children = %+v, want c1 and c2", got)
	}
}

func TestTagsIsBareArray(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `[{"id":"t1","name":"Food"},{"id":"t2","name":"Travel"}]`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	tags, err := c.Tags(context.Background())
	if err != nil {
		t.Fatalf("Tags: %v", err)
	}
	if len(tags) != 2 || tags[0].ID != "t1" || tags[1].Name != "Travel" {
		t.Fatalf("tags = %+v, want t1 and t2", tags)
	}
	if f.count() != 1 {
		t.Errorf("requests = %d, want 1 (bare array has no pagination)", f.count())
	}
}

func TestAccountsPagination(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		switch r.URL.Query().Get("page") {
		case "1":
			okJSON(w, 200, `{"accounts":[{"id":"a1","name":"Checking","currency":"EUR"}],"pagination":{"total_pages":2}}`)
		case "2":
			okJSON(w, 200, `{"accounts":[{"id":"a2","name":"Savings","currency":"EUR"}],"pagination":{"total_pages":2}}`)
		default:
			okJSON(w, 200, `{"accounts":[],"pagination":{"total_pages":2}}`)
		}
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	accounts, err := c.Accounts(context.Background())
	if err != nil {
		t.Fatalf("Accounts: %v", err)
	}
	if len(accounts) != 2 || accounts[0].ID != "a1" || accounts[1].ID != "a2" {
		t.Fatalf("accounts = %+v, want a1 and a2 across two pages", accounts)
	}
	if f.count() != 2 {
		t.Errorf("requests = %d, want 2 pages", f.count())
	}
	if q := f.requests[0].Query; !strings.Contains(q, "per_page=100") {
		t.Errorf("query = %q, want per_page=100", q)
	}
}

func TestCategoryResponseParentObject(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `{"categories":[{"id":"c1","name":"Food","parent":{"id":"g1","name":"Living"}}],"pagination":{"total_pages":1}}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	cats, err := c.Categories(context.Background())
	if err != nil {
		t.Fatalf("Categories: %v", err)
	}
	if len(cats) != 1 || cats[0].Parent == nil || cats[0].Parent.ID != "g1" {
		t.Fatalf("categories = %+v, want child with parent g1", cats)
	}
}

func TestNoAccountCreateMethod(t *testing.T) {
	typ := reflect.TypeOf(&Client{})
	for i := 0; i < typ.NumMethod(); i++ {
		name := typ.Method(i).Name
		if strings.HasPrefix(name, "CreateAccount") {
			t.Errorf("Client has forbidden method %s (accounts are never created, SPEC §4.1)", name)
		}
	}
}

func TestErrorTextNeverContainsAPIKey(t *testing.T) {
	// The server echoes the key back in its JSON error. The client must redact it.
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 422, `{"error":"bad key `+fakeKey+`"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	_, err := c.CreateTransaction(context.Background(), sampleTxRequest())
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), fakeKey) {
		t.Errorf("error text leaks the API key: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "422") {
		t.Errorf("error text %q does not name the status", err.Error())
	}
}

func TestNonJSONErrorBodyIsNotEchoed(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		w.WriteHeader(400)
		_, _ = w.Write([]byte("<html>secret page</html>"))
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	_, err := c.Accounts(context.Background())
	if err == nil || strings.Contains(err.Error(), "secret page") {
		t.Errorf("err = %v, want APIError without the HTML body", err)
	}
}

func TestLongErrorBodyTruncated(t *testing.T) {
	long := strings.Repeat("x", 1000)
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 400, `{"error":"`+long+`"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	_, err := c.Accounts(context.Background())
	if err == nil {
		t.Fatal("expected an error")
	}
	if len(err.Error()) > 400 {
		t.Errorf("error length %d, want body truncated to 300 chars", len(err.Error()))
	}
}

func TestBaseURLJoinHasNoDoubleSlash(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `{"accounts":[],"pagination":{"total_pages":1}}`)
	})
	c := newTestClient(t, f.srv.URL+"/", &sleepRecorder{})

	if _, err := c.Accounts(context.Background()); err != nil {
		t.Fatalf("Accounts: %v", err)
	}
	if strings.Contains(f.last().Path, "//") {
		t.Errorf("path %q contains a double slash", f.last().Path)
	}
}

func TestUpdateSplitBody(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `{"transaction_id":"parent-1","children":[{"id":"c1","amount":"5.00","amount_decimal":"5.00"},{"id":"c2","amount":"7.00","amount_decimal":"7.00"}]}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})
	lines := []SplitLine{
		{Amount: decimal.NewFromInt(5), CategoryID: "cat-1"},
		{Amount: decimal.RequireFromString("7"), Name: "Snacks"},
	}
	got, err := c.UpdateSplit(context.Background(), "parent-1", lines)
	if err != nil {
		t.Fatalf("UpdateSplit: %v", err)
	}
	if last := f.last(); last.Method != http.MethodPatch || last.Path != "/api/v1/transactions/parent-1/split" {
		t.Errorf("split update went to %s %s", last.Method, last.Path)
	}
	if len(got.Children) != 2 || got.Children[0].ID != "c1" {
		t.Errorf("children = %+v, want c1 and c2", got.Children)
	}
	split, ok := decodeBody(t, f.last().Body)["split"].(map[string]any)
	if !ok {
		t.Fatalf("body has no top-level split object")
	}
	splits, ok := split["splits"].([]any)
	if !ok || len(splits) != 2 {
		t.Fatalf("splits = %v, want 2 children", split["splits"])
	}
	assertDecimalString(t, splits[0].(map[string]any)["amount"], "5.00")
	if got := wireString(t, splits[0].(map[string]any), "amount"); got != "5.00" {
		t.Errorf("first split amount = %q, want \"5.00\"", got)
	}
	if got := wireString(t, splits[1].(map[string]any), "amount"); got != "7.00" {
		t.Errorf("second split amount = %q, want \"7.00\"", got)
	}
}

func TestDeleteSplitPath(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 204, ``)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	if err := c.DeleteSplit(context.Background(), "tx-7"); err != nil {
		t.Fatalf("DeleteSplit: %v", err)
	}
	got := f.last()
	if got.Method != http.MethodDelete || got.Path != "/api/v1/transactions/tx-7/split" {
		t.Errorf("delete split went to %s %s", got.Method, got.Path)
	}
	if got.Header.Get("X-Api-Key") != fakeKey {
		t.Errorf("X-Api-Key missing on split delete")
	}
}

func TestDeleteSplitNotFoundIsSuccess(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 404, `{"error":"not found"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	if err := c.DeleteSplit(context.Background(), "tx-7"); err != nil {
		t.Fatalf("DeleteSplit on 404 returned %v, want nil", err)
	}
}

func TestUpdateValuationBody(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `{"id":"val-1","date":"2026-01-01","amount":"1000.00"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	got, err := c.UpdateValuation(context.Background(), "val-1", ValuationRequest{
		AccountID: "acc-1",
		Amount:    decimal.RequireFromString("1000"),
		Date:      "2026-01-01",
	})
	if err != nil {
		t.Fatalf("UpdateValuation: %v", err)
	}
	if last := f.last(); last.Method != http.MethodPatch || last.Path != "/api/v1/valuations/val-1" {
		t.Errorf("valuation update went to %s %s", last.Method, last.Path)
	}
	if got.ID != "val-1" {
		t.Errorf("ID = %q, want val-1", got.ID)
	}
	body := decodeBody(t, f.last().Body)
	val, ok := body["valuation"].(map[string]any)
	if !ok {
		t.Fatalf("body has no top-level valuation object: %v", body)
	}
	if got := wireString(t, val, "amount"); got != "1000.00" {
		t.Errorf("amount = %q, want \"1000.00\"", got)
	}
	if got := wireString(t, val, "date"); got != "2026-01-01" {
		t.Errorf("date = %q, want \"2026-01-01\"", got)
	}
	if _, present := val["account_id"]; present {
		t.Error("valuation update body contains account_id")
	}
}

func TestUpdateValuationRequiresDate(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `{"id":"val-1"}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	_, err := c.UpdateValuation(context.Background(), "val-1", ValuationRequest{
		AccountID: "acc-1",
		Amount:    decimal.NewFromInt(1000),
	})
	if err == nil {
		t.Fatal("UpdateValuation with empty date returned nil error")
	}
	if f.count() != 0 {
		t.Errorf("requests = %d, want 0 when date is empty", f.count())
	}
}

func TestDryRunUpdateSplitSendsNothing(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `{}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{}, WithDryRun(true))

	got, err := c.UpdateSplit(context.Background(), "parent-1", []SplitLine{{Amount: decimal.NewFromInt(5)}})
	if err != nil {
		t.Fatalf("UpdateSplit in dry-run: %v", err)
	}
	if len(got.Children) != 1 {
		t.Errorf("dry-run children = %d, want 1", len(got.Children))
	}
	if f.count() != 0 {
		t.Errorf("server saw %d requests, want 0", f.count())
	}
	ops := c.DryRunOperations()
	if len(ops) != 1 || ops[0].Method != http.MethodPatch || ops[0].Path != "/api/v1/transactions/parent-1/split" {
		t.Errorf("recorded ops = %+v, want one PATCH split", ops)
	}
}

func TestDryRunDeleteSplitSendsNothing(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 204, ``)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{}, WithDryRun(true))

	if err := c.DeleteSplit(context.Background(), "parent-1"); err != nil {
		t.Fatalf("DeleteSplit in dry-run: %v", err)
	}
	if f.count() != 0 {
		t.Errorf("server saw %d requests, want 0", f.count())
	}
	ops := c.DryRunOperations()
	if len(ops) != 1 || ops[0].Method != http.MethodDelete || ops[0].Path != "/api/v1/transactions/parent-1/split" {
		t.Errorf("recorded ops = %+v, want one DELETE split", ops)
	}
}

func TestDryRunUpdateValuationSendsNothing(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, `{}`)
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{}, WithDryRun(true))

	got, err := c.UpdateValuation(context.Background(), "val-1", ValuationRequest{
		Amount: decimal.NewFromInt(1000), Date: "2026-01-01",
	})
	if err != nil {
		t.Fatalf("UpdateValuation in dry-run: %v", err)
	}
	if got.ID == "" {
		t.Errorf("dry-run valuation has no synthetic ID")
	}
	if f.count() != 0 {
		t.Errorf("server saw %d requests, want 0", f.count())
	}
	ops := c.DryRunOperations()
	if len(ops) != 1 || ops[0].Method != http.MethodPatch || ops[0].Path != "/api/v1/valuations/val-1" {
		t.Errorf("recorded ops = %+v, want one PATCH valuation", ops)
	}
}

func TestNoValuationDelete(t *testing.T) {
	typ := reflect.TypeOf(&Client{})
	for i := 0; i < typ.NumMethod(); i++ {
		if name := typ.Method(i).Name; strings.HasPrefix(name, "DeleteValuation") {
			t.Errorf("Client has forbidden method %s (Sure has no valuation delete)", name)
		}
	}
}

// tradePageBody builds one GET /api/v1/trades page with fake IDs.
func tradePageBody(totalPages int, rows string) string {
	return `{"trades":[` + rows + `],"pagination":{"total_pages":` + strconv.Itoa(totalPages) + `}}`
}

func TestListTradesPaginates(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		switch r.URL.Query().Get("page") {
		case "1":
			okJSON(w, 200, tradePageBody(2, `{"id":"trade-1","account_id":"acc-1","date":"2026-01-02","type":"buy","security":{"ticker":"TICK.D"}},{"id":"trade-2","account_id":"acc-1","date":"2026-01-03","type":"sell","security":null}`))
		case "2":
			okJSON(w, 200, tradePageBody(2, `{"id":"trade-3","account_id":"acc-1","date":"2026-01-04","type":"dividend","security":{"ticker":"AAPL"}}`))
		default:
			okJSON(w, 200, tradePageBody(2, ``))
		}
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	trades, err := c.ListTrades(context.Background(), "acc-1")
	if err != nil {
		t.Fatalf("ListTrades: %v", err)
	}
	if f.count() != 2 {
		t.Errorf("requests = %d, want 2 pages", f.count())
	}
	ids := make([]string, 0, len(trades))
	for _, tr := range trades {
		ids = append(ids, tr.ID)
	}
	if want := []string{"trade-1", "trade-2", "trade-3"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("trade IDs = %v, want %v", ids, want)
	}
	if trades[0].Type != TradeBuy || trades[0].Date != "2026-01-02" || trades[0].AccountID != "acc-1" {
		t.Errorf("first trade = %+v, want type buy, date 2026-01-02, account acc-1", trades[0])
	}
	if trades[0].Security == nil || trades[0].Security.Ticker != "TICK.D" {
		t.Errorf("first trade security = %+v, want ticker TICK.D", trades[0].Security)
	}
	if trades[1].Security != nil {
		t.Errorf("second trade security = %+v, want nil", trades[1].Security)
	}
}

func TestListTradesGetOnly(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, tradePageBody(1, `{"id":"trade-1","account_id":"acc-1","date":"2026-01-02","type":"buy"}`))
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	if _, err := c.ListTrades(context.Background(), "acc-1"); err != nil {
		t.Fatalf("ListTrades: %v", err)
	}
	if f.count() == 0 {
		t.Fatal("server saw no requests")
	}
	for i, req := range f.requests {
		if req.Method != http.MethodGet {
			t.Errorf("request %d method = %s, want GET", i, req.Method)
		}
		if req.Path != "/api/v1/trades" {
			t.Errorf("request %d path = %s, want /api/v1/trades", i, req.Path)
		}
	}
}

func TestListTradesSendsAccountFilter(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, tradePageBody(1, ``))
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	if _, err := c.ListTrades(context.Background(), "acc-1"); err != nil {
		t.Fatalf("ListTrades: %v", err)
	}
	q, err := url.ParseQuery(f.last().Query)
	if err != nil {
		t.Fatalf("parse query: %v", err)
	}
	if got := q.Get("account_id"); got != "acc-1" {
		t.Errorf("account_id = %q, want acc-1", got)
	}
	if got := q.Get("per_page"); got != "100" {
		t.Errorf("per_page = %q, want 100", got)
	}
}

func TestListTradesNon2xxIsError(t *testing.T) {
	const marker = "body-marker-7f3a"
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(marker + " " + fakeKey))
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{})

	_, err := c.ListTrades(context.Background(), "acc-1")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusInternalServerError {
		t.Fatalf("err = %v, want APIError with Status 500", err)
	}
	if strings.Contains(err.Error(), fakeKey) {
		t.Errorf("error text leaks the API key: %q", err.Error())
	}
	if strings.Contains(err.Error(), marker) {
		t.Errorf("error text echoes the response body: %q", err.Error())
	}
}

func TestListTradesDryRunStillReads(t *testing.T) {
	f := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		okJSON(w, 200, tradePageBody(1, `{"id":"trade-1","account_id":"acc-1","date":"2026-01-02","type":"buy"}`))
	})
	c := newTestClient(t, f.srv.URL, &sleepRecorder{}, WithDryRun(true))

	trades, err := c.ListTrades(context.Background(), "acc-1")
	if err != nil {
		t.Fatalf("ListTrades in dry-run: %v", err)
	}
	if len(trades) != 1 || trades[0].ID != "trade-1" {
		t.Errorf("trades = %+v, want trade-1", trades)
	}
	if f.count() != 1 {
		t.Errorf("server saw %d requests, want 1 (the GET)", f.count())
	}
	if ops := c.DryRunOperations(); len(ops) != 0 {
		t.Errorf("recorded ops = %+v, want none for a read", ops)
	}
}

// assertDecimalString checks that v is a JSON string holding the same numeric
// value as want. Trailing zeros may be trimmed by decimal serialization.
func assertDecimalString(t *testing.T, v any, want string) {
	t.Helper()
	s, ok := v.(string)
	if !ok {
		t.Fatalf("amount = %#v, want a JSON string", v)
	}
	got := decimal.RequireFromString(s)
	if !got.Equal(decimal.RequireFromString(want)) {
		t.Errorf("amount = %q, want numeric %s", s, want)
	}
}

func decodeBody(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode request body %q: %v", raw, err)
	}
	return m
}
