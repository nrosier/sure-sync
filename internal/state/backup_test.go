package state

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// seedBackupStore opens a store in a temp dir and writes fake entity rows.
func seedBackupStore(t *testing.T) *Store {
	t.Helper()
	s := openTempStore(t)
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for _, id := range []string{"fake-1", "fake-2", "fake-3"} {
		if err := s.UpsertEntity(Entity{
			Source: "test", EntityType: "transaction", SourceID: id,
			SureID: "sure-" + id, PayloadHash: "hash-" + id, LastSyncedAt: at,
		}); err != nil {
			t.Fatalf("UpsertEntity: %v", err)
		}
	}
	return s
}

func TestBackupIsOpenableCopy(t *testing.T) {
	s := seedBackupStore(t)
	dir := filepath.Join(t.TempDir(), "backups")
	path, err := s.Backup(dir, 3, time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}

	restored, err := Open(path)
	if err != nil {
		t.Fatalf("Open backup: %v", err)
	}
	t.Cleanup(func() { _ = restored.Close() })

	var n int
	if err := restored.db.QueryRow(`SELECT COUNT(*) FROM sync_entities`).Scan(&n); err != nil {
		t.Fatalf("count backup rows: %v", err)
	}
	if n != 3 {
		t.Errorf("backup sync_entities rows = %d, want 3", n)
	}
}

func TestBackupModes(t *testing.T) {
	s := seedBackupStore(t)
	dir := filepath.Join(t.TempDir(), "backups")
	path, err := s.Backup(dir, 3, time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}

	di, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if got := di.Mode().Perm(); got != 0o700 {
		t.Errorf("dir mode = %o, want 700", got)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat backup: %v", err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("file mode = %o, want 600", got)
	}
}

func TestBackupPrunesToKeep(t *testing.T) {
	s := seedBackupStore(t)
	dir := filepath.Join(t.TempDir(), "backups")
	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	var written []string
	for i := 0; i < 5; i++ {
		path, err := s.Backup(dir, 3, base.Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatalf("Backup %d: %v", i, err)
		}
		written = append(written, filepath.Base(path))
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if len(got) != 3 {
		t.Fatalf("remaining backups = %v, want exactly 3", got)
	}
	want := written[2:]
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("remaining[%d] = %s, want %s", i, got[i], want[i])
		}
	}
}

func TestBackupNeverOverwrites(t *testing.T) {
	s := seedBackupStore(t)
	dir := filepath.Join(t.TempDir(), "backups")
	at := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	path, err := s.Backup(dir, 3, at)
	if err != nil {
		t.Fatalf("first Backup: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read first backup: %v", err)
	}

	if _, err := s.Backup(dir, 3, at); err == nil {
		t.Fatal("second Backup with identical time: want error, got nil")
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read first backup after second call: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Error("first backup changed after a refused second backup")
	}
}

func TestBackupRejectsKeepZero(t *testing.T) {
	s := seedBackupStore(t)
	dir := filepath.Join(t.TempDir(), "backups")
	if _, err := s.Backup(dir, 0, time.Now()); err == nil {
		t.Fatal("Backup with keep 0: want error, got nil")
	}
}
