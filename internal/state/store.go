// Package state is the sync_state.db repository. It records which source
// entities map to which Sure IDs, the payload hash last sent for each, and
// the history of sync runs. Timestamps are stored as RFC3339 UTC strings.
package state

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver, registers "sqlite"
)

// Run statuses (SPEC §5 sync_runs.status).
const (
	RunRunning      = "running"
	RunSuccess      = "success"
	RunPartialError = "partial_error"
	RunFailed       = "failed"
)

// StateDirMode is the permission used when the state DB directory is created.
const StateDirMode os.FileMode = 0o750

// schema is the SPEC §5 schema, verbatim apart from the surrounding Go string.
const schema = `
CREATE TABLE IF NOT EXISTS sync_entities (
    source TEXT NOT NULL,
    entity_type TEXT NOT NULL,
    source_id TEXT NOT NULL,
    sure_id TEXT NOT NULL,
    payload_hash TEXT NOT NULL,
    is_deleted INTEGER NOT NULL DEFAULT 0,
    last_synced_at DATETIME NOT NULL,
    PRIMARY KEY (source, entity_type, source_id)
);

CREATE TABLE IF NOT EXISTS sync_runs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    started_at DATETIME NOT NULL,
    finished_at DATETIME,
    status TEXT NOT NULL,
    created_count INTEGER DEFAULT 0,
    updated_count INTEGER DEFAULT 0,
    deleted_count INTEGER DEFAULT 0,
    error_message TEXT
);

CREATE TABLE IF NOT EXISTS sync_pairs (
    source TEXT NOT NULL,
    pair_id TEXT NOT NULL,
    leg_a_source_id TEXT NOT NULL,
    leg_b_source_id TEXT NOT NULL,
    sure_id_a TEXT NOT NULL,
    sure_id_b TEXT NOT NULL,
    payload_hash TEXT NOT NULL,
    is_deleted INTEGER NOT NULL DEFAULT 0,
    last_synced_at DATETIME NOT NULL,
    account_a TEXT NOT NULL DEFAULT '',
    account_b TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (source, pair_id)
);
`

// pairAccountColumns are added to sync_pairs by migratePairAccounts when an
// existing state file predates them.
var pairAccountColumns = []string{"account_a", "account_b"}

// Entity is one row of sync_entities.
type Entity struct {
	Source       string
	EntityType   string
	SourceID     string
	SureID       string
	PayloadHash  string
	IsDeleted    bool
	LastSyncedAt time.Time
}

// Counts are the per-run totals stored on sync_runs.
type Counts struct {
	Created int64
	Updated int64
	Deleted int64
}

// Store wraps the sync_state.db connection.
type Store struct {
	db *sql.DB
}

// EnsureStateDir creates the parent directory of dbPath (mode 0o750) when it
// does not exist. It is a no-op when the directory is already present.
func EnsureStateDir(dbPath string) error {
	dir := filepath.Dir(dbPath)
	if dir == "" || dir == "." {
		return nil
	}
	if err := os.MkdirAll(dir, StateDirMode); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	return nil
}

