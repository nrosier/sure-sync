package syncer

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"sure-sync/internal/actual"
	"sure-sync/internal/config"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
)

// Synthetic values only. The Sure ids below are fake UUIDs for the httptest mock.
const (
	integAPIKey         = "test-key-not-real"
	integStartDate      = "2026-01-01"
	integRateLimitRPS   = 100000.0
	integSureAccountA   = "5a5a5a5a-0000-4000-8000-00000000000a"
	integSureAccountB   = "5a5a5a5a-0000-4000-8000-00000000000b"
	integActualAccountA = "acc-1"
	integActualAccountB = "acc-2"
	integFixturePath    = "testdata/integration/budget.json"
	integExpenseID      = "txn-expense-1"
	integIncomeID       = "txn-income-1"
)

// integSeedAccounts are the Sure accounts the mock starts with. The engine
// requires every mapped account to exist in the Sure account list.
var integSeedAccounts = []sure.Account{
	{ID: integSureAccountA, Name: "Test Checking", AccountType: "depository", Currency: "EUR"},
	{ID: integSureAccountB, Name: "Test Savings", AccountType: "depository", Currency: "EUR"},
}

// integMutation is one POST, PATCH, PUT or DELETE the mock received.
type integMutation struct {
	method string
	path   string
}

type integCategory struct {
	id       string
	name     string
	parentID string
}

type integValuation struct {
	id        string
	accountID string
	date      string
	notes     string
	amount    decimal.Decimal
}

type integTx struct {
	id                string
	accountID         string
	date              string
	currency          string
	nature            string
	name              string
	notes             string
	categoryID        string
	tagIDs            []string
	transferAccountID string
	externalID        string
	parentID          string
	amount            decimal.Decimal
}

// integTxWire is the transaction body the client sends on POST and PATCH.
type integTxWire struct {
	AccountID         string   `json:"account_id"`
	Date              string   `json:"date"`
	Amount            string   `json:"amount"`
	Name              string   `json:"name"`
	Nature            string   `json:"nature"`
	CategoryID        string   `json:"category_id"`
	TagIDs            []string `json:"tag_ids"`
	Notes             string   `json:"notes"`
	Currency          string   `json:"currency"`
	ExternalID        string   `json:"external_id"`
	TransferAccountID string   `json:"transfer_account_id"`
}

// integSureMock is a stateful httptest handler for the Sure v1 paths the engine
// calls. It behaves like Sure: a POST with a known external_id returns the
// existing record unchanged, PATCH updates, and DELETE removes.
type integSureMock struct {
	mu         sync.Mutex
	seq        int
	accounts   []sure.Account
	categories []*integCategory
	tags       []sure.Tag
	valuations map[string]*integValuation
	txs        map[string]*integTx
	trades     map[string]*integTrade
	mutations  []integMutation
}

func newIntegSureMock(accounts []sure.Account) *integSureMock {
	return &integSureMock{
		accounts:   append([]sure.Account(nil), accounts...),
		valuations: map[string]*integValuation{},
		txs:        map[string]*integTx{},
		trades:     map[string]*integTrade{},
	}
}

func integMutating(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete:
		return true
	}
	return false
}

