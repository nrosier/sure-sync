package sure

import (
	"encoding/json"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"sure-sync/internal/domain"
)

func mapperResolver() Resolver {
	return Resolver{
		Accounts:   map[string]string{"act-acc-1": "sure-acc-1", "act-acc-2": "sure-acc-2"},
		Categories: map[string]string{"act-cat-1": "sure-cat-1"},
		Tags:       map[string]string{"groceries": "sure-tag-1"},
	}
}

func baseTx() domain.Transaction {
	return domain.Transaction{
		Source:          "actual",
		SourceID:        "tx-1",
		AccountSourceID: "act-acc-1",
		Amount:          decimal.RequireFromString("75.50"),
		Nature:          domain.NatureExpense,
		Currency:        "EUR",
		Date:            "2026-11-30",
		Name:            "Synthetic Payee",
	}
}

// moneyJSON returns the wire form of an amount, which is what Sure receives.
func moneyJSON(t *testing.T, d decimal.Decimal) string {
	t.Helper()
	b, err := json.Marshal(MoneyString(d))
	if err != nil {
		t.Fatalf("marshal money: %v", err)
	}
	return string(b)
}

func TestMapTransactionSignAndNature(t *testing.T) {
	r := mapperResolver()

	exp, err := MapTransaction(baseTx(), r)
	if err != nil {
		t.Fatalf("expense: unexpected error: %v", err)
	}
	if got := moneyJSON(t, exp.Amount); got != `"75.50"` {
		t.Errorf("expense amount = %s, want \"75.50\"", got)
	}
	if exp.Nature != "expense" {
		t.Errorf("expense nature = %q, want expense", exp.Nature)
	}
	if exp.Amount.IsNegative() {
		t.Errorf("request amount must never be negative, got %s", exp.Amount)
	}

	inc := baseTx()
	inc.Amount = decimal.NewFromInt(12)
	inc.Nature = domain.NatureIncome
	req, err := MapTransaction(inc, r)
	if err != nil {
		t.Fatalf("income: unexpected error: %v", err)
	}
	if got := moneyJSON(t, req.Amount); got != `"12.00"` {
		t.Errorf("income amount = %s, want \"12.00\"", got)
	}
	if req.Nature != "income" {
		t.Errorf("income nature = %q, want income", req.Nature)
	}
}

func TestMapTransactionCurrencyAlwaysSet(t *testing.T) {
	tx := baseTx()
	tx.Currency = ""
	if _, err := MapTransaction(tx, mapperResolver()); err == nil {
		t.Fatal("empty currency: expected error, got nil")
	}

	req, err := MapTransaction(baseTx(), mapperResolver())
	if err != nil {
		t.Fatalf("set currency: unexpected error: %v", err)
	}
	if req.Currency != "EUR" {
		t.Errorf("currency = %q, want EUR", req.Currency)
	}
}

func TestMapTransactionDateFormat(t *testing.T) {
	req, err := MapTransaction(baseTx(), mapperResolver())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.Date != "2026-11-30" {
		t.Errorf("date = %q, want 2026-11-30", req.Date)
	}

	tx := baseTx()
	tx.Date = "30/11/2026"
	if _, err := MapTransaction(tx, mapperResolver()); err == nil {
		t.Error("non-ISO date: expected error, got nil")
	}
}

func TestMapTransactionExternalID(t *testing.T) {
	req, err := MapTransaction(baseTx(), mapperResolver())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.ExternalID != "actual:tx-1" {
		t.Errorf("external_id = %q, want actual:tx-1", req.ExternalID)
	}
}

func TestMapTransactionUnresolvedCategoryErrors(t *testing.T) {
	tx := baseTx()
	tx.CategorySourceID = "secret-cat-id-9"
	_, err := MapTransaction(tx, mapperResolver())
	if err == nil {
		t.Fatal("unresolved category: expected error, got nil")
	}
	if strings.Contains(err.Error(), "secret-cat-id-9") {
		t.Errorf("error text leaks the category id: %q", err.Error())
	}
}

func TestMapTransactionUnresolvedTagErrors(t *testing.T) {
	tx := baseTx()
	tx.TagNames = []string{"unknown-tag"}
	if _, err := MapTransaction(tx, mapperResolver()); err == nil {
		t.Fatal("unknown tag: expected error, got nil")
	}
}

func TestMapTransactionTagIDs(t *testing.T) {
	tx := baseTx()
	tx.TagNames = []string{"Groceries"}
	req, err := MapTransaction(tx, mapperResolver())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(req.TagIDs) != 1 || req.TagIDs[0] != "sure-tag-1" {
		t.Errorf("tag_ids = %v, want [sure-tag-1]", req.TagIDs)
	}
}