// Open opens (creating if needed) the SQLite state database at dbPath and
// ensures the SPEC §5 tables exist.
func Open(dbPath string) (*Store, error) {
	if err := EnsureStateDir(dbPath); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open state db: %w", err)
	}
	// SQLite allows one writer; a single connection avoids lock contention
	// and keeps ":memory:" databases on one connection.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create state schema: %w", err)
	}
	if err := migratePairAccounts(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// migratePairAccounts adds the account_a and account_b columns to an existing
// sync_pairs table. CREATE TABLE IF NOT EXISTS does not alter a table created
// before the columns existed. Each column is added only when it is missing, so
// running the migration again is a no-op.
func migratePairAccounts(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(sync_pairs)`)
	if err != nil {
		return fmt.Errorf("migrate sync_pairs: %w", err)
	}
	present := map[string]bool{}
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
			_ = rows.Close()
			return fmt.Errorf("migrate sync_pairs: %w", err)
		}
		present[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("migrate sync_pairs: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("migrate sync_pairs: %w", err)
	}
	for _, col := range pairAccountColumns {
		if present[col] {
			continue
		}
		if _, err := db.Exec(fmt.Sprintf(`ALTER TABLE sync_pairs ADD COLUMN %s TEXT NOT NULL DEFAULT ''`, col)); err != nil {
			return fmt.Errorf("migrate sync_pairs add %s: %w", col, err)
		}
	}
	return nil
}

// OpenReadOnly opens an existing SQLite state database at path in read-only
// mode. It returns an error if the file does not exist (it never creates it)
// and runs no DDL. Used for dry-run; never creates or migrates the file.
func OpenReadOnly(path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("open state db read-only: %w", err)
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return nil, fmt.Errorf("open state db read-only: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open state db read-only: %w", err)
	}
	return &Store{db: db}, nil
}

// Close releases the database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// GetEntity returns the sync_entities row for the key. found is false, with no
// error, when no row exists.
func (s *Store) GetEntity(source, entityType, sourceID string) (Entity, bool, error) {
	var (
		e        Entity
		deleted  int
		syncedAt string
	)
	err := s.db.QueryRow(
		`SELECT source, entity_type, source_id, sure_id, payload_hash, is_deleted, last_synced_at
		   FROM sync_entities
		  WHERE source = ? AND entity_type = ? AND source_id = ?`,
		source, entityType, sourceID,
	).Scan(&e.Source, &e.EntityType, &e.SourceID, &e.SureID, &e.PayloadHash, &deleted, &syncedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Entity{}, false, nil
	}
	if err != nil {
		return Entity{}, false, fmt.Errorf("get entity: %w", err)
	}
	t, err := time.Parse(time.RFC3339, syncedAt)
	if err != nil {
		return Entity{}, false, fmt.Errorf("parse last_synced_at: %w", err)
	}
	e.IsDeleted = deleted != 0
	e.LastSyncedAt = t
	return e, true, nil
}

// UpsertEntity inserts the row or replaces the existing one with the same key.
func (s *Store) UpsertEntity(e Entity) error {
	deleted := 0
	if e.IsDeleted {
		deleted = 1
	}
	_, err := s.db.Exec(
		`INSERT INTO sync_entities
		     (source, entity_type, source_id, sure_id, payload_hash, is_deleted, last_synced_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (source, entity_type, source_id) DO UPDATE SET
		     sure_id = excluded.sure_id,
		     payload_hash = excluded.payload_hash,
		     is_deleted = excluded.is_deleted,
		     last_synced_at = excluded.last_synced_at`,
		e.Source, e.EntityType, e.SourceID, e.SureID, e.PayloadHash, deleted, formatTime(e.LastSyncedAt),
	)
	if err != nil {
		return fmt.Errorf("upsert entity: %w", err)
	}
	return nil
}

// MarkDeleted sets is_deleted = 1 on an existing row and records syncedAt. It
// returns an error when no row matches the key.
func (s *Store) MarkDeleted(source, entityType, sourceID string, syncedAt time.Time) error {
	res, err := s.db.Exec(
		`UPDATE sync_entities
		    SET is_deleted = 1, last_synced_at = ?
		  WHERE source = ? AND entity_type = ? AND source_id = ?`,
		formatTime(syncedAt), source, entityType, sourceID,
	)
	if err != nil {
		return fmt.Errorf("mark entity deleted: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("mark entity deleted: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("mark entity deleted: no entity for %s/%s/%s", source, entityType, sourceID)
	}
	return nil
}

// ListEntities returns every sync_entities row for the source and entity type.
// Rows with is_deleted = 1 are omitted unless includeDeleted is true.
func (s *Store) ListEntities(source, entityType string, includeDeleted bool) ([]Entity, error) {
	query := `SELECT source, entity_type, source_id, sure_id, payload_hash, is_deleted, last_synced_at
	            FROM sync_entities
	           WHERE source = ? AND entity_type = ?`
	if !includeDeleted {
		query += ` AND is_deleted = 0`
	}
	query += ` ORDER BY source_id`
	rows, err := s.db.Query(query, source, entityType)
	if err != nil {
		return nil, fmt.Errorf("list entities: %w", err)
	}
	defer rows.Close()
	var out []Entity
	for rows.Next() {
		var (
			e        Entity
			deleted  int
			syncedAt string
		)
		if err := rows.Scan(&e.Source, &e.EntityType, &e.SourceID, &e.SureID, &e.PayloadHash, &deleted, &syncedAt); err != nil {
			return nil, fmt.Errorf("list entities: %w", err)
		}
		t, err := time.Parse(time.RFC3339, syncedAt)
		if err != nil {
			return nil, fmt.Errorf("parse last_synced_at: %w", err)
		}
		e.IsDeleted = deleted != 0
		e.LastSyncedAt = t
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list entities: %w", err)
	}
	return out, nil
}

// StartRun records a new sync run with status "running" and returns its id.
func (s *Store) StartRun(startedAt time.Time) (int64, error) {
	res, err := s.db.Exec(
		`INSERT INTO sync_runs (started_at, status) VALUES (?, ?)`,
		formatTime(startedAt), RunRunning,
	)
	if err != nil {
		return 0, fmt.Errorf("start run: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("start run: %w", err)
	}
	return id, nil
}

// FinishRun sets the final status, counts, and optional error message on a run
// and stamps finished_at with the current UTC time. The status must be one of
// the Run* constants.
func (s *Store) FinishRun(id int64, status string, counts Counts, errorMessage string) error {
	switch status {
	case RunSuccess, RunPartialError, RunFailed:
	default:
		return fmt.Errorf("finish run: invalid final status %q", status)
	}
	var errMsg sql.NullString
	if errorMessage != "" {
		errMsg = sql.NullString{String: errorMessage, Valid: true}
	}
	res, err := s.db.Exec(
		`UPDATE sync_runs
		    SET finished_at = ?, status = ?, created_count = ?, updated_count = ?,
		        deleted_count = ?, error_message = ?
		  WHERE id = ?`,
		formatTime(time.Now()), status, counts.Created, counts.Updated, counts.Deleted, errMsg, id,
	)
	if err != nil {
		return fmt.Errorf("finish run: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("finish run: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("finish run: no run with id %d", id)
	}
	return nil
}

// PayloadHash returns the lowercase hex SHA-256 of the canonical JSON form of
// v. Canonical form means the value is marshaled with encoding/json, decoded
// into generic maps, and re-marshaled, so object keys are sorted. Equal values
// therefore hash equally regardless of struct field declaration order. Numbers
// are kept as their literal text to avoid float rounding.
func PayloadHash(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("marshal payload: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return "", fmt.Errorf("canonicalize payload: %w", err)
	}
	canonical, err := json.Marshal(generic)
	if err != nil {
		return "", fmt.Errorf("canonicalize payload: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}