func (m *integSureMock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Api-Key") != integAPIKey {
		integWriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		integWriteError(w, http.StatusBadRequest, "read body failed")
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/v1/")
	if !ok {
		http.NotFound(w, r)
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if integMutating(r.Method) {
		m.mutations = append(m.mutations, integMutation{method: r.Method, path: r.URL.Path})
	}

	segs := strings.Split(rest, "/")
	get := r.Method == http.MethodGet
	post := r.Method == http.MethodPost
	patch := r.Method == http.MethodPatch
	del := r.Method == http.MethodDelete

	switch {
	case len(segs) == 1 && segs[0] == "accounts" && get:
		m.listAccounts(w)
	case len(segs) == 1 && segs[0] == "categories" && get:
		m.listCategories(w)
	case len(segs) == 1 && segs[0] == "categories" && post:
		m.createCategory(w, body)
	case len(segs) == 1 && segs[0] == "tags" && get:
		m.listTags(w)
	case len(segs) == 1 && segs[0] == "tags" && post:
		m.createTag(w, body)
	case len(segs) == 1 && segs[0] == "valuations" && get:
		m.listValuations(w, r.URL.Query().Get("account_id"))
	case len(segs) == 1 && segs[0] == "trades" && get:
		m.listTrades(w, r.URL.Query().Get("account_id"))
	case len(segs) == 1 && segs[0] == "trades" && post:
		m.createTrade(w, body)
	case len(segs) == 1 && segs[0] == "transactions" && get:
		m.listTransactions(w, r.URL.Query().Get("account_id"))
	case len(segs) == 1 && segs[0] == "valuations" && post:
		m.createValuation(w, body)
	case len(segs) == 2 && segs[0] == "valuations" && patch:
		m.updateValuation(w, segs[1], body)
	case len(segs) == 1 && segs[0] == "transactions" && post:
		m.createTransaction(w, body)
	case len(segs) == 2 && segs[0] == "transactions" && patch:
		m.updateTransaction(w, segs[1], body)
	case len(segs) == 2 && segs[0] == "transactions" && del:
		m.deleteTransaction(w, segs[1])
	case len(segs) == 3 && segs[0] == "transactions" && segs[2] == "split" && post:
		m.writeSplit(w, segs[1], body, false)
	case len(segs) == 3 && segs[0] == "transactions" && segs[2] == "split" && patch:
		m.writeSplit(w, segs[1], body, true)
	case len(segs) == 3 && segs[0] == "transactions" && segs[2] == "split" && del:
		m.deleteSplit(w, segs[1])
	default:
		http.NotFound(w, r)
	}
}

// nextID returns a fake UUID. The caller must hold m.mu.
func (m *integSureMock) nextID() string {
	m.seq++
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", m.seq)
}

func (m *integSureMock) knownAccount(id string) bool {
	for _, a := range m.accounts {
		if a.ID == id {
			return true
		}
	}
	return false
}

func (m *integSureMock) listAccounts(w http.ResponseWriter) {
	integWriteJSON(w, http.StatusOK, map[string]any{
		"accounts":   m.accounts,
		"pagination": map[string]int{"total_pages": 1},
	})
}

func (m *integSureMock) category(id string) *integCategory {
	for _, c := range m.categories {
		if c.id == id {
			return c
		}
	}
	return nil
}

func (m *integSureMock) categoryJSON(c *integCategory) map[string]any {
	var parent any
	if p := m.category(c.parentID); p != nil {
		parent = map[string]any{"id": p.id, "name": p.name}
	}
	return map[string]any{"id": c.id, "name": c.name, "parent": parent}
}

func (m *integSureMock) listCategories(w http.ResponseWriter) {
	items := make([]map[string]any, 0, len(m.categories))
	for _, c := range m.categories {
		items = append(items, m.categoryJSON(c))
	}
	integWriteJSON(w, http.StatusOK, map[string]any{
		"categories": items,
		"pagination": map[string]int{"total_pages": 1},
	})
}

func (m *integSureMock) createCategory(w http.ResponseWriter, body []byte) {
	var env struct {
		Category struct {
			Name     string  `json:"name"`
			ParentID *string `json:"parent_id"`
		} `json:"category"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		integWriteError(w, http.StatusBadRequest, "invalid body")
		return
	}
	// Sure rejects a second category whose name matches an existing one
	// (case-insensitive) within the family.
	for _, existing := range m.categories {
		if strings.EqualFold(existing.name, env.Category.Name) {
			integWriteError(w, http.StatusUnprocessableEntity, "name has already been taken")
			return
		}
	}
	c := &integCategory{id: m.nextID(), name: env.Category.Name}
	if pid := env.Category.ParentID; pid != nil {
		if m.category(*pid) == nil {
			integWriteError(w, http.StatusUnprocessableEntity, "unknown parent category")
			return
		}
		c.parentID = *pid
	}
	m.categories = append(m.categories, c)
	integWriteJSON(w, http.StatusCreated, m.categoryJSON(c))
}

func (m *integSureMock) listTags(w http.ResponseWriter) {
	integWriteJSON(w, http.StatusOK, append([]sure.Tag{}, m.tags...))
}

func (m *integSureMock) createTag(w http.ResponseWriter, body []byte) {
	var env struct {
		Tag struct {
			Name string `json:"name"`
		} `json:"tag"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		integWriteError(w, http.StatusBadRequest, "invalid body")
		return
	}
	tag := sure.Tag{ID: m.nextID(), Name: env.Tag.Name}
	m.tags = append(m.tags, tag)
	integWriteJSON(w, http.StatusCreated, tag)
}

// integDisplay renders a value the way Sure displays money: a currency sign,
// comma thousands separators, two places, and a leading minus ("-€1,234.50").
func integDisplay(d decimal.Decimal, currency string) string {
	sign := ""
	if d.IsNegative() {
		sign = "-"
		d = d.Neg()
	}
	sym := map[string]string{"EUR": "€", "USD": "$"}[currency]
	whole, frac, _ := strings.Cut(d.StringFixed(2), ".")
	var b strings.Builder
	for i, r := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return sign + sym + b.String() + "." + frac
}

// integValuationJSON renders a valuation as Sure does: amount is a display
// string with no machine decimal field.
func integValuationJSON(v *integValuation) map[string]any {
	return map[string]any{
		"id": v.id, "date": v.date, "amount": integDisplay(v.amount, "EUR"), "currency": "EUR",
		"kind": "reconciliation", "notes": v.notes, "account": map[string]any{"id": v.accountID},
	}
}

func (m *integSureMock) listValuations(w http.ResponseWriter, accountID string) {
	out := []map[string]any{}
	for _, v := range m.valuations {
		if v.accountID == accountID {
			out = append(out, integValuationJSON(v))
		}
	}
	integWriteJSON(w, http.StatusOK, map[string]any{"valuations": out, "pagination": map[string]int{"total_pages": 1}})
}

// integTrade is a trade the mock holds. Deposits and withdrawals are stored as
// transactions instead, as Sure does.
type integTrade struct {
	id, accountID, date, label, ticker, currency string
	qty, price, amount, fee                      decimal.Decimal
}

// integTradeJSON renders a trade as Sure does: money as display strings, qty as
// a plain decimal, fee_decimal as the only machine field, no "type" key, and the
// activity in investment_activity_label.
func integTradeJSON(t *integTrade) map[string]any {
	return map[string]any{
		"id": t.id, "date": t.date, "currency": t.currency, "notes": nil,
		"qty": t.qty.String(), "price": integDisplay(t.price, t.currency),
		"amount": integDisplay(t.amount, t.currency), "fee": integDisplay(t.fee, t.currency),
		"fee_decimal": t.fee.String(), "investment_activity_label": t.label,
		"account":  map[string]any{"id": t.accountID, "name": "Test", "account_type": "investment"},
		"security": map[string]any{"id": "sec-" + t.ticker, "ticker": t.ticker},
	}
}

func (m *integSureMock) listTrades(w http.ResponseWriter, accountID string) {
	out := []map[string]any{}
	for _, t := range m.trades {
		if t.accountID == accountID {
			out = append(out, integTradeJSON(t))
		}
	}
	integWriteJSON(w, http.StatusOK, map[string]any{"trades": out, "pagination": map[string]int{"total_pages": 1}})
}

func (m *integSureMock) listTransactions(w http.ResponseWriter, accountID string) {
	out := []map[string]any{}
	for _, t := range m.txs {
		if t.accountID == accountID {
			out = append(out, m.txJSON(t))
		}
	}
	integWriteJSON(w, http.StatusOK, map[string]any{"transactions": out, "pagination": map[string]int{"total_pages": 1}})
}

// createTrade stores a trade. A deposit or withdrawal becomes a transaction
// with no external_id and is answered with a trade-shaped body, as Sure does.
func (m *integSureMock) createTrade(w http.ResponseWriter, body []byte) {
	var env struct {
		Trade struct {
			AccountID string `json:"account_id"`
			Date      string `json:"date"`
			Type      string `json:"type"`
			Qty       string `json:"qty"`
			Price     string `json:"price"`
			Amount    string `json:"amount"`
			Fee       string `json:"fee"`
			Currency  string `json:"currency"`
			Ticker    string `json:"ticker"`
		} `json:"trade"`
	}
	if err := json.Unmarshal(body, &env); err != nil || !m.knownAccount(env.Trade.AccountID) {
		integWriteError(w, http.StatusUnprocessableEntity, "invalid trade")
		return
	}
	req := env.Trade
	dec := func(s string) decimal.Decimal {
		d, err := decimal.NewFromString(s)
		if err != nil {
			return decimal.Zero
		}
		return d
	}
	if req.Type == sure.TradeDeposit || req.Type == sure.TradeWithdrawal {
		nature := sure.NatureIncome
		if req.Type == sure.TradeWithdrawal {
			nature = sure.NatureExpense
		}
		tx := &integTx{
			id: m.nextID(), accountID: req.AccountID, date: req.Date, currency: req.Currency,
			nature: nature, name: "cash", amount: dec(req.Amount),
		}
		m.txs[tx.id] = tx
		integWriteJSON(w, http.StatusCreated, map[string]any{
			"id": tx.id, "date": tx.date, "amount": integDisplay(tx.amount.Neg(), tx.currency), "currency": tx.currency,
		})
		return
	}
	if req.Ticker == "" {
		integWriteError(w, http.StatusUnprocessableEntity, "security required")
		return
	}
	label := strings.ToUpper(req.Type[:1]) + req.Type[1:]
	qty, price := dec(req.Qty), dec(req.Price)
	amount := qty.Mul(price)
	if req.Type != sure.TradeBuy && req.Type != sure.TradeSell {
		amount = dec(req.Amount)
	}
	t := &integTrade{
		id: m.nextID(), accountID: req.AccountID, date: req.Date, label: label, ticker: req.Ticker,
		currency: req.Currency, qty: qty, price: price, amount: amount, fee: dec(req.Fee),
	}
	m.trades[t.id] = t
	integWriteJSON(w, http.StatusCreated, integTradeJSON(t))
}

func (m *integSureMock) createValuation(w http.ResponseWriter, body []byte) {
	var env struct {
		Valuation struct {
			AccountID string `json:"account_id"`
			Amount    string `json:"amount"`
			Date      string `json:"date"`
			Notes     string `json:"notes"`
		} `json:"valuation"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		integWriteError(w, http.StatusBadRequest, "invalid body")
		return
	}
	amount, err := decimal.NewFromString(env.Valuation.Amount)
	if err != nil || !m.knownAccount(env.Valuation.AccountID) {
		integWriteError(w, http.StatusUnprocessableEntity, "invalid valuation")
		return
	}
	v := &integValuation{
		id: m.nextID(), accountID: env.Valuation.AccountID, date: env.Valuation.Date,
		notes: env.Valuation.Notes, amount: amount,
	}
	m.valuations[v.id] = v
	integWriteJSON(w, http.StatusCreated, integValuationJSON(v))
}

func (m *integSureMock) updateValuation(w http.ResponseWriter, id string, body []byte) {
	v, ok := m.valuations[id]
	if !ok {
		integWriteError(w, http.StatusNotFound, "valuation not found")
		return
	}
	var env struct {
		Valuation struct {
			Amount string `json:"amount"`
			Date   string `json:"date"`
		} `json:"valuation"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		integWriteError(w, http.StatusBadRequest, "invalid body")
		return
	}
	amount, err := decimal.NewFromString(env.Valuation.Amount)
	if err != nil {
		integWriteError(w, http.StatusUnprocessableEntity, "invalid valuation")
		return
	}
	v.amount = amount
	v.date = env.Valuation.Date
	integWriteJSON(w, http.StatusOK, integValuationJSON(v))
}

// txJSON renders a transaction the way Sure does. amount_decimal is required by
// the client's Transaction decoder.
func (m *integSureMock) txJSON(t *integTx) map[string]any {
	var cat, parent any
	if t.categoryID != "" {
		cat = map[string]any{"id": t.categoryID, "name": ""}
	}
	if t.parentID != "" {
		parent = map[string]any{"id": t.parentID, "name": ""}
	}
	var ext any
	if t.externalID != "" {
		ext = t.externalID
	}
	return map[string]any{
		"id":             t.id,
		"date":           t.date,
		"amount":         integDisplay(t.amount, t.currency),
		"amount_decimal": t.amount.StringFixed(2),
		"currency":       t.currency,
		"nature":         t.nature,
		"classification": t.nature,
		"name":           t.name,
		"notes":          t.notes,
		"external_id":    ext,
		"account":        map[string]any{"id": t.accountID},
		"category":       cat,
		"tags":           []any{},
		"excluded":       false,
		"transfer":       nil,
		"parent":         parent,
	}
}

// applyTx copies the request fields onto t. external_id is never changed here,
// because Sure sets it only on create.
func (m *integSureMock) applyTx(t *integTx, req integTxWire, amount decimal.Decimal) {
	t.accountID = req.AccountID
	t.date = req.Date
	t.amount = amount
	t.name = req.Name
	t.nature = req.Nature
	t.categoryID = req.CategoryID
	t.tagIDs = req.TagIDs
	t.notes = req.Notes
	t.currency = req.Currency
	t.transferAccountID = req.TransferAccountID
}

func (m *integSureMock) createTransaction(w http.ResponseWriter, body []byte) {
	var env struct {
		Transaction integTxWire `json:"transaction"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		integWriteError(w, http.StatusBadRequest, "invalid body")
		return
	}
	req := env.Transaction
	// Sure dedupes a replayed POST on external_id and returns the existing
	// record without changing it.
	if req.ExternalID != "" {
		for _, existing := range m.txs {
			if existing.externalID == req.ExternalID {
				integWriteJSON(w, http.StatusOK, m.txJSON(existing))
				return
			}
		}
	}
	amount, err := decimal.NewFromString(req.Amount)
	if err != nil || !m.knownAccount(req.AccountID) {
		integWriteError(w, http.StatusUnprocessableEntity, "invalid transaction")
		return
	}
	if req.Nature != sure.NatureIncome && req.Nature != sure.NatureExpense {
		integWriteError(w, http.StatusUnprocessableEntity, "invalid nature")
		return
	}
	if integBlankName(req) {
		integWriteJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error": "validation_failed", "message": "Transaction could not be created",
			"errors": []string{"Name can't be blank"},
		})
		return
	}
	t := &integTx{id: m.nextID(), externalID: req.ExternalID}
	m.applyTx(t, req, amount)
	m.txs[t.id] = t
	integWriteJSON(w, http.StatusCreated, m.txJSON(t))
}

// integBlankName reports whether live Sure would reject the request with
// "Name can't be blank". Transfer legs are named by Sure itself, so only a
// request without a transfer link needs a name.
func integBlankName(req integTxWire) bool {
	return strings.TrimSpace(req.Name) == "" && req.TransferAccountID == ""
}

func (m *integSureMock) updateTransaction(w http.ResponseWriter, id string, body []byte) {
	t, ok := m.txs[id]
	if !ok {
		integWriteError(w, http.StatusNotFound, "transaction not found")
		return
	}
	var env struct {
		Transaction integTxWire `json:"transaction"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		integWriteError(w, http.StatusBadRequest, "invalid body")
		return
	}
	amount, err := decimal.NewFromString(env.Transaction.Amount)
	if err != nil || !m.knownAccount(env.Transaction.AccountID) {
		integWriteError(w, http.StatusUnprocessableEntity, "invalid transaction")
		return
	}
	m.applyTx(t, env.Transaction, amount)
	integWriteJSON(w, http.StatusOK, m.txJSON(t))
}

// removeChildren deletes every split child of parentID. The caller must hold m.mu.
func (m *integSureMock) removeChildren(parentID string) {
	for id, t := range m.txs {
		if t.parentID == parentID {
			delete(m.txs, id)
		}
	}
}

func (m *integSureMock) deleteTransaction(w http.ResponseWriter, id string) {
	if _, ok := m.txs[id]; !ok {
		integWriteError(w, http.StatusNotFound, "transaction not found")
		return
	}
	delete(m.txs, id)
	m.removeChildren(id)
	w.WriteHeader(http.StatusNoContent)
}

// writeSplit creates or replaces the children of a split parent. The children
// must sum exactly to the parent amount, as Sure enforces.
func (m *integSureMock) writeSplit(w http.ResponseWriter, parentID string, body []byte, replace bool) {
	parent, ok := m.txs[parentID]
	if !ok {
		integWriteError(w, http.StatusNotFound, "transaction not found")
		return
	}
	var env struct {
		Split struct {
			Splits []struct {
				Amount     string   `json:"amount"`
				Name       string   `json:"name"`
				CategoryID string   `json:"category_id"`
				TagIDs     []string `json:"tag_ids"`
			} `json:"splits"`
		} `json:"split"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		integWriteError(w, http.StatusBadRequest, "invalid body")
		return
	}
	sum := decimal.Zero
	for _, line := range env.Split.Splits {
		amount, err := decimal.NewFromString(line.Amount)
		if err != nil {
			integWriteError(w, http.StatusUnprocessableEntity, "invalid split amount")
			return
		}
		sum = sum.Add(amount)
	}
	if !sum.Equal(parent.amount) {
		integWriteError(w, http.StatusUnprocessableEntity, "split does not sum to parent")
		return
	}
	if !replace {
		for _, t := range m.txs {
			if t.parentID == parentID {
				integWriteError(w, http.StatusUnprocessableEntity, "split already exists")
				return
			}
		}
	}
	m.removeChildren(parentID)

	children := make([]map[string]any, 0, len(env.Split.Splits))
	for _, line := range env.Split.Splits {
		amount, _ := decimal.NewFromString(line.Amount)
		child := &integTx{
			id:         m.nextID(),
			accountID:  parent.accountID,
			date:       parent.date,
			currency:   parent.currency,
			nature:     parent.nature,
			name:       line.Name,
			categoryID: line.CategoryID,
			tagIDs:     line.TagIDs,
			parentID:   parentID,
			amount:     amount,
		}
		m.txs[child.id] = child
		children = append(children, m.txJSON(child))
	}
	status := http.StatusCreated
	if replace {
		status = http.StatusOK
	}
	integWriteJSON(w, status, map[string]any{"transaction_id": parentID, "children": children})
}

func (m *integSureMock) deleteSplit(w http.ResponseWriter, parentID string) {
	if _, ok := m.txs[parentID]; !ok {
		integWriteError(w, http.StatusNotFound, "transaction not found")
		return
	}
	m.removeChildren(parentID)
	w.WriteHeader(http.StatusNoContent)
}

// takeMutations returns the mutating requests since the last call and clears them.
func (m *integSureMock) takeMutations() []integMutation {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.mutations
	m.mutations = nil
	return out
}

// externalIDCounts counts how many stored transactions carry each external_id.
func (m *integSureMock) externalIDCounts() map[string]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	counts := map[string]int{}
	for _, t := range m.txs {
		if t.externalID != "" {
			counts[t.externalID]++
		}
	}
	return counts
}

// txAmount returns the stored amount of one transaction.
func (m *integSureMock) txAmount(id string) (decimal.Decimal, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.txs[id]
	if !ok {
		return decimal.Zero, false
	}
	return t.amount, true
}

func integWriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func integWriteError(w http.ResponseWriter, status int, msg string) {
	integWriteJSON(w, status, map[string]string{"error": msg})
}

// integReader serves a fixed export. It satisfies the engine's Reader interface.
type integReader struct {
	export actual.Export
}

func (r *integReader) ReadBudget(context.Context) (actual.Export, error) {
	return r.export, nil
}

func (r *integReader) indexOf(t *testing.T, id string) int {
	t.Helper()
	for i, tx := range r.export.Transactions {
		if tx.ID == id {
			return i
		}
	}
	t.Fatalf("fixture transaction %s is missing", id)
	return -1
}

// setAmount changes one top-level transaction's amount in the export.
func (r *integReader) setAmount(t *testing.T, id string, cents int64) {
	t.Helper()
	idx := r.indexOf(t, id)
	txs := append([]actual.Transaction(nil), r.export.Transactions...)
	txs[idx].Amount = cents
	r.export.Transactions = txs
}

// remove drops one top-level transaction from the export.
func (r *integReader) remove(t *testing.T, id string) {
	t.Helper()
	idx := r.indexOf(t, id)
	txs := append([]actual.Transaction(nil), r.export.Transactions[:idx]...)
	txs = append(txs, r.export.Transactions[idx+1:]...)
	r.export.Transactions = txs
}

func loadIntegExport(t *testing.T) actual.Export {
	t.Helper()
	f, err := os.Open(filepath.Join(integFixturePath))
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer f.Close()
	export, err := actual.ParseExport(f)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	return export
}

func integNoSleep(time.Duration) {}

// integHarness wires the real engine, Sure client, and state store to the mock.
type integHarness struct {
	t      *testing.T
	mock   *integSureMock
	store  *state.Store
	dbPath string
	reader *integReader
	engine *Engine
}

func newIntegHarness(t *testing.T, dryRun bool) *integHarness {
	t.Helper()
	mock := newIntegSureMock(integSeedAccounts)
	srv := httptest.NewServer(mock)
	t.Cleanup(srv.Close)

	client, err := sure.New(
		config.Config{SureBaseURL: srv.URL, SureAPIKey: integAPIKey, RateLimitRPS: integRateLimitRPS},
		sure.WithDryRun(dryRun),
		sure.WithSleep(integNoSleep),
		sure.WithLimiterSleep(integNoSleep),
	)
	if err != nil {
		t.Fatalf("build sure client: %v", err)
	}

	dbPath := filepath.Join(t.TempDir(), "state.db")
	store, err := state.Open(dbPath)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	reader := &integReader{export: loadIntegExport(t)}
	engine := New(Deps{
		Reader: reader,
		Sure:   client,
		Store:  store,
		AccountMap: map[string]string{
			integActualAccountA: integSureAccountA,
			integActualAccountB: integSureAccountB,
		},
		ActualCurrency: map[string]string{
			integActualAccountA: "EUR",
			integActualAccountB: "EUR",
		},
		StartDate: integStartDate,
	})
	return &integHarness{t: t, mock: mock, store: store, dbPath: dbPath, reader: reader, engine: engine}
}

// run executes one pass and fails on any error or item error.
func (h *integHarness) run(dryRun bool) Summary {
	h.t.Helper()
	sum, err := h.engine.Run(context.Background(), dryRun)
	if err != nil {
		// Only the phase is printed: the wrapped error can carry Sure paths and ids.
		phase, _, _ := strings.Cut(err.Error(), ":")
		h.t.Fatalf("engine run failed in phase %q", phase)
	}
	if sum.Errors != 0 {
		h.t.Fatalf("engine run reported item errors: %s", sum)
	}
	return sum
}

// sureIDFor returns the Sure id the store holds for a standard transaction.
func (h *integHarness) sureIDFor(sourceID string) string {
	h.t.Helper()
	e, found, err := h.store.GetEntity(sourceActual, entityTransaction, sourceID)
	if err != nil {
		h.t.Fatalf("read state entity: %v", err)
	}
	if !found {
		h.t.Fatalf("no state entity for a fixture transaction")
	}
	return e.SureID
}

// assertNoDuplicateExternalIDs checks that no external_id is stored twice.
func (h *integHarness) assertNoDuplicateExternalIDs() {
	h.t.Helper()
	counts := h.mock.externalIDCounts()
	if len(counts) == 0 {
		h.t.Fatal("mock holds no transactions with an external_id")
	}
	for _, n := range counts {
		if n != 1 {
			h.t.Fatalf("an external_id appears %d times in the mock, want 1", n)
		}
	}
}

func integRowCount(t *testing.T, dbPath, table string) int {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open state db for count: %v", err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatalf("count rows in %s: %v", table, err)
	}
	return n
}

func TestIntegrationTwoRunsIdempotent(t *testing.T) {
	h := newIntegHarness(t, false)

	first := h.run(false)
	if first.Created == 0 {
		t.Fatalf("run 1 created = 0, want > 0: %s", first)
	}
	if n := len(h.mock.takeMutations()); n == 0 {
		t.Fatal("run 1 sent no mutating requests")
	}

	second := h.run(false)
	if second.Created != 0 || second.Updated != 0 || second.Deleted != 0 {
		t.Fatalf("run 2 wrote something on an unchanged budget: %s", second)
	}
	if n := len(h.mock.takeMutations()); n != 0 {
		t.Fatalf("run 2 sent %d mutating requests, want 0", n)
	}
	h.assertNoDuplicateExternalIDs()
}

func TestIntegrationChangedAmountOneUpdate(t *testing.T) {
	h := newIntegHarness(t, false)
	h.run(false)
	h.mock.takeMutations()
	h.run(false)
	h.mock.takeMutations()

	sureID := h.sureIDFor(integExpenseID)
	h.reader.setAmount(t, integExpenseID, -4300)

	third := h.run(false)
	if third.Updated != 1 || third.Created != 0 || third.Deleted != 0 {
		t.Fatalf("run 3 counts: %s, want exactly one update", third)
	}
	muts := h.mock.takeMutations()
	if len(muts) != 1 {
		t.Fatalf("run 3 sent %d mutating requests, want 1", len(muts))
	}
	if muts[0].method != http.MethodPatch {
		t.Fatalf("run 3 mutation method = %s, want PATCH", muts[0].method)
	}
	if muts[0].path != "/api/v1/transactions/"+sureID {
		t.Fatal("run 3 PATCH does not target the stored Sure id of the changed row")
	}
	got, ok := h.mock.txAmount(sureID)
	if !ok || !got.Equal(decimal.RequireFromString("43.00")) {
		t.Fatal("stored Sure amount was not updated to the changed value")
	}
	h.assertNoDuplicateExternalIDs()
}

func TestIntegrationRemovedRowOneDelete(t *testing.T) {
	h := newIntegHarness(t, false)
	h.run(false)
	h.mock.takeMutations()
	h.run(false)
	h.mock.takeMutations()

	sureID := h.sureIDFor(integIncomeID)
	h.reader.remove(t, integIncomeID)

	third := h.run(false)
	if third.Deleted != 1 || third.Created != 0 || third.Updated != 0 {
		t.Fatalf("run 3 counts: %s, want exactly one delete", third)
	}
	muts := h.mock.takeMutations()
	if len(muts) != 1 {
		t.Fatalf("run 3 sent %d mutating requests, want 1", len(muts))
	}
	if muts[0].method != http.MethodDelete {
		t.Fatalf("run 3 mutation method = %s, want DELETE", muts[0].method)
	}
	if muts[0].path != "/api/v1/transactions/"+sureID {
		t.Fatal("run 3 DELETE does not target the stored Sure id of the removed row")
	}
	e, found, err := h.store.GetEntity(sourceActual, entityTransaction, integIncomeID)
	if err != nil {
		t.Fatalf("read state entity: %v", err)
	}
	if !found || !e.IsDeleted {
		t.Fatal("state entity for the removed row is not marked deleted")
	}
}

func TestIntegrationDryRunWritesNothing(t *testing.T) {
	h := newIntegHarness(t, true)

	sum := h.run(true)
	if !sum.DryRun {
		t.Fatal("summary does not report dry-run")
	}
	if sum.Created == 0 {
		t.Fatalf("dry-run counted no planned creates: %s", sum)
	}
	if n := len(h.mock.takeMutations()); n != 0 {
		t.Fatalf("dry-run sent %d mutating requests, want 0", n)
	}
	for _, table := range []string{"sync_entities", "sync_pairs", "sync_runs"} {
		if n := integRowCount(t, h.dbPath, table); n != 0 {
			t.Fatalf("dry-run wrote %d rows to %s, want 0", n, table)
		}
	}
}

// blankPayeeSplit clears the payee of the fixture's split parent, as in the
// five live parents that failed with "Name can't be blank".
func blankPayeeSplit(t *testing.T, h *integHarness) {
	t.Helper()
	idx := h.reader.indexOf(t, "txn-split-parent")
	txs := append([]actual.Transaction(nil), h.reader.export.Transactions...)
	txs[idx].Payee = nil
	h.reader.export.Transactions = txs
}

func (h *integHarness) splitParentName() string {
	h.t.Helper()
	e, found, err := h.store.GetEntity(sourceActual, entitySplit, "txn-split-parent")
	if err != nil || !found {
		h.t.Fatalf("no split state entity (err=%v)", err)
	}
	id := e.SureID
	h.mock.mu.Lock()
	defer h.mock.mu.Unlock()
	return h.mock.txs[id].name
}

func TestIntegrationBlankPayeeSplitSucceeds(t *testing.T) {
	h := newIntegHarness(t, false)
	blankPayeeSplit(t, h)

	h.run(false)
	if got := h.splitParentName(); got != "Test Shop" {
		t.Fatalf("split parent name = %q, want the common child payee", got)
	}
	h.mock.takeMutations()
	second := h.run(false)
	if second.Created != 0 || second.Updated != 0 || second.Deleted != 0 {
		t.Fatalf("run 2 wrote something on an unchanged budget: %s", second)
	}
}

func TestIntegrationBlankPayeeSplitDryRunWritesNothing(t *testing.T) {
	h := newIntegHarness(t, true)
	blankPayeeSplit(t, h)

	h.run(true)
	if n := len(h.mock.takeMutations()); n != 0 {
		t.Fatalf("dry-run sent %d mutating requests, want 0", n)
	}
	for _, table := range []string{"sync_entities", "sync_pairs", "sync_runs"} {
		if n := integRowCount(t, h.dbPath, table); n != 0 {
			t.Fatalf("dry-run wrote %d rows to %s, want 0", n, table)
		}
	}
}
