package state

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func openTempStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "sync_state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// tableColumns returns column name -> declared type for a table.
func tableColumns(t *testing.T, s *Store, table string) map[string]string {
	t.Helper()
	rows, err := s.db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		t.Fatalf("PRAGMA table_info(%s): %v", table, err)
	}
	defer rows.Close()
	cols := map[string]string{}
	for rows.Next() {
		var (
			cid     int
			name    string
			ctype   string
			notnull int
			dflt    any
			pk      int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		cols[name] = ctype
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate table_info: %v", err)
	}
	return cols
}

func TestOpen_CreatesSpecTables(t *testing.T) {
	s := openTempStore(t)

	wantEntities := map[string]string{
		"source":         "TEXT",
		"entity_type":    "TEXT",
		"source_id":      "TEXT",
		"sure_id":        "TEXT",
		"payload_hash":   "TEXT",
		"is_deleted":     "INTEGER",
		"last_synced_at": "DATETIME",
	}
	if got := tableColumns(t, s, "sync_entities"); !reflect.DeepEqual(got, wantEntities) {
		t.Errorf("sync_entities columns = %v, want %v", got, wantEntities)
	}

	wantRuns := map[string]string{
		"id":            "INTEGER",
		"started_at":    "DATETIME",
		"finished_at":   "DATETIME",
		"status":        "TEXT",
		"created_count": "INTEGER",
		"updated_count": "INTEGER",
		"deleted_count": "INTEGER",
		"error_message": "TEXT",
	}
	if got := tableColumns(t, s, "sync_runs"); !reflect.DeepEqual(got, wantRuns) {
		t.Errorf("sync_runs columns = %v, want %v", got, wantRuns)
	}
}

func TestOpenCreatesSyncPairs(t *testing.T) {
	s := openTempStore(t)

	got := tableColumns(t, s, "sync_pairs")
	for _, col := range []string{"leg_a_source_id", "sure_id_b", "payload_hash"} {
		if _, ok := got[col]; !ok {
			t.Errorf("sync_pairs missing column %q; columns = %v", col, got)
		}
	}
}

func TestOpen_ReopenIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sync_state.db")
	s1, err := Open(path)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	_ = s1.Close()
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("second Open on existing DB: %v", err)
	}
	_ = s2.Close()
}

func TestOpen_CreatesMissingDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "dir", "sync_state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = s.Close()
	info, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatalf("state directory not created: %v", err)
	}
	if !info.IsDir() {
		t.Fatal("expected a directory")
	}
}

func TestGetEntity_MissingRowNotFound(t *testing.T) {
	s := openTempStore(t)

	_, found, err := s.GetEntity("actual", "transaction", "missing-id")
	if err != nil {
		t.Fatalf("GetEntity returned error: %v", err)
	}
	if found {
		t.Error("found = true for missing row, want false")
	}
}

