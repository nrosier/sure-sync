package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// BackupDirMode is the permission used when the backup directory is created.
const BackupDirMode os.FileMode = 0o700

// BackupFileMode is the permission set on each backup file after it is written.
const BackupFileMode os.FileMode = 0o600

const (
	backupPrefix     = "sync_state-"
	backupSuffix     = ".db"
	backupTimeFormat = "20060102T150405Z"
)

// Backup writes a consistent copy of the live database into dir using
// VACUUM INTO on the store's own connection. The file is named
// sync_state-<UTC timestamp>.db from now. An existing file is never
// overwritten. After writing, backups in dir are pruned so that only the
// newest keep files remain. keep must be at least 1. The path of the new
// backup is returned.
//
// Errors carry a step name only. They never include the database path or row
// content.
func (s *Store) Backup(dir string, keep int, now time.Time) (string, error) {
	if keep < 1 {
		return "", errors.New("backup: keep must be at least 1")
	}
	if dir == "" {
		return "", errors.New("backup: create directory: no directory given")
	}
	if err := os.MkdirAll(dir, BackupDirMode); err != nil {
		return "", errors.New("backup: create directory: failed")
	}

	name := backupPrefix + now.UTC().Format(backupTimeFormat) + backupSuffix
	target := filepath.Join(dir, name)

	// Create the target exclusively so an existing backup is never overwritten.
	// SQLite's VACUUM INTO accepts an existing empty file as its target.
	f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, BackupFileMode)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", errors.New("backup: target exists: refusing to overwrite")
		}
		return "", errors.New("backup: create file: failed")
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(target)
		return "", errors.New("backup: create file: failed")
	}

	if _, err := s.db.Exec(`VACUUM INTO ?`, target); err != nil {
		_ = os.Remove(target)
		return "", errors.New("backup: vacuum into: failed")
	}
	if err := os.Chmod(target, BackupFileMode); err != nil {
		return "", errors.New("backup: set file mode: failed")
	}
	if err := pruneBackups(dir, keep); err != nil {
		return "", err
	}
	return target, nil
}

// pruneBackups deletes all but the newest keep backup files in dir. Names are
// sorted lexically, which matches time order because of the timestamp format.
func pruneBackups(dir string, keep int) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return errors.New("backup: prune: list directory failed")
	}
	var names []string
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		n := e.Name()
		if len(n) < len(backupPrefix)+len(backupSuffix) {
			continue
		}
		if n[:len(backupPrefix)] != backupPrefix || n[len(n)-len(backupSuffix):] != backupSuffix {
			continue
		}
		names = append(names, n)
	}
	sort.Strings(names)
	excess := len(names) - keep
	for i := 0; i < excess; i++ {
		if err := os.Remove(filepath.Join(dir, names[i])); err != nil {
			return fmt.Errorf("backup: prune: remove old backup failed")
		}
	}
	return nil
}
