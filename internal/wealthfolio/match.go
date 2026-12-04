package wealthfolio

import (
	"fmt"
	"sort"
	"time"

	"sure-sync/internal/domain"
)

// transferWindowDays is the inclusive calendar-day window within which a
// Wealthfolio transfer leg may match its Actual bank side.
const transferWindowDays = 2

// dateLayout is the plain calendar date format used by domain.Transaction.Date.
const dateLayout = "2006-01-02"

// TransferMatch pairs a Wealthfolio transfer leg with its Actual bank side.
type TransferMatch struct {
	WF     domain.Transaction
	Actual domain.Transaction
}

// MatchTransfers pairs Wealthfolio transfer legs with Actual bank rows.
//
// A candidate pair qualifies only when the absolute amounts are equal, the
// natures are opposite (income with expense, or expense with income), the
// dates are at most transferWindowDays apart, and pairs maps the Wealthfolio
// account to the Actual account. Matching is one-to-one. Wealthfolio rows are
// processed in (date, SourceID) order, and each takes the candidate with the
// smallest absolute day difference, ties broken by Actual SourceID ascending.
//
// It returns the matches in processing order and the number of Wealthfolio
// rows that found no match. A malformed date on any row is an error that names
// only the row's position index.
func MatchTransfers(wf []domain.Transaction, actual []domain.Transaction, pairs map[string]string) (matched []TransferMatch, unmatched int, err error) {
	wfDates, err := parseDates("wealthfolio", wf)
	if err != nil {
		return nil, 0, err
	}
	actDates, err := parseDates("actual", actual)
	if err != nil {
		return nil, 0, err
	}

	order := make([]int, len(wf))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := order[i], order[j]
		if !wfDates[a].Equal(wfDates[b]) {
			return wfDates[a].Before(wfDates[b])
		}
		return wf[a].SourceID < wf[b].SourceID
	})

	used := make([]bool, len(actual))
	for _, wi := range order {
		w := wf[wi]
		acct, ok := pairs[w.AccountSourceID]
		if !ok {
			unmatched++
			continue
		}

		best := -1
		bestDiff := 0
		for ai, a := range actual {
			if used[ai] || a.AccountSourceID != acct {
				continue
			}
			if !w.Amount.Abs().Equal(a.Amount.Abs()) || !oppositeNature(w.Nature, a.Nature) {
				continue
			}
			diff := dayDiff(wfDates[wi], actDates[ai])
			if diff > transferWindowDays {
				continue
			}
			if best == -1 || diff < bestDiff || (diff == bestDiff && a.SourceID < actual[best].SourceID) {
				best = ai
				bestDiff = diff
			}
		}

		if best == -1 {
			unmatched++
			continue
		}
		used[best] = true
		matched = append(matched, TransferMatch{WF: w, Actual: actual[best]})
	}

	return matched, unmatched, nil
}

// parseDates parses every row's Date, failing on the first malformed value.
// The error names the side and position index only, never the value.
func parseDates(side string, rows []domain.Transaction) ([]time.Time, error) {
	out := make([]time.Time, len(rows))
	for i, r := range rows {
		t, err := time.Parse(dateLayout, r.Date)
		if err != nil {
			return nil, fmt.Errorf("%s row %d: malformed date", side, i)
		}
		out[i] = t
	}
	return out, nil
}

// oppositeNature reports whether a and b are the two different directions.
func oppositeNature(a, b domain.Nature) bool {
	return (a == domain.NatureIncome && b == domain.NatureExpense) ||
		(a == domain.NatureExpense && b == domain.NatureIncome)
}

// dayDiff returns the absolute number of calendar days between two dates.
// Both values come from time.Parse of a date-only layout (UTC), so the
// difference is an exact multiple of 24 hours.
func dayDiff(a, b time.Time) int {
	d := int(a.Sub(b) / (24 * time.Hour))
	if d < 0 {
		return -d
	}
	return d
}
