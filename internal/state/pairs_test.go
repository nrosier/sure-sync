package state

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func samplePair(synced time.Time) Pair {
	return Pair{
		Source:       "actual",
		PairID:       "pair-1",
		LegASourceID: "tx-a",
		LegBSourceID: "tx-b",
		SureIDA:      "sure-a",
		SureIDB:      "sure-b",
		PayloadHash:  "hash-1",
		LastSyncedAt: synced,
	}
}

func TestPairRoundTrip(t *testing.T) {
	s := openTempStore(t)
	synced := time.Date(2026, 12, 3, 10, 30, 0, 0, time.UTC)
	want := samplePair(synced)
	if err := s.UpsertPair(want); err != nil {
		t.Fatalf("UpsertPair: %v", err)
	}

	got, found, err := s.GetPair("actual", "pair-1")
	if err != nil {
		t.Fatalf("GetPair: %v", err)
	}
	if !found {
		t.Fatal("found = false after upsert")
	}
	if !got.LastSyncedAt.Equal(synced) {
		t.Errorf("LastSyncedAt = %v, want %v", got.LastSyncedAt, synced)
	}
	got.LastSyncedAt = want.LastSyncedAt
	if got != want {
		t.Errorf("round trip mismatch:\n got %+v\nwant %+v", got, want)
	}
}

func TestGetPairMissing(t *testing.T) {
	s := openTempStore(t)
	_, found, err := s.GetPair("actual", "missing")
	if err != nil {
		t.Fatalf("GetPair returned error: %v", err)
	}
	if found {
		t.Error("found = true for missing pair, want false")
	}
}

func TestMarkPairDeleted(t *testing.T) {
	s := openTempStore(t)
	if err := s.UpsertPair(samplePair(time.Now())); err != nil {
		t.Fatalf("UpsertPair: %v", err)
	}
	if err := s.MarkPairDeleted("actual", "pair-1"); err != nil {
		t.Fatalf("MarkPairDeleted: %v", err)
	}

	got, found, err := s.GetPair("actual", "pair-1")
	if err != nil || !found {
		t.Fatalf("GetPair after delete: found=%v err=%v", found, err)
	}
	if !got.IsDeleted {
		t.Error("IsDeleted = false, want true")
	}

	active, err := s.ListPairs("actual", false)
	if err != nil {
		t.Fatalf("ListPairs(false): %v", err)
	}
	if len(active) != 0 {
		t.Errorf("ListPairs(false) returned %d pairs, want 0", len(active))
	}

	all, err := s.ListPairs("actual", true)
	if err != nil {
		t.Fatalf("ListPairs(true): %v", err)
	}
	if len(all) != 1 || all[0].PairID != "pair-1" {
		t.Errorf("ListPairs(true) = %+v, want one pair-1", all)
	}
}

func TestMarkPairDeletedMissingIsError(t *testing.T) {
	s := openTempStore(t)
	if err := s.MarkPairDeleted("actual", "nope"); err == nil {
		t.Error("MarkPairDeleted on missing pair returned nil error")
	}
}

func TestListEntitiesFilter(t *testing.T) {
	s := openTempStore(t)
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	for _, id := range []string{"acc-1", "acc-2"} {
		if err := s.UpsertEntity(Entity{
			Source: "actual", EntityType: "account", SourceID: id,
			SureID: "sure-" + id, PayloadHash: "h", LastSyncedAt: now,
		}); err != nil {
			t.Fatalf("UpsertEntity %s: %v", id, err)
		}
	}
	if err := s.MarkDeleted("actual", "account", "acc-2", now); err != nil {
		t.Fatalf("MarkDeleted: %v", err)
	}

	active, err := s.ListEntities("actual", "account", false)
	if err != nil {
		t.Fatalf("ListEntities(false): %v", err)
	}
	if len(active) != 1 || active[0].SourceID != "acc-1" {
		t.Errorf("ListEntities(false) = %+v, want only acc-1", active)
	}

	all, err := s.ListEntities("actual", "account", true)
	if err != nil {
		t.Fatalf("ListEntities(true): %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("ListEntities(true) returned %d rows, want 2", len(all))
	}
	var sawDeleted bool
	for _, e := range all {
		if e.SourceID == "acc-2" && e.IsDeleted {
			sawDeleted = true
		}
	}
	if !sawDeleted {
		t.Error("ListEntities(true) did not include deleted acc-2 with IsDeleted set")
	}
}

func TestOpenReadOnlyMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent.db")
	if _, err := OpenReadOnly(path); err == nil {
		t.Fatal("OpenReadOnly on missing file returned nil error")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("file exists after OpenReadOnly, stat err = %v", err)
	}
}

