package actual

import (
	"strings"
	"testing"

	"github.com/shopspring/decimal"
)

// mtxRow builds a synthetic top-level transaction in the given account.
func mtxRow(id, acct string, cents int64, date string) Transaction {
	return Transaction{ID: id, AccountID: strp(acct), Amount: cents, Date: date}
}

// mtxExport builds a small export with two accounts and two categories.
func mtxExport(txs ...Transaction) Export {
	return Export{
		Accounts: []Account{
			{ID: "acc-1", Name: strp("Checking")},
			{ID: "acc-2", Name: strp("Savings")},
		},
		Categories: []Category{
			{ID: "cat-ok", Name: strp("Food")},
			{ID: "cat-ex", Name: strp("Excluded Cat")},
		},
		Transactions: txs,
	}
}

func mtxMustMap(t *testing.T, e Export, f Filters) TxResult {
	t.Helper()
	res, err := MapTransactions(e, f)
	if err != nil {
		t.Fatalf("MapTransactions: unexpected error: %v", err)
	}
	return res
}

func TestMapTxCentsSign(t *testing.T) {
	e := mtxExport(
		mtxRow("a", "acc-1", -7550, "2026-12-01"),
		mtxRow("b", "acc-1", 1200, "2026-12-01"),
	)
	res := mtxMustMap(t, e, Filters{})
	if len(res.Transactions) != 2 {
		t.Fatalf("got %d transactions, want 2", len(res.Transactions))
	}
	exp, inc := res.Transactions[0], res.Transactions[1]
	if exp.Nature != "expense" || !exp.Amount.Equal(decimal.RequireFromString("75.50")) {
		t.Errorf("expense: nature %q amount %s, want expense 75.50", exp.Nature, exp.Amount)
	}
	if inc.Nature != "income" || !inc.Amount.Equal(decimal.RequireFromString("12.00")) {
		t.Errorf("income: nature %q amount %s, want income 12.00", inc.Nature, inc.Amount)
	}
	for _, tx := range res.Transactions {
		if tx.Amount.IsNegative() {
			t.Errorf("amount %s is negative; domain amounts must be non-negative", tx.Amount)
		}
	}
}

func TestMapTxSplitParentAndChildren(t *testing.T) {
	parent := mtxRow("p1", "acc-1", -10000, "2026-12-02")
	parent.IsParent = boolp(true)
	parent.Subtransactions = []Transaction{
		{ID: "c1", Amount: -6000, Category: strp("cat-ok"), Notes: strp("half")},
		{ID: "c2", Amount: -4000, Category: strp("cat-ok")},
	}
	res := mtxMustMap(t, mtxExport(parent), Filters{})

	if len(res.Transactions) != 3 {
		t.Fatalf("got %d transactions, want 3 (parent + 2 children)", len(res.Transactions))
	}
	if !res.Transactions[0].IsSplitParent || res.Transactions[0].SourceID != "p1" {
		t.Errorf("first row should be split parent p1, got %+v", res.Transactions[0])
	}
	for _, kid := range res.Transactions[1:] {
		if kid.ParentSourceID != "p1" {
			t.Errorf("child %s ParentSourceID = %q, want p1", kid.SourceID, kid.ParentSourceID)
		}
	}
	if res.Transactions[1].Notes != "half" {
		t.Errorf("child notes = %q, want half", res.Transactions[1].Notes)
	}
	if res.Stats.SplitParents != 1 || res.Stats.Children != 2 {
		t.Errorf("stats SplitParents=%d Children=%d, want 1 and 2", res.Stats.SplitParents, res.Stats.Children)
	}
}

