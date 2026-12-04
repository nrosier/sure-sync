package sure

import (
	"errors"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"sure-sync/internal/domain"
	"sure-sync/internal/state"
)

// This file is pure: it makes no network calls and imports no HTTP package.
// The engine fills a Resolver from Sure's list endpoints and passes it in.

// Resolver maps source ids to Sure UUIDs. The engine fills it before mapping.
type Resolver struct {
	// Accounts maps an Actual account source id to a Sure account UUID.
	Accounts map[string]string
	// Categories maps an Actual category source id to a Sure category UUID.
	Categories map[string]string
	// Tags maps a lowercased tag name to a Sure tag UUID.
	Tags map[string]string
}

// externalIDPrefix marks external_id values as coming from Actual.
const externalIDPrefix = "actual:"

// valuationNotes is the note sure-sync writes on reconciliation valuations.
const valuationNotes = "sure-sync reconciliation"

// splitFallbackName names a split parent with a blank payee when its children
// do not share one payee name.
const splitFallbackName = "Split transaction"

// dateLayout is the only accepted date format.
const dateLayout = "2006-01-02"

// MapTransaction maps a standalone transaction (no transfer peer) to a
// TransactionRequest.
func MapTransaction(t domain.Transaction, r Resolver) (TransactionRequest, error) {
	return MapTransactionWithPeer(t, "", r)
}

// MapTransactionWithPeer maps one leg of a linked transfer. peerAccountSourceID
// is the Actual account of the other leg; it is resolved to the Sure account
// that goes into transfer_account_id. An empty peer means no transfer link.
func MapTransactionWithPeer(t domain.Transaction, peerAccountSourceID string, r Resolver) (TransactionRequest, error) {
	accountID, ok := r.Accounts[t.AccountSourceID]
	if !ok {
		return TransactionRequest{}, errors.New("unresolved account")
	}
	if t.Amount.IsNegative() {
		return TransactionRequest{}, errors.New("transaction amount must not be negative")
	}
	if t.Nature != domain.NatureIncome && t.Nature != domain.NatureExpense {
		return TransactionRequest{}, errors.New("transaction nature must be income or expense")
	}
	if t.Currency == "" {
		return TransactionRequest{}, errors.New("transaction currency is empty")
	}
	date, err := formatDate(t.Date)
	if err != nil {
		return TransactionRequest{}, err
	}

	req := TransactionRequest{
		AccountID:  accountID,
		Date:       date,
		Amount:     t.Amount,
		Name:       t.Name,
		Nature:     string(t.Nature),
		Notes:      t.Notes,
		Currency:   t.Currency,
		ExternalID: externalIDPrefix + t.SourceID,
	}

	if t.CategorySourceID != "" {
		categoryID, ok := r.Categories[t.CategorySourceID]
		if !ok {
			return TransactionRequest{}, errors.New("unresolved category")
		}
		req.CategoryID = categoryID
	}

	tagIDs, err := resolveTags(t.TagNames, r.Tags)
	if err != nil {
		return TransactionRequest{}, err
	}
	req.TagIDs = tagIDs

	if peerAccountSourceID != "" {
		peerID, ok := r.Accounts[peerAccountSourceID]
		if !ok {
			return TransactionRequest{}, errors.New("unresolved account")
		}
		req.TransferAccountID = peerID
	}
	return req, nil
}

// MapSplit maps a split parent and its kept children. The parent request
// carries the net absolute amount. Each child becomes a SplitLine. Children
// must sum to the parent using signed amounts (income positive, expense
// negative).
//
// When parent.ChildrenExcluded is true, some children were dropped by an
// exclusion, so the signed sum check is skipped and the kept children are
// returned as the split lines. A parent with ChildrenExcluded and no kept
// children returns an error, because a split needs at least one line; the
// caller decides to skip such a parent and count it.
func MapSplit(parent domain.Transaction, children []domain.Transaction, r Resolver) (TransactionRequest, []SplitLine, error) {
	parentReq, err := MapTransaction(parent, r)
	if err != nil {
		return TransactionRequest{}, nil, err
	}

	if strings.TrimSpace(parentReq.Name) == "" {
		parentReq.Name = splitParentName(children)
	}

	lines := make([]SplitLine, 0, len(children))
	childSum := decimal.Zero
	for _, c := range children {
		if !c.Amount.IsPositive() {
			return TransactionRequest{}, nil, errors.New("split child amount must be positive")
		}
		if c.Nature != domain.NatureIncome && c.Nature != domain.NatureExpense {
			return TransactionRequest{}, nil, errors.New("split child nature must be income or expense")
		}
		childSum = childSum.Add(signed(c.Amount, c.Nature))

		line := SplitLine{Amount: c.Amount, Name: c.Name}
		if c.CategorySourceID != "" {
			categoryID, ok := r.Categories[c.CategorySourceID]
			if !ok {
				return TransactionRequest{}, nil, errors.New("unresolved category")
			}
			line.CategoryID = categoryID
		}
		lines = append(lines, line)
	}

	if parent.ChildrenExcluded {
		if len(lines) == 0 {
			return TransactionRequest{}, nil, errors.New("split has no kept children")
		}
		return parentReq, lines, nil
	}
	if !childSum.Equal(signed(parentReq.Amount, parent.Nature)) {
		return TransactionRequest{}, nil, errors.New("split children do not sum to parent")
	}
	return parentReq, lines, nil
}

// splitParentName names a split parent whose payee is blank, because Sure
// rejects a blank name. It is the children's payee name when every child has
// the same non-blank one, otherwise splitFallbackName. A parent with a payee
// never reaches it, so its request and hash are unchanged.
func splitParentName(children []domain.Transaction) string {
	if len(children) == 0 {
		return splitFallbackName
	}
	name := strings.TrimSpace(children[0].Name)
	for _, c := range children {
		if name == "" || strings.TrimSpace(c.Name) != name {
			return splitFallbackName
		}
	}
	return children[0].Name
}

// MapValuation maps a reconciliation valuation for an account.
func MapValuation(accountSourceID string, amount decimal.Decimal, date string, r Resolver) (ValuationRequest, error) {
	accountID, ok := r.Accounts[accountSourceID]
	if !ok {
		return ValuationRequest{}, errors.New("unresolved account")
	}
	d, err := formatDate(date)
	if err != nil {
		return ValuationRequest{}, err
	}
	return ValuationRequest{
		AccountID: accountID,
		Amount:    amount,
		Date:      d,
		Notes:     valuationNotes,
	}, nil
}

// Hash returns the SHA-256 payload hash of a request DTO. It hashes the
// mapped request, so the hash covers resolved ids. The hash changes whenever
// any mapped field changes, including the account, category, tag, or transfer
// ids. Equal requests always produce equal hashes.
func Hash(v any) (string, error) {
	return state.PayloadHash(v)
}

// resolveTags maps tag names to Sure tag ids through the lowercased lookup.
// It returns nil when there are no tags.
func resolveTags(names []string, tags map[string]string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(names))
	for _, name := range names {
		id, ok := tags[strings.ToLower(name)]
		if !ok {
			return nil, errors.New("unresolved tag")
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// formatDate validates a YYYY-MM-DD date and returns it unchanged. The error
// names no value.
func formatDate(s string) (string, error) {
	if _, err := time.Parse(dateLayout, s); err != nil {
		return "", errors.New("date is not YYYY-MM-DD")
	}
	return s, nil
}

// signed returns +amount for income and -amount for expense.
func signed(amount decimal.Decimal, nature domain.Nature) decimal.Decimal {
	if nature == domain.NatureExpense {
		return amount.Neg()
	}
	return amount
}
