//go:build unix

package store

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestFilesAreForTheOwnerOnlyWhateverTheUmask(t *testing.T) {
	old := syscall.Umask(0)

	defer syscall.Umask(old)

	dir := filepath.Join(t.TempDir(), "data")
	s := openTest(t, filepath.Join(dir, "authors.db"), source(twoMigrations))
	snapshot := filepath.Join(dir, "backup.db")

	if err := s.SnapshotTo(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}

	// A database file left by an earlier run with a looser mode is tightened too.
	legacy := filepath.Join(dir, "legacy.db")

	if err := os.WriteFile(legacy, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	openTest(t, legacy, source(twoMigrations))

	for _, path := range []string{dir, filepath.Join(dir, "authors.db"), filepath.Join(dir, "authors.db-wal"), filepath.Join(dir, "authors.db-shm"), snapshot, legacy} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}

		if info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s has mode %04o; only the owner may access it", filepath.Base(path), info.Mode().Perm())
		}
	}
}
