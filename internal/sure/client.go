package sure

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sure-sync/internal/config"
)

// Retry and backoff parameters (SPEC §7.2).
const (
	maxAttempts    = 6
	baseBackoff    = 500 * time.Millisecond
	maxBackoff     = 30 * time.Second
	listPageSize   = 100
	maxErrorBody   = 300
	defaultTimeout = 30 * time.Second
	apiPrefix      = "/api/v1/"
)

// APIError is returned when Sure answers with a non-2xx status. Message never
// contains the API key.
type APIError struct {
	Status  int
	Method  string
	Path    string
	Message string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("sure API %s %s: HTTP %d", e.Method, e.Path, e.Status)
	}
	return fmt.Sprintf("sure API %s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Message)
}

// Operation is one write that dry-run mode recorded instead of sending. The
// body is represented only by its SHA-256 hash, and the API key is never stored.
type Operation struct {
	Method     string
	Path       string
	BodySHA256 string
}

// Option configures a Client.
type Option func(*Client)

// WithDryRun makes every write method (Create*, Update*, Delete*) record its
// intent in DryRunOperations and return a synthetic result without sending any
// HTTP request. Reads still reach the server.
func WithDryRun(on bool) Option {
	return func(c *Client) { c.dryRun = on }
}

// WithSleep replaces time.Sleep for retry backoff and Retry-After waits. Tests
// inject a fake so they run fast.
func WithSleep(sleep func(time.Duration)) Option {
	return func(c *Client) { c.sleep = sleep }
}

// WithLimiterSleep replaces time.Sleep for rate-limit spacing only, so tests
// can observe backoff waits without rate-limit waits mixed in.
func WithLimiterSleep(sleep func(time.Duration)) Option {
	return func(c *Client) { c.limiterSleep = sleep }
}

// WithNow replaces time.Now for the rate limiter.
func WithNow(now func() time.Time) Option {
	return func(c *Client) { c.now = now }
}

// WithHTTPClient replaces the default http.Client.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) { c.http = hc }
}

// Client is a Sure REST API client. It is safe for concurrent use.
type Client struct {
	baseURL      string
	apiKey       string
	http         *http.Client
	limiter      *rateLimiter
	sleep        func(time.Duration)
	limiterSleep func(time.Duration)
	now          func() time.Time
	dryRun       bool

	mu     sync.Mutex
	dryOps []Operation
}

// New builds a Client from the resolved config. RateLimitRPS must be positive.
// The base URL is taken from SURE_BASE_URL and requests are authenticated with
// the X-Api-Key header only.
func New(cfg config.Config, opts ...Option) (*Client, error) {
	if cfg.SureBaseURL == "" {
		return nil, errors.New("sure: base URL is required")
	}
	u, err := url.Parse(cfg.SureBaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("sure: base URL must be an http or https URL with a host")
	}
	if cfg.SureAPIKey == "" {
		return nil, errors.New("sure: API key is required")
	}
	if !(cfg.RateLimitRPS > 0) {
		return nil, errors.New("sure: rate limit must be greater than 0")
	}

	c := &Client{
		baseURL:      strings.TrimRight(cfg.SureBaseURL, "/"),
		apiKey:       cfg.SureAPIKey,
		http:         &http.Client{Timeout: defaultTimeout},
		sleep:        time.Sleep,
		limiterSleep: time.Sleep,
		now:          time.Now,
	}
	for _, opt := range opts {
		opt(c)
	}
	c.limiter = newRateLimiter(cfg.RateLimitRPS, c.now, c.limiterSleep)
	return c, nil
}

// DryRunOperations returns a copy of the writes recorded in dry-run mode, in
// the order they were requested. It is empty when dry-run is off.
func (c *Client) DryRunOperations() []Operation {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Operation, len(c.dryOps))
	copy(out, c.dryOps)
	return out
}

// ---------- Accounts (read-only; sure-sync never creates accounts, SPEC §4.1) ----------

// Accounts lists every Sure account, following pagination.
func (c *Client) Accounts(ctx context.Context) ([]Account, error) {
	return listAll[Account](ctx, c, "accounts", "accounts", nil)
}

