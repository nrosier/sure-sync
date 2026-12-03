package state

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Pair is one row of sync_pairs: a bank-to-bank transfer stored as one unit.
// Both legs are created, updated, and deleted together.
type Pair struct {
	Source       string
	PairID       string
	LegASourceID string
	LegBSourceID string
	SureIDA      string
	SureIDB      string
	AccountA     string // Sure account ID of leg A
	AccountB     string // Sure account ID of leg B
	PayloadHash  string
	IsDeleted    bool
	LastSyncedAt time.Time
}

// GetPair returns the sync_pairs row for the key. found is false, with no
// error, when no row exists.
func (s *Store) GetPair(source, pairID string) (Pair, bool, error) {
	var (
		p        Pair
		deleted  int
		syncedAt string
	)
	err := s.db.QueryRow(
		`SELECT source, pair_id, leg_a_source_id, leg_b_source_id, sure_id_a, sure_id_b,
		        account_a, account_b, payload_hash, is_deleted, last_synced_at
		   FROM sync_pairs
		  WHERE source = ? AND pair_id = ?`,
		source, pairID,
	).Scan(&p.Source, &p.PairID, &p.LegASourceID, &p.LegBSourceID, &p.SureIDA, &p.SureIDB,
		&p.AccountA, &p.AccountB, &p.PayloadHash, &deleted, &syncedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Pair{}, false, nil
	}
	if err != nil {
		return Pair{}, false, fmt.Errorf("get pair: %w", err)
	}
	t, err := time.Parse(time.RFC3339, syncedAt)
	if err != nil {
		return Pair{}, false, fmt.Errorf("parse last_synced_at: %w", err)
	}
	p.IsDeleted = deleted != 0
	p.LastSyncedAt = t
	return p, true, nil
}

// UpsertPair inserts the pair or replaces the existing one with the same key.
func (s *Store) UpsertPair(p Pair) error {
	deleted := 0
	if p.IsDeleted {
		deleted = 1
	}
	_, err := s.db.Exec(
		`INSERT INTO sync_pairs
		     (source, pair_id, leg_a_source_id, leg_b_source_id, sure_id_a, sure_id_b,
		      account_a, account_b, payload_hash, is_deleted, last_synced_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (source, pair_id) DO UPDATE SET
		     leg_a_source_id = excluded.leg_a_source_id,
		     leg_b_source_id = excluded.leg_b_source_id,
		     sure_id_a = excluded.sure_id_a,
		     sure_id_b = excluded.sure_id_b,
		     account_a = excluded.account_a,
		     account_b = excluded.account_b,
		     payload_hash = excluded.payload_hash,
		     is_deleted = excluded.is_deleted,
		     last_synced_at = excluded.last_synced_at`,
		p.Source, p.PairID, p.LegASourceID, p.LegBSourceID, p.SureIDA, p.SureIDB,
		p.AccountA, p.AccountB, p.PayloadHash, deleted, formatTime(p.LastSyncedAt),
	)
	if err != nil {
		return fmt.Errorf("upsert pair: %w", err)
	}
	return nil
}

// MarkPairDeleted sets is_deleted = 1 on an existing pair. It returns an error
// when no row matches the key.
func (s *Store) MarkPairDeleted(source, pairID string) error {
	res, err := s.db.Exec(
		`UPDATE sync_pairs SET is_deleted = 1 WHERE source = ? AND pair_id = ?`,
		source, pairID,
	)
	if err != nil {
		return fmt.Errorf("mark pair deleted: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("mark pair deleted: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("mark pair deleted: no pair for %s/%s", source, pairID)
	}
	return nil
}

// ListPairs returns the sync_pairs rows for the source. Rows with
// is_deleted = 1 are omitted unless includeDeleted is true.
func (s *Store) ListPairs(source string, includeDeleted bool) ([]Pair, error) {
	query := `SELECT source, pair_id, leg_a_source_id, leg_b_source_id, sure_id_a, sure_id_b,
	                 account_a, account_b, payload_hash, is_deleted, last_synced_at
	            FROM sync_pairs
	           WHERE source = ?`
	if !includeDeleted {
		query += ` AND is_deleted = 0`
	}
	query += ` ORDER BY pair_id`
	rows, err := s.db.Query(query, source)
	if err != nil {
		return nil, fmt.Errorf("list pairs: %w", err)
	}
	defer rows.Close()
	var out []Pair
	for rows.Next() {
		var (
			p        Pair
			deleted  int
			syncedAt string
		)
		if err := rows.Scan(&p.Source, &p.PairID, &p.LegASourceID, &p.LegBSourceID, &p.SureIDA, &p.SureIDB,
			&p.AccountA, &p.AccountB, &p.PayloadHash, &deleted, &syncedAt); err != nil {
			return nil, fmt.Errorf("list pairs: %w", err)
		}
		t, err := time.Parse(time.RFC3339, syncedAt)
		if err != nil {
			return nil, fmt.Errorf("parse last_synced_at: %w", err)
		}
		p.IsDeleted = deleted != 0
		p.LastSyncedAt = t
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list pairs: %w", err)
	}
	return out, nil
}