func TestMapTxSplitSumMismatchNamesIndexOnly(t *testing.T) {
	const payee = "Secret Payee Name"
	parent := mtxRow("parent-id-zzz", "acc-1", -10000, "2026-12-02")
	parent.IsParent = boolp(true)
	parent.Payee = strp("pay-secret")
	parent.Subtransactions = []Transaction{
		{ID: "child-id-aaa", Amount: -6000, Category: strp("cat-ok")},
		{ID: "child-id-bbb", Amount: -3000, Category: strp("cat-ok")},
	}
	e := mtxExport(mtxRow("first", "acc-1", -100, "2026-12-01"), parent)
	e.Payees = []Payee{{ID: "pay-secret", Name: strp(payee)}}

	_, err := MapTransactions(e, Filters{})
	if err == nil {
		t.Fatal("expected a sum mismatch error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "transactions[1]") {
		t.Errorf("error %q does not name index 1", msg)
	}
	for _, forbidden := range []string{payee, "pay-secret", "parent-id-zzz", "child-id-aaa", "child-id-bbb"} {
		if strings.Contains(msg, forbidden) {
			t.Errorf("error %q leaks %q", msg, forbidden)
		}
	}
}

func TestMapTxSplitExcludedChildKeepsParent(t *testing.T) {
	parent := mtxRow("p2", "acc-1", -10000, "2026-12-02")
	parent.IsParent = boolp(true)
	parent.Subtransactions = []Transaction{
		{ID: "c-ok", Amount: -6000, Category: strp("cat-ok")},
		{ID: "c-ex", Amount: -4000, Category: strp("cat-ex")},
	}
	res, err := MapTransactions(mtxExport(parent), Filters{ExcludeCategories: []string{"cat-ex"}})
	if err != nil {
		t.Fatalf("unexpected error when a child is excluded: %v", err)
	}
	if res.Stats.ExcludedRows != 1 {
		t.Errorf("ExcludedRows = %d, want 1", res.Stats.ExcludedRows)
	}
	if len(res.Transactions) != 2 || res.Transactions[0].SourceID != "p2" {
		t.Fatalf("want parent p2 plus one kept child, got %d rows", len(res.Transactions))
	}
	if res.Transactions[1].SourceID != "c-ok" {
		t.Errorf("kept child = %q, want c-ok", res.Transactions[1].SourceID)
	}
}

func TestSplitExcludedChildKeepsParent(t *testing.T) {
	parent := mtxRow("p3", "acc-1", -10000, "2026-12-02")
	parent.IsParent = boolp(true)
	parent.Subtransactions = []Transaction{
		{ID: "c3-ok", Amount: -6000, Category: strp("cat-ok")},
		{ID: "c3-ex", Amount: -4000, Category: strp("cat-ex")},
	}
	res, err := MapTransactions(mtxExport(parent), Filters{ExcludeCategories: []string{"cat-ex"}})
	if err != nil {
		t.Fatalf("unexpected error when a child is excluded: %v", err)
	}
	if len(res.Transactions) != 2 {
		t.Fatalf("got %d rows, want parent plus one kept child", len(res.Transactions))
	}
	got := res.Transactions[0]
	if got.SourceID != "p3" || !got.IsSplitParent {
		t.Fatalf("first row should be split parent p3, got %+v", got)
	}
	if !got.ChildrenExcluded {
		t.Errorf("ChildrenExcluded = false, want true on parent with an excluded child")
	}
	kept := res.Transactions[1:]
	if len(kept) != 1 || kept[0].SourceID != "c3-ok" {
		t.Errorf("kept children = %d, want 1 (c3-ok)", len(kept))
	}
	if res.Stats.ExcludedRows != 1 {
		t.Errorf("ExcludedRows = %d, want 1", res.Stats.ExcludedRows)
	}
}

func TestSplitAllChildrenKeptNoFlag(t *testing.T) {
	ok := mtxRow("p4", "acc-1", -10000, "2026-12-02")
	ok.IsParent = boolp(true)
	ok.Subtransactions = []Transaction{
		{ID: "c4-a", Amount: -6000, Category: strp("cat-ok")},
		{ID: "c4-b", Amount: -4000, Category: strp("cat-ok")},
	}
	res := mtxMustMap(t, mtxExport(ok), Filters{})
	if len(res.Transactions) != 3 {
		t.Fatalf("got %d rows, want 3", len(res.Transactions))
	}
	if res.Transactions[0].ChildrenExcluded {
		t.Errorf("ChildrenExcluded = true, want false when all children are kept")
	}

	bad := mtxRow("p5", "acc-1", -10000, "2026-12-02")
	bad.IsParent = boolp(true)
	bad.Subtransactions = []Transaction{
		{ID: "c5-a", Amount: -6000, Category: strp("cat-ok")},
		{ID: "c5-b", Amount: -3000, Category: strp("cat-ok")},
	}
	_, err := MapTransactions(mtxExport(bad), Filters{})
	if err == nil || !strings.Contains(err.Error(), "transactions[0]") {
		t.Fatalf("want sum mismatch error naming transactions[0], got %v", err)
	}
}

func TestMapTxTopLevelChildIsError(t *testing.T) {
	child := mtxRow("kid", "acc-1", -500, "2026-12-01")
	child.IsChild = boolp(true)
	e := mtxExport(mtxRow("ok", "acc-1", -100, "2026-12-01"), child)

	_, err := MapTransactions(e, Filters{})
	if err == nil || !strings.Contains(err.Error(), "transactions[1]") {
		t.Fatalf("want error naming transactions[1], got %v", err)
	}
}

func TestMapTxTagsFromNotes(t *testing.T) {
	tx := mtxRow("t1", "acc-1", -100, "2026-12-01")
	tx.Notes = strp("#Groceries #groceries #bills")
	res := mtxMustMap(t, mtxExport(tx), Filters{})
	got := res.Transactions[0].TagNames
	want := []string{"Groceries", "bills"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("TagNames = %v, want %v", got, want)
	}
}

func TestMapTxTransferLinked(t *testing.T) {
	out := mtxRow("zz-out", "acc-1", -5000, "2026-12-02")
	out.TransferID = strp("aa-in")
	in := mtxRow("aa-in", "acc-2", 5000, "2026-12-02")
	in.TransferID = strp("zz-out")

	res := mtxMustMap(t, mtxExport(out, in), Filters{})
	if len(res.Transactions) != 2 {
		t.Fatalf("got %d transactions, want 2", len(res.Transactions))
	}
	for _, tx := range res.Transactions {
		if tx.TransferPairID != "aa-in" {
			t.Errorf("%s TransferPairID = %q, want smaller id aa-in", tx.SourceID, tx.TransferPairID)
		}
	}
	if res.Stats.TransferPairs != 1 || res.Stats.UnpairedTransfers != 0 {
		t.Errorf("TransferPairs=%d Unpaired=%d, want 1 and 0", res.Stats.TransferPairs, res.Stats.UnpairedTransfers)
	}
}

func TestMapTxTransferUnpairedKeepsSign(t *testing.T) {
	tx := mtxRow("lonely", "acc-1", -3000, "2026-12-02")
	tx.TransferID = strp("missing-target")

	res := mtxMustMap(t, mtxExport(tx), Filters{})
	got := res.Transactions[0]
	if got.TransferPairID != "" {
		t.Errorf("TransferPairID = %q, want empty", got.TransferPairID)
	}
	if got.Nature != "expense" {
		t.Errorf("Nature = %q, want expense", got.Nature)
	}
	if res.Stats.UnpairedTransfers != 1 {
		t.Errorf("UnpairedTransfers = %d, want 1", res.Stats.UnpairedTransfers)
	}
}

func TestMapTxTransferSameAccountNotLinked(t *testing.T) {
	a := mtxRow("s-1", "acc-1", -2000, "2026-12-02")
	a.TransferID = strp("s-2")
	b := mtxRow("s-2", "acc-1", 2000, "2026-12-02")
	b.TransferID = strp("s-1")

	res := mtxMustMap(t, mtxExport(a, b), Filters{})
	for _, tx := range res.Transactions {
		if tx.TransferPairID != "" {
			t.Errorf("%s linked within one account; TransferPairID = %q", tx.SourceID, tx.TransferPairID)
		}
	}
	if res.Stats.TransferPairs != 0 || res.Stats.UnpairedTransfers != 2 {
		t.Errorf("TransferPairs=%d Unpaired=%d, want 0 and 2", res.Stats.TransferPairs, res.Stats.UnpairedTransfers)
	}
}

func TestMapTxTombstoneDropsAndPartnerUnpaired(t *testing.T) {
	out := mtxRow("t-out", "acc-1", -5000, "2026-12-02")
	out.TransferID = strp("t-in")
	in := mtxRow("t-in", "acc-2", 5000, "2026-12-02")
	in.TransferID = strp("t-out")
	in.Tombstone = boolp(true)

	res := mtxMustMap(t, mtxExport(out, in), Filters{})
	if res.Stats.TombstonesDropped != 1 {
		t.Errorf("TombstonesDropped = %d, want 1", res.Stats.TombstonesDropped)
	}
	if len(res.Transactions) != 1 || res.Transactions[0].SourceID != "t-out" {
		t.Fatalf("want only t-out kept, got %d rows", len(res.Transactions))
	}
	if res.Transactions[0].TransferPairID != "" || res.Stats.UnpairedTransfers != 1 {
		t.Errorf("partner should be unpaired: pair=%q unpaired=%d",
			res.Transactions[0].TransferPairID, res.Stats.UnpairedTransfers)
	}
}

func TestMapTxExcludedAccountByName(t *testing.T) {
	e := mtxExport(
		mtxRow("keep", "acc-1", -100, "2026-12-01"),
		mtxRow("drop", "acc-2", -100, "2026-12-01"),
	)
	res := mtxMustMap(t, e, Filters{ExcludeAccounts: []string{"Savings"}})
	if res.Stats.ExcludedRows != 1 {
		t.Errorf("ExcludedRows = %d, want 1", res.Stats.ExcludedRows)
	}
	if len(res.Transactions) != 1 || res.Transactions[0].SourceID != "keep" {
		t.Errorf("only keep should remain, got %d rows", len(res.Transactions))
	}
}

func TestMapTxExcludedCategoryById(t *testing.T) {
	ex := mtxRow("cat-drop", "acc-1", -100, "2026-12-01")
	ex.Category = strp("cat-ex")
	res := mtxMustMap(t, mtxExport(ex), Filters{ExcludeCategories: []string{"cat-ex"}})
	if res.Stats.ExcludedRows != 1 || len(res.Transactions) != 0 {
		t.Errorf("ExcludedRows=%d rows=%d, want 1 and 0", res.Stats.ExcludedRows, len(res.Transactions))
	}
}

func TestMapTxZeroStandardSkipped(t *testing.T) {
	res := mtxMustMap(t, mtxExport(mtxRow("z", "acc-1", 0, "2026-12-01")), Filters{})
	if res.Stats.ZeroSkipped != 1 || len(res.Transactions) != 0 {
		t.Errorf("ZeroSkipped=%d rows=%d, want 1 and 0", res.Stats.ZeroSkipped, len(res.Transactions))
	}
}

func TestMapTxZeroParentSkipsChildren(t *testing.T) {
	parent := mtxRow("zp", "acc-1", 0, "2026-12-01")
	parent.IsParent = boolp(true)
	parent.Subtransactions = []Transaction{
		{ID: "zc1", Amount: 0, Category: strp("cat-ok")},
	}
	res := mtxMustMap(t, mtxExport(parent), Filters{})
	if len(res.Transactions) != 0 {
		t.Errorf("zero parent produced %d rows, want 0", len(res.Transactions))
	}
	if res.Stats.Children != 0 || res.Stats.SplitParents != 0 {
		t.Errorf("Children=%d SplitParents=%d, want 0 and 0", res.Stats.Children, res.Stats.SplitParents)
	}
}

func TestMapTxPayeeResolvedById(t *testing.T) {
	known := mtxRow("p-known", "acc-1", -100, "2026-12-01")
	known.Payee = strp("pay-1")
	unknown := mtxRow("p-unknown", "acc-1", -100, "2026-12-01")
	unknown.Payee = strp("pay-gone")

	e := mtxExport(known, unknown)
	e.Payees = []Payee{{ID: "pay-1", Name: strp("Grocer")}}
	res := mtxMustMap(t, e, Filters{})
	if res.Transactions[0].Name != "Grocer" {
		t.Errorf("known payee Name = %q, want Grocer", res.Transactions[0].Name)
	}
	if res.Transactions[1].Name != "" {
		t.Errorf("unknown payee Name = %q, want empty", res.Transactions[1].Name)
	}
}

func TestMapTxBadDateNamesIndex(t *testing.T) {
	cases := []string{"2026-12-03T00:00:00", "2026-02-30", ""}
	for _, d := range cases {
		e := mtxExport(mtxRow("ok", "acc-1", -100, "2026-12-01"), mtxRow("bad", "acc-1", -100, d))
		_, err := MapTransactions(e, Filters{})
		if err == nil || !strings.Contains(err.Error(), "transactions[1]") {
			t.Errorf("date %q: want error naming transactions[1], got %v", d, err)
		}
	}
}
