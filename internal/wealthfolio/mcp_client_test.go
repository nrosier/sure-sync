package wealthfolio

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/shopspring/decimal"
)

const fakeToken = "fake-token-not-real"
const fakeSession = "fake-session-1"

// fakeServer answers the MCP handshake and search_activities. pages holds the
// structuredContent of each page, in order. It records every method and the
// session header of each request.
type fakeServer struct {
	mu       sync.Mutex
	methods  []string
	sessions []string
	auths    []string
	pages    []string
	// rpcErr, when non-empty, makes tools/call return a JSON-RPC error with this message.
	rpcErr string
	// isError makes tools/call return an isError result.
	isError bool
	// sse makes tools/call respond as text/event-stream.
	sse bool
	// noSession omits the session header on initialize.
	noSession bool
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		ID     *int64          `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	_ = json.Unmarshal(body, &req)

	f.mu.Lock()
	f.methods = append(f.methods, req.Method)
	f.sessions = append(f.sessions, r.Header.Get("Mcp-Session-Id"))
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	f.mu.Unlock()

	switch req.Method {
	case "initialize":
		if !f.noSession {
			w.Header().Set("Mcp-Session-Id", fakeSession)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26"}}`)
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/call":
		f.serveToolCall(w, req.ID, req.Params)
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func (f *fakeServer) serveToolCall(w http.ResponseWriter, id *int64, params json.RawMessage) {
	var p struct {
		Arguments struct {
			Page int `json:"page"`
		} `json:"arguments"`
	}
	_ = json.Unmarshal(params, &p)

	var result string
	switch {
	case f.rpcErr != "":
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"error":{"code":-32000,"message":%q}}`, *id, f.rpcErr)
		f.writeBody(w, body)
		return
	case f.isError:
		result = `{"isError":true,"content":[{"type":"text","text":"boom"}]}`
	default:
		idx := p.Arguments.Page - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(f.pages) {
			idx = len(f.pages) - 1
		}
		result = fmt.Sprintf(`{"structuredContent":%s}`, f.pages[idx])
	}
	f.writeBody(w, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%s}`, *id, result))
}

func (f *fakeServer) writeBody(w http.ResponseWriter, body string) {
	if f.sse {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", body)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, body)
}

func (f *fakeServer) recorded() (methods, sessions []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.methods...), append([]string(nil), f.sessions...)
}

func newTestClient(t *testing.T, f *fakeServer, opts ...Option) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, fakeToken, opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func page(totalPages int, rows ...string) string {
	return fmt.Sprintf(`{"activities":[%s],"count":%d,"page":1,"pageSize":200,"totalPages":%d}`,
		strings.Join(rows, ","), len(rows), totalPages)
}

func row(id, amount string) string {
	return fmt.Sprintf(`{"id":%q,"date":"2026-01-02T03:04:05.000+00:00","activityType":"BUY","amount":%s,"currency":"USD"}`, id, amount)
}

func TestSearchActivitiesPagesAllRows(t *testing.T) {
	f := &fakeServer{pages: []string{
		page(2, row("a1", "1.5"), row("a2", "2")),
		page(2, row("a3", "3")),
	}}
	c := newTestClient(t, f)

	got, err := c.SearchActivities(context.Background())
	if err != nil {
		t.Fatalf("SearchActivities: %v", err)
	}
	wantIDs := []string{"a1", "a2", "a3"}
	if len(got) != len(wantIDs) {
		t.Fatalf("got %d rows, want %d", len(got), len(wantIDs))
	}
	for i, id := range wantIDs {
		if got[i].ID != id {
			t.Errorf("row %d: id = %q, want %q", i, got[i].ID, id)
		}
	}
}

func TestHandshakeOrder(t *testing.T) {
	f := &fakeServer{pages: []string{
		page(2, row("a1", "1")),
		page(2, row("a2", "2")),
	}}
	c := newTestClient(t, f)
	if _, err := c.SearchActivities(context.Background()); err != nil {
		t.Fatalf("SearchActivities: %v", err)
	}
	methods, _ := f.recorded()
	want := []string{"initialize", "notifications/initialized", "tools/call", "tools/call"}
	if strings.Join(methods, ",") != strings.Join(want, ",") {
		t.Fatalf("method order = %v, want %v", methods, want)
	}
}

