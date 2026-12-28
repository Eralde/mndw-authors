// Package store opens the service's SQLite database: one file, write-ahead log, numbered migrations.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"

	// The driver is pure Go, so the binary cross-builds and the server needs no C toolchain.
	_ "modernc.org/sqlite"
)

const (
	busyRetryTime  = 5 * time.Second
	busyRetryPause = 10 * time.Millisecond
)

// Store is an open database.
type Store struct {
	db *sql.DB
}

// Open opens the database file, creating it and its folder (mode 0700) when they do not exist, and brings the
// schema up to date. The file is private to the service: it holds password hashes and session tokens.
func Open(ctx context.Context, path string) (*Store, error) {
	return open(ctx, path, embeddedMigrations)
}

// OpenExisting opens a database for a server command without creating it or changing its ownership or permissions.
func OpenExisting(ctx context.Context, path string) (*Store, error) {
	return openExisting(ctx, path, embeddedMigrations)
}

func openExisting(ctx context.Context, path string, source migrationSource) (*Store, error) {
	return openExistingAs(ctx, path, source, uint32(os.Geteuid()))
}

func openExistingAs(ctx context.Context, path string, source migrationSource, currentUID uint32) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve the database path: %w", err)
	}

	info, err := os.Lstat(abs)
	if err != nil {
		return nil, fmt.Errorf("open the existing database: %w", err)
	}

	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return nil, errors.New("the database must be a regular file with mode 0600")
	}

	owner, ok := info.Sys().(*syscall.Stat_t)

	if !ok || owner.Uid != currentUID {
		return nil, errors.New("the database must be owned by the current user")
	}

	db, err := sql.Open("sqlite", dsn(abs, true))
	if err != nil {
		return nil, fmt.Errorf("open the existing database: %w", err)
	}

	s := &Store{db: db}

	if err = connect(ctx, db); err != nil {
		_ = db.Close()

		return nil, fmt.Errorf("open the existing database: %w", err)
	}

	migrations, err := source.load()
	if err != nil {
		_ = db.Close()

		return nil, err
	}

	version, err := readSchemaVersion(ctx, db)
	if err != nil {
		_ = db.Close()

		return nil, err
	}

	needed := 0

	if len(migrations) > 0 {
		needed = migrations[len(migrations)-1].version
	}

	if version != needed {
		_ = db.Close()

		return nil, fmt.Errorf("the database is at schema version %d, this program needs %d: start the new service first", version, needed)
	}

	return s, nil
}

func open(ctx context.Context, path string, source migrationSource) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve the database path: %w", err)
	}

	if err = os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return nil, fmt.Errorf("create the database folder: %w", err)
	}

	if err = createPrivate(abs); err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite", dsn(abs, false))
	if err != nil {
		return nil, fmt.Errorf("open the database: %w", err)
	}

	s := &Store{db: db}

	if err = connect(ctx, db); err != nil {
		_ = db.Close()

		return nil, fmt.Errorf("open the database: %w", err)
	}

	if err := migrate(ctx, db, source); err != nil {
		_ = db.Close()

		return nil, err
	}

	return s, nil
}

// connect opens the first connection. Switching a new file to the write-ahead log needs a lock that SQLite does not
// wait for when another process is switching it at the same moment (the service and a server command starting
// together), so a "busy" answer is retried for a few seconds.
func connect(ctx context.Context, db *sql.DB) error {
	deadline := time.Now().Add(busyRetryTime)

	for {
		err := db.PingContext(ctx)
		if err == nil || !isBusy(err) || time.Now().After(deadline) {
			return err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(busyRetryPause):
		}
	}
}

// isBusy reports whether SQLite answered SQLITE_BUSY (5); the driver's error carries the code, possibly extended.
func isBusy(err error) bool {
	var coded interface{ Code() int }

	return errors.As(err, &coded) && coded.Code()&0xff == 5
}

// createPrivate makes sure the database file exists and only its owner can use it. SQLite gives the -wal and -shm
// files the mode of the database file, so this one call covers all three whatever the umask is.
func createPrivate(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("create the database file: %w", err)
	}

	if err = f.Chmod(0o600); err != nil {
		_ = f.Close()

		return fmt.Errorf("restrict the database file: %w", err)
	}

	return f.Close()
}

// dsn builds the connection string. The pragmas are applied to every connection of the pool: write-ahead log for
// readers that do not block the writer, a wait for a locked database instead of an instant "busy" error, and
// foreign keys, which SQLite leaves off by default. Transactions begin as "immediate": a transaction that reads
// and then writes cannot wait for a lock it would have to upgrade (SQLite answers "busy" at once, whatever the busy
// timeout), so every transaction takes the write lock when it begins and waits for it there.
func dsn(path string, existing bool) string {
	q := url.Values{}

	q.Add("_pragma", "busy_timeout(5000)") // first: the later pragmas already wait for a lock
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_txlock", "immediate")

	if existing {
		q.Add("mode", "rw")
	}

	u := url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}

	return u.String()
}

// DB is the connection pool, for the code that owns the tables.
func (s *Store) DB() *sql.DB {
	return s.db
}

// Ping checks that the database answers.
func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

// Close closes the database. Call it after the last user of the store has stopped.
func (s *Store) Close() error {
	return s.db.Close()
}

// SnapshotTo writes a consistent copy of the database to a new file (mode 0600), for backups. It uses VACUUM INTO,
// which is safe while the service writes; the destination must not exist.
func (s *Store) SnapshotTo(ctx context.Context, dest string) error {
	abs, err := filepath.Abs(dest)
	if err != nil {
		return fmt.Errorf("resolve the snapshot path: %w", err)
	}

	// Created first, exclusively and private, so the copy is never readable by others and an existing file is
	// refused; SQLite accepts an empty target.
	f, err := os.OpenFile(abs, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}

	if err = f.Close(); err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}

	if _, err = s.db.ExecContext(ctx, "VACUUM INTO ?", abs); err != nil {
		_ = os.Remove(abs)

		return fmt.Errorf("snapshot: %w", err)
	}

	return nil
}