// Account fetches one Sure account by ID (GET /api/v1/accounts/{id}).
func (c *Client) Account(ctx context.Context, id string) (*Account, error) {
	var out Account
	if err := c.get(ctx, []string{"accounts", id}, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---------- Categories ----------

// Categories lists every Sure category, following pagination.
func (c *Client) Categories(ctx context.Context) ([]Category, error) {
	return listAll[Category](ctx, c, "categories", "categories", nil)
}

// CreateCategory creates a category. A nil ParentID creates a top-level category.
func (c *Client) CreateCategory(ctx context.Context, req CategoryRequest) (*Category, error) {
	var out Category
	err := c.write(ctx, http.MethodPost, []string{"categories"}, categoryEnvelope{Category: req}, &out,
		func() any { return &Category{ID: dryID(), Name: req.Name} })
	return ptrOrErr(&out, err)
}

// ---------- Tags ----------

// Tags lists every Sure tag. The spec's TagCollection (types.go, line 1434) is a
// bare JSON array with no pagination, so this is a single request.
func (c *Client) Tags(ctx context.Context) ([]Tag, error) {
	var out []Tag
	if err := c.get(ctx, []string{"tags"}, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateTag creates a tag.
func (c *Client) CreateTag(ctx context.Context, req TagRequest) (*Tag, error) {
	var out Tag
	err := c.write(ctx, http.MethodPost, []string{"tags"}, tagEnvelope{Tag: req}, &out,
		func() any { return &Tag{ID: dryID(), Name: req.Name} })
	return ptrOrErr(&out, err)
}

// ---------- Transactions & splits ----------

// CreateTransaction creates a transaction. Callers should set ExternalID so a
// retried POST dedupes on Sure's side (verified, R2).
func (c *Client) CreateTransaction(ctx context.Context, req TransactionRequest) (*Transaction, error) {
	var out Transaction
	err := c.write(ctx, http.MethodPost, []string{"transactions"}, transactionEnvelope{Transaction: newTransactionPayload(req)}, &out,
		func() any {
			return &Transaction{
				ID: dryID(), Date: req.Date, Amount: req.Amount, Currency: req.Currency,
				Nature: req.Nature, Name: req.Name, Notes: req.Notes,
			}
		})
	return ptrOrErr(&out, err)
}

// UpdateTransaction sends PATCH /api/v1/transactions/{id}.
func (c *Client) UpdateTransaction(ctx context.Context, id string, req TransactionRequest) (*Transaction, error) {
	var out Transaction
	err := c.write(ctx, http.MethodPatch, []string{"transactions", id}, transactionEnvelope{Transaction: newTransactionPayload(req)}, &out,
		func() any {
			return &Transaction{
				ID: id, Date: req.Date, Amount: req.Amount, Currency: req.Currency,
				Nature: req.Nature, Name: req.Name, Notes: req.Notes,
			}
		})
	return ptrOrErr(&out, err)
}

// DeleteTransaction sends DELETE /api/v1/transactions/{id}.
func (c *Client) DeleteTransaction(ctx context.Context, id string) error {
	return c.write(ctx, http.MethodDelete, []string{"transactions", id}, nil, nil, nil)
}

// CreateSplit sends POST /api/v1/transactions/{id}/split. The children must sum
// exactly to the parent amount; Sure enforces this. The response is the Split
// schema (spec line 92), and the returned slice is its children.
func (c *Client) CreateSplit(ctx context.Context, parentID string, lines []SplitLine) ([]Transaction, error) {
	var out Split
	body := splitBody{Split: splitPayload{Splits: newSplitLinePayloads(lines)}}
	err := c.write(ctx, http.MethodPost, []string{"transactions", parentID, "split"}, body, &out,
		func() any {
			res := Split{TransactionID: parentID, Children: make([]Transaction, 0, len(lines))}
			for _, l := range lines {
				res.Children = append(res.Children, Transaction{ID: dryID(), Amount: l.Amount, Name: l.Name})
			}
			return &res
		})
	if err != nil {
		return nil, err
	}
	return out.Children, nil
}

// UpdateSplit sends PATCH /api/v1/transactions/{id}/split with the same body as
// CreateSplit. The children must sum exactly to the parent amount. The response
// is the Split schema, and its children are the split's child transactions.
func (c *Client) UpdateSplit(ctx context.Context, parentID string, lines []SplitLine) (Split, error) {
	var out Split
	body := splitBody{Split: splitPayload{Splits: newSplitLinePayloads(lines)}}
	err := c.write(ctx, http.MethodPatch, []string{"transactions", parentID, "split"}, body, &out,
		func() any {
			res := Split{TransactionID: parentID, Children: make([]Transaction, 0, len(lines))}
			for _, l := range lines {
				res.Children = append(res.Children, Transaction{ID: dryID(), Amount: l.Amount, Name: l.Name})
			}
			return &res
		})
	if err != nil {
		return Split{}, err
	}
	return out, nil
}

// DeleteSplit sends DELETE /api/v1/transactions/{id}/split. A 404 means the
// split is already gone, so it is treated as success.
func (c *Client) DeleteSplit(ctx context.Context, parentID string) error {
	err := c.write(ctx, http.MethodDelete, []string{"transactions", parentID, "split"}, nil, nil, nil)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// ---------- Trades ----------

// CreateTrade creates an investment trade. Do not set category or notes here;
// the request type has no such fields (SPEC §4.4).
func (c *Client) CreateTrade(ctx context.Context, req TradeRequest) (*Trade, error) {
	var out Trade
	err := c.write(ctx, http.MethodPost, []string{"trades"}, tradeEnvelope{Trade: newTradePayload(req)}, &out,
		func() any {
			return &Trade{
				ID: dryID(), Date: req.Date, Type: req.Type, Qty: req.Qty, Price: req.Price,
				Amount: req.Amount, Fee: req.Fee, Currency: req.Currency,
			}
		})
	return ptrOrErr(&out, err)
}

// DeleteTrade sends DELETE /api/v1/trades/{id}.
func (c *Client) DeleteTrade(ctx context.Context, id string) error {
	return c.write(ctx, http.MethodDelete, []string{"trades", id}, nil, nil, nil)
}

// ListTrades lists the trades of one Sure account, following pagination with
// GET /api/v1/trades?account_id=...&per_page=100 (TradeCollection, openapi.yaml
// line 3317). It is a read and reaches the server even in dry-run mode. Rows
// are decoded by Trade.UnmarshalJSON: display-string money is parsed and Type
// comes from investment_activity_label. A row that does not decode fails the
// whole list (fail closed), so the caller never sees a partial or empty list.
func (c *Client) ListTrades(ctx context.Context, accountID string) ([]Trade, error) {
	if accountID == "" {
		return nil, errors.New("sure: account ID is required to list trades")
	}
	var all []Trade
	for page := 1; ; page++ {
		q := url.Values{}
		q.Set("account_id", accountID)
		q.Set("page", strconv.Itoa(page))
		q.Set("per_page", strconv.Itoa(listPageSize))

		var raw map[string]json.RawMessage
		if err := c.get(ctx, []string{"trades"}, q, &raw); err != nil {
			return nil, err
		}
		rawRows, ok := raw["trades"]
		if !ok {
			return nil, fmt.Errorf("sure API GET %strades: response has no trades key", apiPrefix)
		}
		var rows []Trade
		if err := json.Unmarshal(rawRows, &rows); err != nil {
			return nil, decodeFailure(http.MethodGet, apiPrefix+"trades", "trades", err)
		}
		all = append(all, rows...)

		var pg pagination
		if rawPg, ok := raw["pagination"]; ok {
			_ = json.Unmarshal(rawPg, &pg)
		}
		var more bool
		if pg.TotalPages > 0 {
			more = page < pg.TotalPages
		} else {
			more = len(rows) == listPageSize
		}
		if !more || len(rows) == 0 {
			return all, nil
		}
	}
}

// ListTransactions lists the transactions of one Sure account, following
// pagination with GET /api/v1/transactions?account_id=...&per_page=100. It is a
// read and reaches the server even in dry-run mode. Sure stores deposit and
// withdrawal trades as transactions, so the duplicate-trade guard reads them
// here. A row that does not decode fails the whole list (fail closed).
func (c *Client) ListTransactions(ctx context.Context, accountID string) ([]Transaction, error) {
	if accountID == "" {
		return nil, errors.New("sure: account ID is required to list transactions")
	}
	return listAll[Transaction](ctx, c, "transactions", "transactions", url.Values{"account_id": {accountID}})
}

// ListValuations lists the valuations of one Sure account, following
// pagination with GET /api/v1/valuations?account_id=...&per_page=100. It is a
// read and reaches the server even in dry-run mode. A row that does not decode
// fails the whole list (fail closed).
func (c *Client) ListValuations(ctx context.Context, accountID string) ([]Valuation, error) {
	if accountID == "" {
		return nil, errors.New("sure: account ID is required to list valuations")
	}
	return listAll[Valuation](ctx, c, "valuations", "valuations", url.Values{"account_id": {accountID}})
}

// ---------- Valuations (no delete endpoint exists) ----------

// CreateValuation sends POST /api/v1/valuations. The top-level "upsert" key is
// sent only when req.Upsert is true.
func (c *Client) CreateValuation(ctx context.Context, req ValuationRequest) (*Valuation, error) {
	var out Valuation
	body := valuationEnvelope{
		Valuation: valuationPayload{
			AccountID: req.AccountID, Amount: MoneyString(req.Amount), Date: req.Date, Notes: req.Notes,
		},
		Upsert: req.Upsert,
	}
	err := c.write(ctx, http.MethodPost, []string{"valuations"}, body, &out,
		func() any { return &Valuation{ID: dryID(), Date: req.Date, Amount: req.Amount} })
	return ptrOrErr(&out, err)
}

// UpdateValuation sends PATCH /api/v1/valuations/{id}. Amount and date are always
// sent together, because Sure returns 422 when either one is missing, so an
// empty date is rejected before any request is made. AccountID and Upsert are
// not part of the update body.
func (c *Client) UpdateValuation(ctx context.Context, id string, req ValuationRequest) (Valuation, error) {
	if req.Date == "" {
		return Valuation{}, errors.New("sure: valuation date is required for update")
	}
	var out Valuation
	body := valuationUpdateEnvelope{
		Valuation: valuationUpdatePayload{Amount: MoneyString(req.Amount), Date: req.Date, Notes: req.Notes},
	}
	err := c.write(ctx, http.MethodPatch, []string{"valuations", id}, body, &out,
		func() any { return &Valuation{ID: id, Date: req.Date, Amount: req.Amount} })
	if err != nil {
		return Valuation{}, err
	}
	return out, nil
}

// ---------- HTTP plumbing ----------

// write routes a mutating request through dry-run or the network. synth builds
// the synthetic result returned in dry-run mode; it may be nil when out is nil.
func (c *Client) write(ctx context.Context, method string, segs []string, body any, out any, synth func() any) error {
	path := apiPrefix + joinSegs(segs)
	raw, err := marshalBody(body)
	if err != nil {
		return err
	}
	if c.dryRun {
		c.recordDryRun(method, path, raw)
		if out != nil && synth != nil {
			setResult(out, synth())
		}
		return nil
	}
	return c.do(ctx, method, path, nil, raw, out)
}

// get performs a read. Reads go through even in dry-run mode.
func (c *Client) get(ctx context.Context, segs []string, query url.Values, out any) error {
	return c.do(ctx, http.MethodGet, apiPrefix+joinSegs(segs), query, nil, out)
}

// do sends one logical request with rate limiting and retry. Retries happen only
// on an explicit 429 or 5xx status, for every method. Network errors are not
// retried.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body []byte, out any) error {
	endpoint := c.baseURL + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := c.limiter.wait(); err != nil {
			return err
		}

		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
		if err != nil {
			return fmt.Errorf("sure API %s %s: build request failed", method, path)
		}
		req.Header.Set("X-Api-Key", c.apiKey)
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := c.http.Do(req)
		if err != nil {
			// Transport errors are not retried: a POST whose response was lost
			// may have been applied. The message is redacted defensively.
			return fmt.Errorf("sure API %s %s: request failed: %s", method, path, c.redact(err.Error()))
		}
		respBody, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("sure API %s %s: read response failed", method, path)
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if out == nil || len(bytes.TrimSpace(respBody)) == 0 {
				return nil
			}
			if err := json.Unmarshal(respBody, out); err != nil {
				return decodeFailure(method, path, "response", err)
			}
			return nil
		}

		lastErr = &APIError{
			Status:  resp.StatusCode,
			Method:  method,
			Path:    path,
			Message: c.errorMessage(respBody),
		}
		retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		if !retryable || attempt == maxAttempts {
			return lastErr
		}

		wait := backoffFor(attempt)
		if resp.StatusCode == http.StatusTooManyRequests {
			if ra, ok := parseRetryAfter(resp.Header.Get("Retry-After")); ok {
				wait = ra
			}
		}
		c.sleep(wait)
	}
	return lastErr
}

// decodeFailure builds the error for a 2xx body that could not be decoded. A
// DecodeError is wrapped, so the field name is kept; other JSON errors are not,
// because their text can quote part of the body.
func decodeFailure(method, path, what string, err error) error {
	var de *DecodeError
	if errors.As(err, &de) {
		return fmt.Errorf("sure API %s %s: decode %s failed: %w", method, path, what, de)
	}
	return fmt.Errorf("sure API %s %s: decode %s failed", method, path, what)
}

// errorMessage returns the response body only when it is valid JSON, truncated
// to maxErrorBody characters, with the API key removed.
func (c *Client) errorMessage(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return ""
	}
	msg := string(trimmed)
	if r := []rune(msg); len(r) > maxErrorBody {
		msg = string(r[:maxErrorBody]) + "..."
	}
	return c.redact(msg)
}

func (c *Client) redact(s string) string {
	if c.apiKey == "" {
		return s
	}
	return strings.ReplaceAll(s, c.apiKey, "[redacted]")
}

func (c *Client) recordDryRun(method, path string, body []byte) {
	sum := sha256.Sum256(body)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dryOps = append(c.dryOps, Operation{
		Method:     method,
		Path:       path,
		BodySHA256: hex.EncodeToString(sum[:]),
	})
}

// listAll pages through a list endpoint with per_page=100. It accepts the
// envelope {"<key>": [...], "pagination": {"total_pages": n}} (shape assumed).
// filter holds extra query parameters, such as account_id; it may be nil.
func listAll[T any](ctx context.Context, c *Client, resource, key string, filter url.Values) ([]T, error) {
	var all []T
	for page := 1; ; page++ {
		q := url.Values{}
		for k, vs := range filter {
			for _, v := range vs {
				q.Add(k, v)
			}
		}
		q.Set("page", strconv.Itoa(page))
		q.Set("per_page", strconv.Itoa(listPageSize))

		var raw map[string]json.RawMessage
		if err := c.get(ctx, []string{resource}, q, &raw); err != nil {
			return nil, err
		}
		var items []T
		if rawItems, ok := raw[key]; ok {
			if err := json.Unmarshal(rawItems, &items); err != nil {
				return nil, decodeFailure(http.MethodGet, apiPrefix+resource, key, err)
			}
		}
		all = append(all, items...)

		var pg pagination
		if rawPg, ok := raw["pagination"]; ok {
			_ = json.Unmarshal(rawPg, &pg)
		}
		var more bool
		if pg.TotalPages > 0 {
			more = page < pg.TotalPages
		} else {
			more = len(items) == listPageSize
		}
		if !more || len(items) == 0 {
			return all, nil
		}
	}
}

// rateLimiter is a minimal token bucket that spaces requests at a fixed
// interval (1/RPS). It is injectable through clock and sleep.
type rateLimiter struct {
	interval time.Duration
	now      func() time.Time
	sleep    func(time.Duration)

	mu   sync.Mutex
	next time.Time
}

func newRateLimiter(rps float64, now func() time.Time, sleep func(time.Duration)) *rateLimiter {
	return &rateLimiter{
		interval: time.Duration(float64(time.Second) / rps),
		now:      now,
		sleep:    sleep,
	}
}

// wait reserves the next send slot and sleeps until it arrives.
func (r *rateLimiter) wait() error {
	r.mu.Lock()
	now := r.now()
	slot := r.next
	if slot.Before(now) {
		slot = now
	}
	r.next = slot.Add(r.interval)
	r.mu.Unlock()

	if d := slot.Sub(now); d > 0 {
		r.sleep(d)
	}
	return nil
}

// backoffFor returns the wait after the given failed attempt (1-based):
// base * 2^(attempt-1), capped at maxBackoff.
func backoffFor(attempt int) time.Duration {
	d := baseBackoff
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= maxBackoff {
			return maxBackoff
		}
	}
	return d
}

