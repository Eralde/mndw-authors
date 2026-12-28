package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

//go:embed migrations
var migrationFiles embed.FS

// migrationSource is a folder of numbered files, NNNN_name.sql.
type migrationSource struct {
	fsys fs.FS
	dir  string
}

var embeddedMigrations = migrationSource{fsys: migrationFiles, dir: "migrations"}

var migrationName = regexp.MustCompile(`^(\d{4})_[a-z0-9_]+\.sql$`)

type migration struct {
	version int
	name    string
	sql     string
}

func (src migrationSource) load() ([]migration, error) {
	entries, err := fs.ReadDir(src.fsys, src.dir)
	if err != nil {
		return nil, fmt.Errorf("read the migrations: %w", err)
	}

	var list []migration

	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}

		m := migrationName.FindStringSubmatch(e.Name())

		if m == nil {
			return nil, fmt.Errorf("migration %q: the name must look like 0001_name.sql", e.Name())
		}

		version, _ := strconv.Atoi(m[1])

		data, err := fs.ReadFile(src.fsys, src.dir+"/"+e.Name())
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", e.Name(), err)
		}

		list = append(list, migration{version: version, name: e.Name(), sql: string(data)})
	}

	sort.Slice(list, func(i, j int) bool { return list[i].version < list[j].version })

	for i, m := range list {
		if m.version != i+1 {
			return nil, fmt.Errorf("migration %q: numbers must run 0001, 0002, ... without a gap", m.name)
		}
	}

	return list, nil
}

func schemaVersion(ctx context.Context, db *sql.DB) (int, error) {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		name TEXT NOT NULL
	) STRICT`); err != nil {
		return 0, fmt.Errorf("create the migration table: %w", err)
	}

	var version sql.NullInt64

	if err := db.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_migrations").Scan(&version); err != nil {
		return 0, fmt.Errorf("read the schema version: %w", err)
	}

	return int(version.Int64), nil
}

func readSchemaVersion(ctx context.Context, db *sql.DB) (int, error) {
	var exists bool

	if err := db.QueryRowContext(
		ctx,
		"SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations')",
	).Scan(&exists); err != nil {
		return 0, fmt.Errorf("read the schema version: %w", err)
	}

	if !exists {
		return 0, nil
	}

	var version sql.NullInt64

	if err := db.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_migrations").Scan(&version); err != nil {
		return 0, fmt.Errorf("read the schema version: %w", err)
	}

	return int(version.Int64), nil
}

// migrate applies the migrations that the database has not seen. Each one runs in its own transaction together
// with its record, so a failing migration leaves nothing behind. A database newer than this binary is refused:
// running old code on a newer schema could corrupt it.
func migrate(ctx context.Context, db *sql.DB, src migrationSource) error {
	list, err := src.load()
	if err != nil {
		return err
	}

	current, err := schemaVersion(ctx, db)
	if err != nil {
		return err
	}

	if current > len(list) {
		return fmt.Errorf("the database is at schema version %d, newer than the %d this program knows", current, len(list))
	}

	// The version was read outside a transaction, so another process may have applied some of these since;
	// apply checks again inside its own transaction.
	for _, m := range list[current:] {
		if err := apply(ctx, db, m); err != nil {
			return err
		}
	}

	return nil
}

func apply(ctx context.Context, db *sql.DB, m migration) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("migration %s: %w", m.name, err)
	}

	// The transaction holds the write lock from here, so this read cannot go stale before the commit.
	var latest sql.NullInt64

	if err = tx.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_migrations").Scan(&latest); err != nil {
		return errors.Join(fmt.Errorf("migration %s: %w", m.name, err), tx.Rollback())
	}

	if int(latest.Int64) >= m.version {
		return tx.Rollback()
	}

	if _, err = tx.ExecContext(ctx, m.sql); err != nil {
		return errors.Join(fmt.Errorf("migration %s: %w", m.name, err), tx.Rollback())
	}

	if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations (version, name) VALUES (?, ?)", m.version, m.name); err != nil {
		return errors.Join(fmt.Errorf("migration %s: %w", m.name, err), tx.Rollback())
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("migration %s: %w", m.name, err)
	}

	return nil
}
