package wealthfolio

import (
	"math/rand"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"sure-sync/internal/domain"
)

// xferTx builds a synthetic transaction for the transfer matcher tests.
func xferTx(sourceID, acct string, amount string, nature domain.Nature, date string) domain.Transaction {
	return domain.Transaction{
		SourceID:        sourceID,
		AccountSourceID: acct,
		Amount:          decimal.RequireFromString(amount),
		Nature:          nature,
		Date:            date,
	}
}

func TestMatchTransfersExact(t *testing.T) {
	wf := []domain.Transaction{xferTx("w1", "wf-acct", "100.00", domain.NatureIncome, "2026-03-10")}
	act := []domain.Transaction{xferTx("a1", "bank-acct", "100.00", domain.NatureExpense, "2026-03-10")}
	pairs := map[string]string{"wf-acct": "bank-acct"}

	matched, unmatched, err := MatchTransfers(wf, act, pairs)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(matched) != 1 || unmatched != 0 {
		t.Fatalf("matched=%d unmatched=%d, want matched=1 unmatched=0", len(matched), unmatched)
	}
	if matched[0].WF.SourceID != "w1" || matched[0].Actual.SourceID != "a1" {
		t.Fatalf("wrong pair: wf=%q actual=%q", matched[0].WF.SourceID, matched[0].Actual.SourceID)
	}
}

func TestMatchTransfersTwoDayBoundary(t *testing.T) {
	wf := []domain.Transaction{xferTx("w1", "wf-acct", "50", domain.NatureExpense, "2026-03-10")}
	act := []domain.Transaction{xferTx("a1", "bank-acct", "50", domain.NatureIncome, "2026-03-12")}
	pairs := map[string]string{"wf-acct": "bank-acct"}

	matched, unmatched, err := MatchTransfers(wf, act, pairs)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(matched) != 1 || unmatched != 0 {
		t.Fatalf("matched=%d unmatched=%d, want matched=1 unmatched=0", len(matched), unmatched)
	}
}

func TestMatchTransfersThreeDaysUnmatched(t *testing.T) {
	wf := []domain.Transaction{xferTx("w1", "wf-acct", "50", domain.NatureExpense, "2026-03-10")}
	act := []domain.Transaction{xferTx("a1", "bank-acct", "50", domain.NatureIncome, "2026-03-13")}
	pairs := map[string]string{"wf-acct": "bank-acct"}

	matched, unmatched, err := MatchTransfers(wf, act, pairs)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(matched) != 0 || unmatched != 1 {
		t.Fatalf("matched=%d unmatched=%d, want matched=0 unmatched=1", len(matched), unmatched)
	}
}

func TestMatchTransfersSameSignUnmatched(t *testing.T) {
	wf := []domain.Transaction{xferTx("w1", "wf-acct", "75", domain.NatureIncome, "2026-03-10")}
	act := []domain.Transaction{xferTx("a1", "bank-acct", "75", domain.NatureIncome, "2026-03-10")}
	pairs := map[string]string{"wf-acct": "bank-acct"}

	matched, unmatched, err := MatchTransfers(wf, act, pairs)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(matched) != 0 || unmatched != 1 {
		t.Fatalf("matched=%d unmatched=%d, want matched=0 unmatched=1", len(matched), unmatched)
	}
}

func TestMatchTransfersWrongAccountUnmatched(t *testing.T) {
	wf := []domain.Transaction{xferTx("w1", "wf-acct", "20", domain.NatureExpense, "2026-03-10")}
	act := []domain.Transaction{xferTx("a1", "bank-acct", "20", domain.NatureIncome, "2026-03-10")}
	pairs := map[string]string{"wf-acct": "other-bank"}

	matched, unmatched, err := MatchTransfers(wf, act, pairs)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(matched) != 0 || unmatched != 1 {
		t.Fatalf("matched=%d unmatched=%d, want matched=0 unmatched=1", len(matched), unmatched)
	}
}