func TestMapSplitSumMismatch(t *testing.T) {
	parent := baseTx()
	children := []domain.Transaction{
		{SourceID: "c-1", Amount: decimal.RequireFromString("30.00"), Nature: domain.NatureExpense, Currency: "EUR"},
		{SourceID: "c-2", Amount: decimal.RequireFromString("40.00"), Nature: domain.NatureExpense, Currency: "EUR"},
	}
	_, _, err := MapSplit(parent, children, mapperResolver())
	if err == nil {
		t.Fatal("children not summing to parent: expected error, got nil")
	}
	if strings.Contains(err.Error(), "c-1") || strings.Contains(err.Error(), "c-2") {
		t.Errorf("error text leaks ids: %q", err.Error())
	}
}

func TestMapSplitExcludedChildrenSkipsSumCheck(t *testing.T) {
	parent := baseTx()
	parent.ChildrenExcluded = true
	children := []domain.Transaction{
		{SourceID: "c-1", AccountSourceID: "act-acc-1", Amount: decimal.RequireFromString("30.00"), Nature: domain.NatureExpense, Currency: "EUR"},
	}
	req, lines, err := MapSplit(parent, children, mapperResolver())
	if err != nil {
		t.Fatalf("excluded children: unexpected error: %v", err)
	}
	if got := moneyJSON(t, req.Amount); got != `"75.50"` {
		t.Errorf("parent amount = %s, want \"75.50\"", got)
	}
	if len(lines) != 1 {
		t.Fatalf("lines = %d, want 1", len(lines))
	}
	if got := moneyJSON(t, lines[0].Amount); got != `"30.00"` {
		t.Errorf("line 0 amount = %s, want \"30.00\"", got)
	}
}

func TestMapSplitExcludedNoKeptChildrenErrors(t *testing.T) {
	parent := baseTx()
	parent.ChildrenExcluded = true
	_, _, err := MapSplit(parent, nil, mapperResolver())
	if err == nil {
		t.Fatal("excluded with no kept children: expected error, got nil")
	}
	if !strings.Contains(err.Error(), "no kept children") {
		t.Errorf("error = %q, want it to contain \"no kept children\"", err.Error())
	}
}

func TestMapSplitNormalSumStillChecked(t *testing.T) {
	parent := baseTx()
	parent.ChildrenExcluded = false
	children := []domain.Transaction{
		{SourceID: "c-1", AccountSourceID: "act-acc-1", Amount: decimal.RequireFromString("30.00"), Nature: domain.NatureExpense, Currency: "EUR"},
	}
	if _, _, err := MapSplit(parent, children, mapperResolver()); err == nil {
		t.Fatal("normal split with mismatched sum: expected error, got nil")
	}
}

func TestMapSplitSumOK(t *testing.T) {
	parent := baseTx()
	children := []domain.Transaction{
		{SourceID: "c-1", AccountSourceID: "act-acc-1", Amount: decimal.RequireFromString("50"), Nature: domain.NatureExpense, Currency: "EUR", CategorySourceID: "act-cat-1"},
		{SourceID: "c-2", AccountSourceID: "act-acc-1", Amount: decimal.RequireFromString("25.50"), Nature: domain.NatureExpense, Currency: "EUR"},
	}
	req, lines, err := MapSplit(parent, children, mapperResolver())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := moneyJSON(t, req.Amount); got != `"75.50"` {
		t.Errorf("parent amount = %s, want \"75.50\"", got)
	}
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want 2", len(lines))
	}
	if got := moneyJSON(t, lines[0].Amount); got != `"50.00"` {
		t.Errorf("line 0 amount = %s, want \"50.00\"", got)
	}
	if got := moneyJSON(t, lines[1].Amount); got != `"25.50"` {
		t.Errorf("line 1 amount = %s, want \"25.50\"", got)
	}
	if lines[0].CategoryID != "sure-cat-1" {
		t.Errorf("line 0 category = %q, want sure-cat-1", lines[0].CategoryID)
	}
}