// parseRetryAfter reads a Retry-After header given in seconds.
func parseRetryAfter(v string) (time.Duration, bool) {
	secs, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || secs < 0 {
		return 0, false
	}
	return time.Duration(secs) * time.Second, true
}

// ---------- small helpers ----------

// joinSegs escapes each path segment and joins them with "/", so no double
// slashes appear and IDs cannot inject path components.
func joinSegs(segs []string) string {
	esc := make([]string, len(segs))
	for i, s := range segs {
		esc[i] = url.PathEscape(s)
	}
	return strings.Join(esc, "/")
}

func marshalBody(v any) ([]byte, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("sure: encode request body failed: %w", err)
	}
	return b, nil
}

var dryCounter atomic.Int64

// dryID returns a synthetic ID for dry-run results. It is unique per process.
func dryID() string {
	return "dry-run-" + strconv.FormatInt(dryCounter.Add(1), 10)
}

// setResult copies a synthetic result into out, which must be a pointer of the
// same type as synth.
func setResult(out any, synth any) {
	b, err := json.Marshal(synth)
	if err != nil {
		return
	}
	_ = json.Unmarshal(b, out)
}

func ptrOrErr[T any](v *T, err error) (*T, error) {
	if err != nil {
		return nil, err
	}
	return v, nil
}