func TestOpenReadOnlyNoDDL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sync_state.db")
	w, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	synced := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	if err := w.UpsertPair(samplePair(synced)); err != nil {
		t.Fatalf("UpsertPair: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = ro.Close() })

	got, found, err := ro.GetPair("actual", "pair-1")
	if err != nil || !found {
		t.Fatalf("GetPair on read-only store: found=%v err=%v", found, err)
	}
	if got.SureIDB != "sure-b" {
		t.Errorf("SureIDB = %q, want sure-b", got.SureIDB)
	}

	if err := ro.UpsertPair(samplePair(synced)); err == nil {
		t.Error("UpsertPair on read-only store returned nil error")
	}
}

func TestOpenReadOnlyDoesNotCreateSyncPairs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE sync_entities (
	    source TEXT NOT NULL,
	    entity_type TEXT NOT NULL,
	    source_id TEXT NOT NULL,
	    sure_id TEXT NOT NULL,
	    payload_hash TEXT NOT NULL,
	    is_deleted INTEGER NOT NULL DEFAULT 0,
	    last_synced_at DATETIME NOT NULL,
	    PRIMARY KEY (source, entity_type, source_id)
	)`); err != nil {
		t.Fatalf("create sync_entities: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = ro.Close() })

	var n int
	if err := ro.db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'sync_pairs'`,
	).Scan(&n); err != nil {
		t.Fatalf("query sqlite_master: %v", err)
	}
	if n != 0 {
		t.Error("OpenReadOnly created sync_pairs; want no DDL")
	}
}

func TestPairAccountsRoundTrip(t *testing.T) {
	s := openTempStore(t)
	want := samplePair(time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC))
	want.AccountA = "acct-a"
	want.AccountB = "acct-b"
	if err := s.UpsertPair(want); err != nil {
		t.Fatalf("UpsertPair: %v", err)
	}

	got, found, err := s.GetPair("actual", "pair-1")
	if err != nil || !found {
		t.Fatalf("GetPair: found=%v err=%v", found, err)
	}
	if got.AccountA != "acct-a" || got.AccountB != "acct-b" {
		t.Errorf("accounts = (%q, %q), want (acct-a, acct-b)", got.AccountA, got.AccountB)
	}

	listed, err := s.ListPairs("actual", false)
	if err != nil {
		t.Fatalf("ListPairs: %v", err)
	}
	if len(listed) != 1 || listed[0].AccountA != "acct-a" || listed[0].AccountB != "acct-b" {
		t.Errorf("ListPairs accounts = %+v, want acct-a/acct-b", listed)
	}
}

func TestPairMigrationAddsAccountColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE sync_pairs (
	    source TEXT NOT NULL,
	    pair_id TEXT NOT NULL,
	    leg_a_source_id TEXT NOT NULL,
	    leg_b_source_id TEXT NOT NULL,
	    sure_id_a TEXT NOT NULL,
	    sure_id_b TEXT NOT NULL,
	    payload_hash TEXT NOT NULL,
	    is_deleted INTEGER NOT NULL DEFAULT 0,
	    last_synced_at DATETIME NOT NULL,
	    PRIMARY KEY (source, pair_id)
	)`); err != nil {
		t.Fatalf("create old sync_pairs: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO sync_pairs
	    (source, pair_id, leg_a_source_id, leg_b_source_id, sure_id_a, sure_id_b,
	     payload_hash, is_deleted, last_synced_at)
	    VALUES ('actual', 'pair-1', 'tx-a', 'tx-b', 'sure-a', 'sure-b', 'hash-1', 0, '2026-12-03T10:00:00Z')`); err != nil {
		t.Fatalf("insert old pair: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	cols := map[string]bool{}
	rows, err := s.db.Query(`PRAGMA table_info(sync_pairs)`)
	if err != nil {
		t.Fatalf("PRAGMA table_info: %v", err)
	}
	for rows.Next() {
		var (
			cid     int
			name    string
			colType string
			notNull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		cols[name] = true
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close rows: %v", err)
	}
	for _, want := range []string{"account_a", "account_b"} {
		if !cols[want] {
			t.Errorf("sync_pairs missing column %s after migration", want)
		}
	}

	got, found, err := s.GetPair("actual", "pair-1")
	if err != nil || !found {
		t.Fatalf("GetPair on migrated row: found=%v err=%v", found, err)
	}
	if got.SureIDB != "sure-b" || got.AccountA != "" || got.AccountB != "" {
		t.Errorf("migrated pair = %+v, want sure-b with empty accounts", got)
	}
}

func TestPairMigrationIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sync_state.db")
	first, err := Open(path)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	second, err := Open(path)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