func TestMapTransferLegsCrossReference(t *testing.T) {
	r := mapperResolver()

	legA := baseTx()
	legA.SourceID = "tr-a"
	legA.AccountSourceID = "act-acc-1"
	legA.TransferPairID = "tr-a"

	legB := baseTx()
	legB.SourceID = "tr-b"
	legB.AccountSourceID = "act-acc-2"
	legB.Nature = domain.NatureIncome
	legB.TransferPairID = "tr-a"

	reqA, err := MapTransactionWithPeer(legA, "act-acc-2", r)
	if err != nil {
		t.Fatalf("leg A: unexpected error: %v", err)
	}
	reqB, err := MapTransactionWithPeer(legB, "act-acc-1", r)
	if err != nil {
		t.Fatalf("leg B: unexpected error: %v", err)
	}
	if reqA.TransferAccountID != "sure-acc-2" {
		t.Errorf("leg A transfer_account_id = %q, want sure-acc-2", reqA.TransferAccountID)
	}
	if reqB.TransferAccountID != "sure-acc-1" {
		t.Errorf("leg B transfer_account_id = %q, want sure-acc-1", reqB.TransferAccountID)
	}
	if reqA.AccountID != "sure-acc-1" || reqB.AccountID != "sure-acc-2" {
		t.Errorf("own accounts wrong: A=%q B=%q", reqA.AccountID, reqB.AccountID)
	}
}

func TestMapValuationTwoDecimals(t *testing.T) {
	v, err := MapValuation("act-acc-1", decimal.NewFromInt(1000), "2026-11-30", mapperResolver())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := moneyJSON(t, v.Amount); got != `"1000.00"` {
		t.Errorf("valuation amount = %s, want \"1000.00\"", got)
	}
	if v.Date != "2026-11-30" || v.AccountID != "sure-acc-1" {
		t.Errorf("valuation = %+v", v)
	}

	if _, err := MapValuation("act-missing", decimal.NewFromInt(1), "2026-11-30", mapperResolver()); err == nil {
		t.Error("unresolved account: expected error, got nil")
	}
}

func TestHashDeterministic(t *testing.T) {
	req, err := MapTransaction(baseTx(), mapperResolver())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	h1, err := Hash(req)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	h2, err := Hash(req)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if h1 != h2 {
		t.Errorf("same request hashed differently: %s vs %s", h1, h2)
	}

	other := req
	other.Amount = decimal.RequireFromString("76.50")
	h3, err := Hash(other)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if h1 == h3 {
		t.Error("different amount produced the same hash")
	}
}

func TestMapNoNetworkImport(t *testing.T) {
	src, err := os.ReadFile("mapper.go")
	if err != nil {
		t.Fatalf("read mapper.go: %v", err)
	}
	if strings.Contains(string(src), "net/http") {
		t.Error("mapper.go must not import net/http")
	}
}

func splitKids(names ...string) []domain.Transaction {
	kids := make([]domain.Transaction, 0, len(names))
	for i, n := range names {
		kids = append(kids, domain.Transaction{
			SourceID: "c-" + strconv.Itoa(i), AccountSourceID: "act-acc-1", Name: n,
			Amount: decimal.RequireFromString("25"), Nature: domain.NatureExpense, Currency: "EUR",
		})
	}
	return kids
}

func splitParentWithName(name string) domain.Transaction {
	p := baseTx()
	p.Amount = decimal.RequireFromString("50")
	p.Name = name
	return p
}

func TestMapSplitParentPayeeUnchanged(t *testing.T) {
	req, _, err := MapSplit(splitParentWithName("Parent Payee"), splitKids("Payee A", "Payee B"), mapperResolver())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.Name != "Parent Payee" {
		t.Errorf("parent name = %q, want the parent payee", req.Name)
	}
	plain, err := MapTransaction(splitParentWithName("Parent Payee"), mapperResolver())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(req, plain) {
		t.Errorf("split parent request differs from the plain mapping: %+v vs %+v", req, plain)
	}
}

func TestMapSplitBlankPayeeUsesCommonChildName(t *testing.T) {
	req, _, err := MapSplit(splitParentWithName(""), splitKids("Payee A", "Payee A"), mapperResolver())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.Name != "Payee A" {
		t.Errorf("parent name = %q, want Payee A", req.Name)
	}
}

func TestMapSplitBlankPayeeFallbackName(t *testing.T) {
	cases := map[string][]string{
		"children differ":     {"Payee A", "Payee B"},
		"one child blank":     {"Payee A", ""},
		"all children blank":  {"", ""},
		"whitespace children": {" ", " "},
	}
	for label, names := range cases {
		req, _, err := MapSplit(splitParentWithName(""), splitKids(names...), mapperResolver())
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", label, err)
		}
		if req.Name != "Split transaction" {
			t.Errorf("%s: parent name = %q, want Split transaction", label, req.Name)
		}
	}
}

func TestMapTransactionBlankNameUnchanged(t *testing.T) {
	tx := baseTx()
	tx.Name = ""
	req, err := MapTransaction(tx, mapperResolver())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.Name != "" {
		t.Errorf("normal transaction name = %q, want it left blank", req.Name)
	}
}
