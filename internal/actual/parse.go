package actual

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
)

// supportedVersion is the only export format version this reader accepts.
const supportedVersion = 1

var (
	amountPattern = regexp.MustCompile(`^-?\d+$`)
	datePattern   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

// ParseExport decodes the helper's JSON export and applies strict format
// checks. It applies no business rules (tags, transfers, splits, exclusions).
// Errors name a stage or a transaction index, never a payee, id, or value.
func ParseExport(r io.Reader) (Export, error) {
	dec := json.NewDecoder(r)
	var raw rawExport
	if err := dec.Decode(&raw); err != nil {
		return Export{}, fmt.Errorf("decode actual export: %w", err)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return Export{}, errors.New("decode actual export: unexpected data after export object")
	}

	if raw.Version != supportedVersion {
		return Export{}, fmt.Errorf("unsupported actual export version %d", raw.Version)
	}
	switch raw.Status {
	case "error":
		return Export{}, fmt.Errorf("actual export failed at stage %s", raw.Stage)
	case "ok":
	default:
		return Export{}, errors.New("unexpected actual export status")
	}

	txs, err := convertTransactions(raw.Transactions)
	if err != nil {
		return Export{}, err
	}

	return Export{
		Version:        raw.Version,
		Status:         raw.Status,
		ExportedAt:     raw.ExportedAt,
		Accounts:       raw.Accounts,
		CategoryGroups: raw.CategoryGroups,
		Categories:     raw.Categories,
		Payees:         raw.Payees,
		Transactions:   txs,
		Preferences:    raw.Preferences,
	}, nil
}

// convertTransactions validates and converts each top-level transaction.
// Split children share the index of their parent in error messages.
func convertTransactions(in []rawTransaction) ([]Transaction, error) {
	if in == nil {
		return nil, nil
	}
	out := make([]Transaction, 0, len(in))
	for i, rt := range in {
		tx, err := convertTransaction(rt, i, false)
		if err != nil {
			return nil, err
		}
		out = append(out, tx)
	}
	return out, nil
}

func convertTransaction(rt rawTransaction, index int, child bool) (Transaction, error) {
	// Child errors name the parent's index, so no child position is leaked.
	label := fmt.Sprintf("transactions[%d]", index)
	if child {
		label = fmt.Sprintf("transactions[%d] subtransaction", index)
	}

	cents, ok := parseCents(rt.Amount)
	if !ok {
		return Transaction{}, fmt.Errorf("%s: amount is not an integer", label)
	}
	if !child {
		if rt.Date == nil || !datePattern.MatchString(*rt.Date) {
			return Transaction{}, fmt.Errorf("%s: date is not YYYY-MM-DD", label)
		}
	} else if rt.Date != nil && !datePattern.MatchString(*rt.Date) {
		return Transaction{}, fmt.Errorf("%s: date is not YYYY-MM-DD", label)
	}

	tx := Transaction{
		ID:                  rt.ID,
		AccountID:           rt.AccountID,
		Account:             rt.Account,
		Amount:              cents,
		Category:            rt.Category,
		Payee:               rt.Payee,
		Notes:               rt.Notes,
		IsParent:            rt.IsParent,
		IsChild:             rt.IsChild,
		ParentID:            rt.ParentID,
		TransferID:          rt.TransferID,
		Tombstone:           rt.Tombstone,
		Cleared:             rt.Cleared,
		Reconciled:          rt.Reconciled,
		StartingBalanceFlag: rt.StartingBalanceFlag,
		ImportedID:          rt.ImportedID,
		Error:               rt.Error,
	}
	if rt.Date != nil {
		tx.Date = *rt.Date
	}
	if rt.Subtransactions != nil {
		tx.Subtransactions = make([]Transaction, 0, len(rt.Subtransactions))
		for _, sub := range rt.Subtransactions {
			c, err := convertTransaction(sub, index, true)
			if err != nil {
				return Transaction{}, err
			}
			tx.Subtransactions = append(tx.Subtransactions, c)
		}
	}
	return tx, nil
}

// parseCents accepts only a plain integer literal (optional minus sign, no
// decimal point or exponent) that fits in int64.
func parseCents(n json.Number) (int64, bool) {
	s := n.String()
	if !amountPattern.MatchString(s) {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
