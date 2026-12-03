package actual

import (
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"sure-sync/internal/domain"
)

// txEntry is one kept top-level row with its mapped split children.
type txEntry struct {
	raw       Transaction
	accountID string
	dom       domain.Transaction
	kids      []domain.Transaction
	linked    bool
}

// txLookups resolves account, category, and payee names by Actual id.
type txLookups struct {
	accountNames  map[string]string
	categoryNames map[string]string
	payeeNames    map[string]string
}

func newTxLookups(e Export) txLookups {
	lk := txLookups{
		accountNames:  make(map[string]string, len(e.Accounts)),
		categoryNames: make(map[string]string, len(e.Categories)+len(e.CategoryGroups)),
		payeeNames:    make(map[string]string, len(e.Payees)),
	}
	for _, a := range e.Accounts {
		if a.ID != "" {
			lk.accountNames[a.ID] = derefString(a.Name)
		}
	}
	for _, g := range e.CategoryGroups {
		if g.ID != "" {
			lk.categoryNames[g.ID] = derefString(g.Name)
		}
	}
	for _, c := range e.Categories {
		if c.ID != "" {
			lk.categoryNames[c.ID] = derefString(c.Name)
		}
	}
	for _, p := range e.Payees {
		if p.ID != "" {
			lk.payeeNames[p.ID] = derefString(p.Name)
		}
	}
	return lk
}

// MapTransactions converts exported Actual transactions into domain
// transactions. Amounts are integer cents, converted with decimal.New(amount,
// -2). Domain Amount is always non-negative: a negative amount becomes an
// "expense" with |amount|, and a positive amount becomes an "income" with the
// amount. Nature carries the sign.
//
// Rules, applied in this order to each top-level row:
//   - tombstone rows are dropped first (TombstonesDropped);
//   - is_child on a top-level row is an error;
//   - an invalid date is an error;
//   - rows in an excluded account or category are dropped (ExcludedRows);
//   - zero-amount rows are skipped (ZeroSkipped). A split parent with amount
//     zero is skipped together with its children.
//
// Split children come from subtransactions. Their signed sum must equal the
// parent's signed amount, unless a child was dropped by an exclusion; then the
// parent is kept and the check is skipped. Errors name the transaction index,
// never a payee or an id.
//
// A transfer is linked only when the target row exists among the kept rows,
// points back at this row, and sits in a different account. Linked legs share
// the smaller source id as TransferPairID. Other transfer rows are ordinary.
//
// Payee names are resolved by payee id; an unknown id gives an empty Name.
func MapTransactions(e Export, f Filters) (TxResult, error) {
	lk := newTxLookups(e)
	res := TxResult{Transactions: []domain.Transaction{}}
	res.Stats.TopLevel = len(e.Transactions)

	var entries []txEntry
	for i, tx := range e.Transactions {
		if derefBool(tx.Tombstone) {
			res.Stats.TombstonesDropped++
			continue
		}
		if derefBool(tx.IsChild) {
			return TxResult{}, fmt.Errorf("transactions[%d]: top-level row has is_child set", i)
		}
		if !validDate(tx.Date) {
			return TxResult{}, fmt.Errorf("transactions[%d]: date is not a valid YYYY-MM-DD date", i)
		}

		accountID := derefString(tx.AccountID)
		accountName := lk.accountNames[accountID]
		if accountName == "" {
			accountName = derefString(tx.Account)
		}
		if f.AccountExcluded(accountID, accountName) {
			res.Stats.ExcludedRows++
			continue
		}
		categoryID := derefString(tx.Category)
		if f.CategoryExcluded(categoryID, lk.categoryNames[categoryID]) {
			res.Stats.ExcludedRows++
			continue
		}
		if tx.Amount == 0 {
			res.Stats.ZeroSkipped++
			continue
		}

		en := txEntry{
			raw:       tx,
			accountID: accountID,
			dom:       lk.newTx(tx, accountID, tx.Date),
		}
		if derefBool(tx.IsParent) {
			kids, dropped, err := lk.mapChildren(i, tx, accountID, f, &res.Stats)
			if err != nil {
				return TxResult{}, err
			}
			en.kids = kids
			en.dom.IsSplitParent = true
			en.dom.ChildrenExcluded = dropped
		}
		entries = append(entries, en)
	}

	res.Stats.TransferPairs = linkTransfers(entries)

	for k := range entries {
		en := entries[k]
		if derefString(en.raw.TransferID) != "" && !en.linked {
			res.Stats.UnpairedTransfers++
		}
		if en.dom.IsSplitParent {
			res.Stats.SplitParents++
		}
		res.Transactions = append(res.Transactions, en.dom)
		for _, kid := range en.kids {
			res.Stats.Children++
			res.Transactions = append(res.Transactions, kid)
		}
	}
	return res, nil
}