func TestUpsertThenGetEntity_RoundTrip(t *testing.T) {
	s := openTempStore(t)
	synced := time.Date(2026, 12, 3, 10, 30, 0, 0, time.UTC)
	want := Entity{
		Source:       "actual",
		EntityType:   "transaction",
		SourceID:     "tx-1",
		SureID:       "sure-uuid-1",
		PayloadHash:  "abc123",
		LastSyncedAt: synced,
	}
	if err := s.UpsertEntity(want); err != nil {
		t.Fatalf("UpsertEntity: %v", err)
	}

	got, found, err := s.GetEntity("actual", "transaction", "tx-1")
	if err != nil {
		t.Fatalf("GetEntity: %v", err)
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

	// Second upsert on the same key replaces the hash.
	want.PayloadHash = "def456"
	if err := s.UpsertEntity(want); err != nil {
		t.Fatalf("second UpsertEntity: %v", err)
	}
	got, _, _ = s.GetEntity("actual", "transaction", "tx-1")
	if got.PayloadHash != "def456" {
		t.Errorf("PayloadHash after update = %q, want def456", got.PayloadHash)
	}
}

func TestMarkDeleted_SetsIsDeleted(t *testing.T) {
	s := openTempStore(t)
	if err := s.UpsertEntity(Entity{
		Source: "wealthfolio", EntityType: "trade", SourceID: "act-9",
		SureID: "sure-9", PayloadHash: "h", LastSyncedAt: time.Now(),
	}); err != nil {
		t.Fatalf("UpsertEntity: %v", err)
	}

	if err := s.MarkDeleted("wealthfolio", "trade", "act-9", time.Now()); err != nil {
		t.Fatalf("MarkDeleted: %v", err)
	}

	var deleted int
	if err := s.db.QueryRow(
		`SELECT is_deleted FROM sync_entities WHERE source_id = ?`, "act-9",
	).Scan(&deleted); err != nil {
		t.Fatalf("query is_deleted: %v", err)
	}
	if deleted != 1 {
		t.Errorf("is_deleted = %d, want 1", deleted)
	}

	got, found, err := s.GetEntity("wealthfolio", "trade", "act-9")
	if err != nil || !found {
		t.Fatalf("GetEntity after delete: found=%v err=%v", found, err)
	}
	if !got.IsDeleted {
		t.Error("Entity.IsDeleted = false, want true")
	}
}

func TestMarkDeleted_UnknownKeyErrors(t *testing.T) {
	s := openTempStore(t)
	if err := s.MarkDeleted("actual", "transaction", "nope", time.Now()); err == nil {
		t.Error("MarkDeleted on missing key returned nil error")
	}
}

func TestStartRunThenFinishRun_RecordsStatusAndCounts(t *testing.T) {
	s := openTempStore(t)

	id, err := s.StartRun(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if id <= 0 {
		t.Fatalf("StartRun id = %d, want > 0", id)
	}

	counts := Counts{Created: 3, Updated: 2, Deleted: 1}
	if err := s.FinishRun(id, RunPartialError, counts, "one row rejected"); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	var (
		status     string
		created    int64
		updated    int64
		deleted    int64
		errMsg     string
		finishedAt *string
	)
	err = s.db.QueryRow(
		`SELECT status, created_count, updated_count, deleted_count, error_message, finished_at
		   FROM sync_runs WHERE id = ?`, id,
	).Scan(&status, &created, &updated, &deleted, &errMsg, &finishedAt)
	if err != nil {
		t.Fatalf("query sync_runs: %v", err)
	}
	if status != RunPartialError {
		t.Errorf("status = %q, want %q", status, RunPartialError)
	}
	if created != 3 || updated != 2 || deleted != 1 {
		t.Errorf("counts = %d/%d/%d, want 3/2/1", created, updated, deleted)
	}
	if errMsg != "one row rejected" {
		t.Errorf("error_message = %q", errMsg)
	}
	if finishedAt == nil {
		t.Error("finished_at not set")
	}
}

func TestFinishRun_RejectsRunningStatus(t *testing.T) {
	s := openTempStore(t)
	id, err := s.StartRun(time.Now())
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if err := s.FinishRun(id, RunRunning, Counts{}, ""); err == nil {
		t.Error("FinishRun accepted status running")
	}
}

func TestPayloadHash_SameValueSameHashAcrossCalls(t *testing.T) {
	type payload struct {
		Name   string   `json:"name"`
		Amount string   `json:"amount"`
		Tags   []string `json:"tags"`
	}
	v := payload{Name: "Groceries", Amount: "12.50", Tags: []string{"food"}}

	h1, err := PayloadHash(v)
	if err != nil {
		t.Fatalf("PayloadHash: %v", err)
	}
	h2, err := PayloadHash(v)
	if err != nil {
		t.Fatalf("PayloadHash second call: %v", err)
	}
	if h1 != h2 {
		t.Errorf("hash changed between calls: %s vs %s", h1, h2)
	}
	if len(h1) != 64 {
		t.Errorf("hash length = %d, want 64 hex chars", len(h1))
	}
}

func TestPayloadHash_FieldDeclarationOrderDoesNotMatter(t *testing.T) {
	type ordered struct {
		Alpha string `json:"alpha"`
		Beta  string `json:"beta"`
		Gamma int    `json:"gamma"`
	}
	type reordered struct {
		Gamma int    `json:"gamma"`
		Beta  string `json:"beta"`
		Alpha string `json:"alpha"`
	}

	h1, err := PayloadHash(ordered{Alpha: "a", Beta: "b", Gamma: 7})
	if err != nil {
		t.Fatalf("PayloadHash ordered: %v", err)
	}
	h2, err := PayloadHash(reordered{Gamma: 7, Beta: "b", Alpha: "a"})
	if err != nil {
		t.Fatalf("PayloadHash reordered: %v", err)
	}
	if h1 != h2 {
		t.Errorf("field order changed hash: %s vs %s", h1, h2)
	}
}

func TestPayloadHash_DifferentValuesDiffer(t *testing.T) {
	type p struct {
		Amount string `json:"amount"`
	}
	h1, _ := PayloadHash(p{Amount: "1.00"})
	h2, _ := PayloadHash(p{Amount: "1.01"})
	if h1 == h2 {
		t.Error("different values produced the same hash")
	}
}