func TestMatchTransfersOneToOne(t *testing.T) {
	wf := []domain.Transaction{
		xferTx("w1", "wf-acct", "30", domain.NatureIncome, "2026-03-10"),
		xferTx("w2", "wf-acct", "30", domain.NatureIncome, "2026-03-10"),
	}
	act := []domain.Transaction{xferTx("a1", "bank-acct", "30", domain.NatureExpense, "2026-03-10")}
	pairs := map[string]string{"wf-acct": "bank-acct"}

	matched, unmatched, err := MatchTransfers(wf, act, pairs)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(matched) != 1 || unmatched != 1 {
		t.Fatalf("matched=%d unmatched=%d, want matched=1 unmatched=1", len(matched), unmatched)
	}
	if matched[0].WF.SourceID != "w1" {
		t.Fatalf("expected w1 to win by (date, SourceID) order, got %q", matched[0].WF.SourceID)
	}
}

func TestMatchTransfersDeterministic(t *testing.T) {
	wf := []domain.Transaction{
		xferTx("w1", "wf-acct", "10", domain.NatureIncome, "2026-03-10"),
		xferTx("w2", "wf-acct", "10", domain.NatureIncome, "2026-03-11"),
		xferTx("w3", "wf-acct", "99", domain.NatureExpense, "2026-03-09"),
	}
	act := []domain.Transaction{
		xferTx("a1", "bank-acct", "10", domain.NatureExpense, "2026-03-10"),
		xferTx("a2", "bank-acct", "10", domain.NatureExpense, "2026-03-12"),
		xferTx("a3", "bank-acct", "99", domain.NatureIncome, "2026-03-09"),
	}
	pairs := map[string]string{"wf-acct": "bank-acct"}

	first, firstUn, err := MatchTransfers(wf, act, pairs)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	rng := rand.New(rand.NewSource(1))
	for run := 0; run < 2; run++ {
		shuffledWF := append([]domain.Transaction(nil), wf...)
		shuffledAct := append([]domain.Transaction(nil), act...)
		rng.Shuffle(len(shuffledWF), func(i, j int) { shuffledWF[i], shuffledWF[j] = shuffledWF[j], shuffledWF[i] })
		rng.Shuffle(len(shuffledAct), func(i, j int) { shuffledAct[i], shuffledAct[j] = shuffledAct[j], shuffledAct[i] })

		again, againUn, err := MatchTransfers(shuffledWF, shuffledAct, pairs)
		if err != nil {
			t.Fatalf("unexpected error on shuffled run %d: %v", run, err)
		}
		if againUn != firstUn || len(again) != len(first) {
			t.Fatalf("run %d: matched=%d unmatched=%d, want matched=%d unmatched=%d", run, len(again), againUn, len(first), firstUn)
		}
		for i := range first {
			if first[i].WF.SourceID != again[i].WF.SourceID || first[i].Actual.SourceID != again[i].Actual.SourceID {
				t.Fatalf("run %d: pair %d differs: got (%q,%q) want (%q,%q)", run, i,
					again[i].WF.SourceID, again[i].Actual.SourceID, first[i].WF.SourceID, first[i].Actual.SourceID)
			}
		}
	}
}

func TestMatchTransfersMalformedDateErrors(t *testing.T) {
	const secretLike = "not-a-date-99.50"
	wf := []domain.Transaction{xferTx("w1", "wf-acct", "5", domain.NatureIncome, secretLike)}
	act := []domain.Transaction{xferTx("a1", "bank-acct", "5", domain.NatureExpense, "2026-03-10")}
	pairs := map[string]string{"wf-acct": "bank-acct"}

	_, _, err := MatchTransfers(wf, act, pairs)
	if err == nil {
		t.Fatal("expected error for malformed date, got nil")
	}
	if strings.Contains(err.Error(), secretLike) || strings.Contains(err.Error(), "99.50") {
		t.Fatalf("error echoes a date or amount value: %v", err)
	}
	if !strings.Contains(err.Error(), "row 0") {
		t.Fatalf("error should name the position index, got: %v", err)
	}
}

func TestMatchTransfersEmptyInputs(t *testing.T) {
	matched, unmatched, err := MatchTransfers(nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(matched) != 0 || unmatched != 0 {
		t.Fatalf("matched=%d unmatched=%d, want zeros", len(matched), unmatched)
	}
}
