// Package wealthfolio is a read-only MCP client for Wealthfolio's /mcp endpoint.
// It speaks Streamable HTTP and only ever calls allowlisted read tools.
package wealthfolio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

const (
	protocolVersion      = "2025-03-26"
	clientName           = "sure-sync"
	searchActivitiesTool = "search_activities"
	defaultPageSize      = 200
	maxPageSize          = 200
	maxResponseBytes     = 64 << 20
	sessionHeader        = "Mcp-Session-Id"
)

// allowedTools lists the only tools this client may call. Writes are never listed.
var allowedTools = map[string]bool{"search_activities": true}

// Client is a read-only MCP client. It is safe for concurrent use.
type Client struct {
	endpoint   string
	token      string
	httpClient *http.Client
	pageSize   int
	nextID     atomic.Int64
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient sets the HTTP client. A nil value is ignored.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) {
		if h != nil {
			c.httpClient = h
		}
	}
}

// WithPageSize sets the page size. Values below 1 select the default, and
// values above 200 are clamped to 200.
func WithPageSize(n int) Option {
	return func(c *Client) {
		switch {
		case n < 1:
			c.pageSize = defaultPageSize
		case n > maxPageSize:
			c.pageSize = maxPageSize
		default:
			c.pageSize = n
		}
	}
}

// New builds a Client for the MCP endpoint at baseURL, authenticated with a bearer token.
// Errors never include the URL or the token.
func New(baseURL, token string, opts ...Option) (*Client, error) {
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("wealthfolio: token must be non-empty")
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, errors.New("wealthfolio: base URL is not a valid URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "https" && scheme != "http") || u.Host == "" {
		return nil, errors.New("wealthfolio: base URL must be an absolute http or https URL with a host")
	}
	c := &Client{
		endpoint:   baseURL,
		token:      token,
		httpClient: &http.Client{Timeout: 60 * time.Second},
		pageSize:   defaultPageSize,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

// SearchActivities runs the MCP handshake and then reads every page of
// search_activities, returning the rows in the order received.
func (c *Client) SearchActivities(ctx context.Context) ([]Activity, error) {
	session, err := c.handshake(ctx)
	if err != nil {
		return nil, err
	}
	var rows []Activity
	for page := 1; ; page++ {
		raw, err := c.callTool(ctx, session, searchActivitiesTool, map[string]any{
			"page":     page,
			"pageSize": c.pageSize,
		})
		if err != nil {
			return nil, err
		}
		var p struct {
			Activities []Activity `json:"activities"`
			TotalPages int        `json:"totalPages"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, errors.New("wealthfolio: tools/call search_activities: malformed structuredContent")
		}
		if p.Activities == nil {
			return nil, errors.New("wealthfolio: tools/call search_activities: structuredContent has no activities array")
		}
		rows = append(rows, p.Activities...)
		// An empty page ends the loop too, so a server that reports too many pages cannot loop forever.
		if page >= p.TotalPages || len(p.Activities) == 0 {
			break
		}
	}
	return rows, nil
}

// handshake runs initialize and notifications/initialized and returns the session id.
func (c *Client) handshake(ctx context.Context) (string, error) {
	hdr, _, err := c.send(ctx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": clientName, "version": "0.0.0"},
	}, "")
	if err != nil {
		return "", err
	}
	session := hdr.Get(sessionHeader)
	if session == "" {
		return "", errors.New("wealthfolio: initialize returned no session id")
	}
	if _, _, err := c.send(ctx, "notifications/initialized", nil, session); err != nil {
		return "", err
	}
	return session, nil
}

// callTool refuses tools that are not allowlisted before any request is sent,
// then returns the structuredContent of the result.
func (c *Client) callTool(ctx context.Context, session, name string, args map[string]any) (json.RawMessage, error) {
	if !allowedTools[name] {
		return nil, fmt.Errorf("wealthfolio: tool %q is not on the read allowlist", name)
	}
	_, rpc, err := c.send(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	}, session)
	if err != nil {
		return nil, err
	}
	var result struct {
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	if err := json.Unmarshal(rpc.Result, &result); err != nil {
		return nil, errors.New("wealthfolio: tools/call result is malformed")
	}
	if result.IsError {
		return nil, fmt.Errorf("wealthfolio: tools/call %s returned isError", name)
	}
	if len(result.StructuredContent) == 0 || string(result.StructuredContent) == "null" {
		return nil, fmt.Errorf("wealthfolio: tools/call %s result has no structuredContent", name)
	}
	return result.StructuredContent, nil
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code int `json:"code"`
	} `json:"error,omitempty"`
}

// send posts one JSON-RPC message. Notifications (method prefix "notifications/")
// get no id and no body back. Errors carry the method and status or code only.
func (c *Client) send(ctx context.Context, method string, params any, session string) (http.Header, *rpcResponse, error) {
	req := rpcRequest{JSONRPC: "2.0", Method: method, Params: params}
	notify := strings.HasPrefix(method, "notifications/")
	if !notify {
		id := c.nextID.Add(1)
		req.ID = &id
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, nil, fmt.Errorf("wealthfolio: encode %s request", method)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, nil, fmt.Errorf("wealthfolio: build %s request", method)
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.token)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	if session != "" {
		httpReq.Header.Set(sessionHeader, session)
		httpReq.Header.Set("MCP-Protocol-Version", protocolVersion)
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, nil, transportError(method, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
		return nil, nil, fmt.Errorf("wealthfolio: %s returned HTTP %d", method, resp.StatusCode)
	}
	if notify {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
		return resp.Header, nil, nil
	}

	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("wealthfolio: %s response could not be read", method)
	}
	if len(payload) > maxResponseBytes {
		return nil, nil, fmt.Errorf("wealthfolio: %s response is too large", method)
	}
	rpc, err := decodeRPC(resp.Header.Get("Content-Type"), payload)
	if err != nil {
		return nil, nil, fmt.Errorf("wealthfolio: %s: %s", method, err)
	}
	if rpc.Error != nil {
		return nil, nil, fmt.Errorf("wealthfolio: %s returned JSON-RPC error code %d", method, rpc.Error.Code)
	}
	return resp.Header, rpc, nil
}

// decodeRPC parses a JSON or SSE body into a JSON-RPC response. Its errors are
// fixed strings so they never echo the body.
func decodeRPC(contentType string, payload []byte) (*rpcResponse, error) {
	mediaType, _, _ := mime.ParseMediaType(contentType)
	var data []byte
	switch mediaType {
	case "application/json":
		data = payload
	case "text/event-stream":
		data = lastSSEObject(payload)
		if data == nil {
			return nil, errors.New("stream has no JSON data event")
		}
	default:
		return nil, errors.New("unexpected response content type")
	}
	var rpc rpcResponse
	if err := json.Unmarshal(data, &rpc); err != nil {
		return nil, errors.New("malformed JSON-RPC response")
	}
	return &rpc, nil
}

// lastSSEObject returns the payload of the last "data:" line that holds a JSON object, or nil.
func lastSSEObject(payload []byte) []byte {
	var last []byte
	for _, line := range bytes.Split(payload, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if len(data) > 0 && data[0] == '{' && json.Valid(data) {
			last = data
		}
	}
	return last
}

// transportError reports a failed request without the URL or the underlying
// network address, which can reveal the host.
func transportError(method string, err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("wealthfolio: %s was canceled", method)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("wealthfolio: %s timed out", method)
	default:
		return fmt.Errorf("wealthfolio: %s request failed", method)
	}
}