func TestSessionIDReused(t *testing.T) {
	f := &fakeServer{pages: []string{
		page(2, row("a1", "1")),
		page(2, row("a2", "2")),
	}}
	c := newTestClient(t, f)
	if _, err := c.SearchActivities(context.Background()); err != nil {
		t.Fatalf("SearchActivities: %v", err)
	}
	methods, sessions := f.recorded()
	// The first request is initialize, which has no session yet. Every later request must carry it.
	for i := 1; i < len(methods); i++ {
		if sessions[i] != fakeSession {
			t.Errorf("request %d (%s) session = %q, want %q", i, methods[i], sessions[i], fakeSession)
		}
	}
}

func TestMissingSessionIDIsError(t *testing.T) {
	f := &fakeServer{noSession: true, pages: []string{page(1, row("a1", "1"))}}
	c := newTestClient(t, f)
	if _, err := c.SearchActivities(context.Background()); err == nil {
		t.Fatal("expected error when initialize returns no session id")
	}
}

func TestAllowlistRejectsWriteTool(t *testing.T) {
	f := &fakeServer{pages: []string{page(1, row("a1", "1"))}}
	c := newTestClient(t, f)
	_, err := c.callTool(context.Background(), fakeSession, "delete_activity", map[string]any{})
	if err == nil {
		t.Fatal("expected allowlist error for non-allowlisted tool")
	}
	if !strings.Contains(err.Error(), "delete_activity") {
		t.Errorf("error %q does not name the tool", err)
	}
	methods, _ := f.recorded()
	if len(methods) != 0 {
		t.Errorf("server recorded %d requests, want 0: %v", len(methods), methods)
	}
}

func TestSSEResponse(t *testing.T) {
	f := &fakeServer{sse: true, pages: []string{page(1, row("s1", "9.25"))}}
	c := newTestClient(t, f)
	got, err := c.SearchActivities(context.Background())
	if err != nil {
		t.Fatalf("SearchActivities over SSE: %v", err)
	}
	if len(got) != 1 || got[0].ID != "s1" {
		t.Fatalf("got %+v, want one row s1", got)
	}
}

func TestRPCErrorRedactsToken(t *testing.T) {
	f := &fakeServer{rpcErr: "bad token " + fakeToken}
	c := newTestClient(t, f)
	_, err := c.SearchActivities(context.Background())
	if err == nil {
		t.Fatal("expected RPC error")
	}
	if strings.Contains(err.Error(), fakeToken) {
		t.Errorf("error leaks token: %q", err)
	}
}

func TestIsErrorResult(t *testing.T) {
	f := &fakeServer{isError: true, pages: []string{page(1, row("a1", "1"))}}
	c := newTestClient(t, f)
	if _, err := c.SearchActivities(context.Background()); err == nil {
		t.Fatal("expected error for isError true result")
	}
}

func TestActivityDecimalNoFloat(t *testing.T) {
	var a Activity
	raw := `{"id":"x1","date":"2026-01-02T03:04:05.123+01:00","amount":31.25,"tax":6.50,"fee":null,"quantity":0.1}`
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if a.Amount == nil || !a.Amount.Equal(decimal.RequireFromString("31.25")) {
		t.Fatalf("amount = %v, want 31.25", a.Amount)
	}
	if a.Fee != nil {
		t.Errorf("fee = %v, want nil for JSON null", a.Fee)
	}
	if a.FXRate != nil {
		t.Errorf("absent fxRate = %v, want nil", a.FXRate)
	}
	if a.Date != "2026-01-02T03:04:05.123+01:00" {
		t.Errorf("date = %q, want it kept verbatim", a.Date)
	}
	sum := a.Amount.Add(*a.Tax)
	if !sum.Equal(decimal.RequireFromString("37.75")) {
		t.Errorf("amount+tax = %s, want 37.75", sum)
	}
}

func TestMissingTokenNamesOnlyVariable(t *testing.T) {
	_, err := New("https://example.invalid/mcp", "")
	if err == nil {
		t.Fatal("expected error for empty token")
	}
	if !strings.Contains(err.Error(), "token") {
		t.Errorf("error %q does not name token", err)
	}
}

func TestNonHTTPSBaseRejected(t *testing.T) {
	for _, base := range []string{"", "wealthfolio.example/mcp", "ftp://host/mcp", "https://"} {
		if _, err := New(base, fakeToken); err == nil {
			t.Errorf("New(%q) succeeded, want error", base)
		}
	}
}
