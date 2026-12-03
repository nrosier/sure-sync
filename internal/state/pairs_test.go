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