// mapChildren converts the subtransactions of the split parent at index. It
// returns the kept children and whether any child was dropped by an exclusion.
// The sum check is applied only when no child was dropped; a parent with a
// dropped child is kept with ChildrenExcluded set by the caller.
func (lk txLookups) mapChildren(index int, parent Transaction, accountID string, f Filters, stats *TxStats) ([]domain.Transaction, bool, error) {
	var kids []domain.Transaction
	sum := decimal.Zero
	dropped := false
	for _, c := range parent.Subtransactions {
		date := parent.Date
		if c.Date != "" {
			if !validDate(c.Date) {
				return nil, false, fmt.Errorf("transactions[%d]: subtransaction date is not a valid YYYY-MM-DD date", index)
			}
			date = c.Date
		}
		categoryID := derefString(c.Category)
		if f.CategoryExcluded(categoryID, lk.categoryNames[categoryID]) {
			stats.ExcludedRows++
			dropped = true
			continue
		}
		if c.Amount == 0 {
			stats.ZeroSkipped++
			continue
		}
		sum = sum.Add(decimal.New(c.Amount, -2))
		kid := lk.newTx(c, accountID, date)
		kid.ParentSourceID = parent.ID
		kids = append(kids, kid)
	}
	if !dropped && !sum.Equal(decimal.New(parent.Amount, -2)) {
		return nil, false, fmt.Errorf("transactions[%d]: split children do not sum to parent amount", index)
	}
	return kids, dropped, nil
}

// newTx builds a domain transaction from one source row. The caller sets
// ParentSourceID and IsSplitParent where they apply.
func (lk txLookups) newTx(src Transaction, accountID, date string) domain.Transaction {
	notes := derefString(src.Notes)
	nature := domain.NatureIncome
	if src.Amount < 0 {
		nature = domain.NatureExpense
	}
	return domain.Transaction{
		Source:           "actual",
		SourceID:         src.ID,
		AccountSourceID:  accountID,
		Amount:           decimal.New(src.Amount, -2).Abs(),
		Nature:           nature,
		Date:             date,
		Name:             lk.payeeNames[derefString(src.Payee)],
		Notes:            notes,
		CategorySourceID: derefString(src.Category),
		TagNames:         ExtractTags(notes),
	}
}

// linkTransfers pairs two-way transfer rows in place and returns the number of
// pairs linked. Ambiguous ids (more than one kept row) never link.
func linkTransfers(entries []txEntry) int {
	byID := make(map[string]int, len(entries))
	ambiguous := make(map[string]bool)
	for k, en := range entries {
		if _, seen := byID[en.raw.ID]; seen {
			ambiguous[en.raw.ID] = true
		}
		byID[en.raw.ID] = k
	}

	pairs := 0
	for k := range entries {
		a := &entries[k]
		tid := derefString(a.raw.TransferID)
		if tid == "" || a.raw.ID == "" || a.linked || ambiguous[a.raw.ID] || ambiguous[tid] {
			continue
		}
		bi, ok := byID[tid]
		if !ok {
			continue
		}
		b := &entries[bi]
		if b.linked || derefString(b.raw.TransferID) != a.raw.ID || a.accountID == b.accountID {
			continue
		}
		pair := a.raw.ID
		if b.raw.ID < pair {
			pair = b.raw.ID
		}
		a.dom.TransferPairID = pair
		b.dom.TransferPairID = pair
		a.linked = true
		b.linked = true
		pairs++
	}
	return pairs
}

// validDate reports whether s is a YYYY-MM-DD string naming a real calendar date.
func validDate(s string) bool {
	if !datePattern.MatchString(s) {
		return false
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}
