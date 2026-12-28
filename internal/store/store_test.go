package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

func source(files map[string]string) migrationSource {
	fsys := fstest.MapFS{}

	for name, text := range files {
		fsys["migrations/"+name] = &fstest.MapFile{Data: []byte(text)}
	}

	return migrationSource{fsys: fsys, dir: "migrations"}
}

var twoMigrations = map[string]string{
	"0001_items.sql": "CREATE TABLE items (id INTEGER PRIMARY KEY) STRICT;",
	"0002_seed.sql":  "INSERT INTO items (id) VALUES (1);",
}

func openTest(t *testing.T, path string, src migrationSource) *Store {
	t.Helper()

	s, err := open(context.Background(), path, src)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = s.Close() })

	return s
}

func count(t *testing.T, s *Store, query string) int {
	t.Helper()

	var n int

	if err := s.DB().QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}

	return n
}

func TestMigrationsApplyFromEmptyAndAreIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db", "authors.db")

	first := openTest(t, path, source(twoMigrations))

	if v, err := schemaVersion(context.Background(), first.DB()); err != nil || v != 2 {
		t.Fatalf("want schema version 2, got %d (%v)", v, err)
	}

	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	again := openTest(t, path, source(twoMigrations))

	if n := count(t, again, "SELECT COUNT(*) FROM items"); n != 1 {
		t.Errorf("a second open must not run the seed again, got %d rows", n)
	}

	if n := count(t, again, "SELECT COUNT(*) FROM schema_migrations"); n != 2 {
		t.Errorf("want 2 recorded migrations, got %d", n)
	}
}

func TestFailedMigrationLeavesNothingBehind(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authors.db")

	broken := map[string]string{
		"0001_items.sql":  twoMigrations["0001_items.sql"],
		"0002_broken.sql": "CREATE TABLE half (id INTEGER); THIS IS NOT SQL;",
	}

	if _, err := open(context.Background(), path, source(broken)); err == nil {
		t.Fatal("a broken migration must fail the open")
	}

	s := openTest(t, path, source(map[string]string{"0001_items.sql": twoMigrations["0001_items.sql"]}))

	if v, _ := schemaVersion(context.Background(), s.DB()); v != 1 {
		t.Errorf("only the first migration may be recorded, got version %d", v)
	}

	if n := count(t, s, "SELECT COUNT(*) FROM sqlite_master WHERE name = 'half'"); n != 0 {
		t.Error("the table of the failed migration must be rolled back")
	}
}

func TestDatabaseNewerThanTheProgramIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authors.db")

	_ = openTest(t, path, source(twoMigrations)).Close()

	if _, err := open(context.Background(), path, source(map[string]string{"0001_items.sql": twoMigrations["0001_items.sql"]})); err == nil {
		t.Fatal("an older program must not open a newer schema")
	}
}

func TestMigrationNumbersMustNotSkip(t *testing.T) {
	_, err := open(context.Background(), filepath.Join(t.TempDir(), "authors.db"), source(map[string]string{
		"0001_a.sql": "SELECT 1;",
		"0003_c.sql": "SELECT 1;",
	}))
	if err == nil {
		t.Fatal("a gap in the numbers must fail")
	}
}

func TestShippedMigrationsAreValid(t *testing.T) {
	want, err := embeddedMigrations.load()
	if err != nil {
		t.Fatal(err)
	}

	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "authors.db"))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = s.Close() }()

	if v, err := schemaVersion(context.Background(), s.DB()); err != nil || v != len(want) {
		t.Fatalf("want schema version %d, got %d (%v)", len(want), v, err)
	}
}

func TestExistingAccountsSurvivePluginRegistrationMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authors.db")
	oldFiles := make(map[string]string)

	for _, name := range []string{
		"0001_accounts.sql",
		"0002_request_limits.sql",
		"0003_reset_links.sql",
		"0004_admin_authentication.sql",
	} {
		data, err := fs.ReadFile(migrationFiles, "migrations/"+name)
		if err != nil {
			t.Fatal(err)
		}

		oldFiles[name] = string(data)
	}

	old := openTest(t, path, source(oldFiles))

	if _, err := old.DB().Exec(
		`INSERT INTO accounts (email, email_key, display_name, display_name_key, author_id, password_hash, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"person@example.org",
		"person@example.org",
		"Person",
		"person",
		"person-id",
		"stored-password-hash",
		123,
	); err != nil {
		t.Fatal(err)
	}

	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	current, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = current.Close() }()

	var name, address string
	var admin, blocked int

	if err := current.DB().QueryRow(
		"SELECT display_name, email, is_admin, is_blocked FROM accounts WHERE author_id = ?",
		"person-id",
	).Scan(&name, &address, &admin, &blocked); err != nil {
		t.Fatal(err)
	}

	if name != "Person" || address != "person@example.org" || admin != 0 || blocked != 0 {
		t.Fatalf("existing account changed during migration: %q %q %d %d", name, address, admin, blocked)
	}

	if version, err := schemaVersion(context.Background(), current.DB()); err != nil || version != latestVersion(t) {
		t.Fatalf("want schema version %d, got %d (%v)", latestVersion(t), version, err)
	}

	if count(t, current, "SELECT COUNT(*) FROM plugin_registrations") != 0 {
		t.Fatal("the plugin registration migration must start with no registrations")
	}

	insert := func(name, fold, source, folder, license string, approvedAt any) error {
		_, err := current.DB().Exec(
			`INSERT INTO plugin_registrations (account_id, name, name_fold, source_url, folder, license, created_at, updated_at, approved_at)
			VALUES (1, ?, ?, ?, ?, ?, 100, 100, ?)`,
			name, fold, source, folder, license, approvedAt,
		)

		return err
	}

	for _, refused := range []struct {
		why                       string
		name, source, folder, lic string
		approvedAt                any
	}{
		{why: "empty name", name: "", source: "https://a.example.org", lic: "MIT"},
		{why: "name over 64", name: strings.Repeat("a", 65), source: "https://a.example.org", lic: "MIT"},
		{why: "empty source", name: "a", source: "", lic: "MIT"},
		{why: "source over 2048", name: "a", source: strings.Repeat("a", 2049), lic: "MIT"},
		{why: "folder over 1024", name: "a", source: "https://a.example.org", folder: strings.Repeat("a", 1025), lic: "MIT"},
		{why: "empty license", name: "a", source: "https://a.example.org", lic: ""},
		{why: "approved before created", name: "a", source: "https://a.example.org", lic: "MIT", approvedAt: 99},
	} {
		if err := insert(refused.name, refused.name, refused.source, refused.folder, refused.lic, refused.approvedAt); err == nil {
			t.Errorf("the table must refuse a row with %s", refused.why)
		}
	}

	if err := insert("a", "a", "https://a.example.org", "", "MIT", nil); err != nil {
		t.Fatal(err)
	}

	if err := insert("b", "a", "https://a.example.org", "", "MIT", nil); err == nil {
		t.Error("the table must refuse a second row with the same folded name")
	}
}

func latestVersion(t *testing.T) int {
	t.Helper()

	list, err := embeddedMigrations.load()
	if err != nil {
		t.Fatal(err)
	}

	return len(list)
}

func TestBuildJobsMigrationKeepsAccountsAndRegistrations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authors.db")
	oldFiles := make(map[string]string)

	for _, name := range []string{
		"0001_accounts.sql",
		"0002_request_limits.sql",
		"0003_reset_links.sql",
		"0004_admin_authentication.sql",
		"0005_plugin_registrations.sql",
	} {
		data, err := fs.ReadFile(migrationFiles, "migrations/"+name)
		if err != nil {
			t.Fatal(err)
		}

		oldFiles[name] = string(data)
	}

	old := openTest(t, path, source(oldFiles))

	if _, err := old.DB().Exec(
		`INSERT INTO accounts (email, email_key, display_name, display_name_key, author_id, password_hash, created_at)
		VALUES ('person@example.org', 'person@example.org', 'Person', 'person', 'person-id', 'hash', 123)`,
	); err != nil {
		t.Fatal(err)
	}

	if _, err := old.DB().Exec(
		`INSERT INTO plugin_registrations (account_id, name, name_fold, source_url, folder, license, created_at, updated_at)
		VALUES (1, 'ping', 'ping', 'https://git.example.org/ping', '', 'MIT', 100, 100)`,
	); err != nil {
		t.Fatal(err)
	}

	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	current, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = current.Close() }()

	if count(t, current, "SELECT COUNT(*) FROM accounts WHERE author_id = 'person-id'") != 1 ||
		count(t, current, "SELECT COUNT(*) FROM plugin_registrations WHERE name = 'ping'") != 1 {
		t.Fatal("the account and the registration must survive the migration")
	}

	if count(t, current, "SELECT COUNT(*) FROM build_jobs") != 0 {
		t.Fatal("the queue starts empty")
	}

	insert := func(state, source, tag string, attempts int) error {
		_, err := current.DB().Exec(
			`INSERT INTO build_jobs (state, source_url, tag, folder, created_at, attempts) VALUES (?, ?, ?, '', 1, ?)`,
			state, source, tag, attempts)

		return err
	}

	if err := insert("queued", "https://git.example.org/ping", "v1.0.0", 0); err != nil {
		t.Fatal(err)
	}

	for _, refused := range []struct {
		why, state, source, tag string
		attempts                int
	}{
		{"a state outside the list", "paused", "https://git.example.org/ping", "v1", 0},
		{"an empty address", "queued", "", "v1", 0},
		{"an empty tag", "queued", "https://git.example.org/ping", "", 0},
		{"a negative attempt count", "queued", "https://git.example.org/ping", "v1", -1},
	} {
		if err := insert(refused.state, refused.source, refused.tag, refused.attempts); err == nil {
			t.Errorf("the table must refuse %s", refused.why)
		}
	}
}

// A database of the version before archives, with a job that finished well, opens with the current code: the job keeps
// everything it had, has no name and no archive, and the new table holds only what the service may store.
func TestBuildArchivesMigrationKeepsAFinishedJob(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authors.db")
	oldFiles := make(map[string]string)

	for _, name := range []string{
		"0001_accounts.sql",
		"0002_request_limits.sql",
		"0003_reset_links.sql",
		"0004_admin_authentication.sql",
		"0005_plugin_registrations.sql",
		"0006_build_jobs.sql",
	} {
		data, err := fs.ReadFile(migrationFiles, "migrations/"+name)
		if err != nil {
			t.Fatal(err)
		}

		oldFiles[name] = string(data)
	}

	old := openTest(t, path, source(oldFiles))

	if _, err := old.DB().Exec(
		`INSERT INTO build_jobs (state, source_url, tag, folder, created_at, attempts, finished_at, commit_sha, snapshot_size,
			snapshot_sha256) VALUES ('succeeded', 'https://git.example.org/ping', 'v1', 'p', 1, 1, 2, ?, 10, ?)`,
		strings.Repeat("a", 40), strings.Repeat("b", 64),
	); err != nil {
		t.Fatal(err)
	}

	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	current, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = current.Close() }()

	if count(t, current, `SELECT COUNT(*) FROM build_jobs WHERE state = 'succeeded' AND snapshot_size = 10 AND plugin_name = ''
		AND plugin_version = '' AND commit_sha = '`+strings.Repeat("a", 40)+`'`) != 1 ||
		count(t, current, "SELECT COUNT(*) FROM build_archives") != 0 {
		t.Fatal("the finished job must survive, with no name and no archive")
	}

	insert := func(job int, target string, size int64, sum string) error {
		_, execErr := current.DB().Exec("INSERT INTO build_archives (job_id, target, size, sha256) VALUES (?, ?, ?, ?)", job, target, size, sum)

		return execErr
	}

	digest := strings.Repeat("c", 64)

	if err = insert(1, "mips", 5, digest); err != nil {
		t.Fatal(err)
	}

	for _, refused := range []struct {
		why    string
		job    int
		target string
		size   int64
		sum    string
	}{
		{"a second archive of one target", 1, "mips", 5, digest},
		{"a target that nobody builds", 1, "armv7", 5, digest},
		{"an empty archive", 1, "mipsel", 0, digest},
		{"a digest of the wrong length", 1, "mipsel", 5, "abc"},
		{"an archive of a job that does not exist", 99, "mipsel", 5, digest},
	} {
		if err = insert(refused.job, refused.target, refused.size, refused.sum); err == nil {
			t.Errorf("the table must refuse %s", refused.why)
		}
	}

	if _, err = current.DB().Exec("UPDATE build_jobs SET plugin_name = ? WHERE id = 1", strings.Repeat("a", 65)); err == nil {
		t.Error("the table must refuse a name over 64 characters")
	}

	if _, err = current.DB().Exec("DELETE FROM build_jobs WHERE id = 1"); err != nil || count(t, current, "SELECT COUNT(*) FROM build_archives") != 0 {
		t.Errorf("the archives of a deleted job must go with it: %v", err)
	}
}

func oldAccountMigrations(t *testing.T) migrationSource {
	t.Helper()

	oldFiles := make(map[string]string)

	for _, name := range []string{"0001_accounts.sql", "0002_request_limits.sql", "0003_reset_links.sql"} {
		data, err := fs.ReadFile(migrationFiles, "migrations/"+name)
		if err != nil {
			t.Fatal(err)
		}

		oldFiles[name] = string(data)
	}

	return source(oldFiles)
}

func TestOpenExistingRefusesOldSchemaWithoutMigrating(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authors.db")
	old := openTest(t, path, oldAccountMigrations(t))

	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	_, err := OpenExisting(context.Background(), path)
	if err == nil || err.Error() != fmt.Sprintf("the database is at schema version 3, this program needs %d: start the new service first", latestVersion(t)) {
		t.Fatalf("an operator command must refuse schema version 3 with the upgrade instruction: %v", err)
	}

	check := openTest(t, path, oldAccountMigrations(t))

	if version, versionErr := schemaVersion(context.Background(), check.DB()); versionErr != nil || version != 3 {
		t.Fatalf("a command must not migrate the old service database: version %d (%v)", version, versionErr)
	}
}

func TestOldCommandRefusesNewServiceSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authors.db")
	newStore, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}

	if err = newStore.Close(); err != nil {
		t.Fatal(err)
	}

	_, err = openExisting(context.Background(), path, oldAccountMigrations(t))
	if err == nil || err.Error() != fmt.Sprintf("the database is at schema version %d, this program needs 3: start the new service first", latestVersion(t)) {
		t.Fatalf("an older command must refuse the newer service schema: %v", err)
	}

	check, err := OpenExisting(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = check.Close() }()

	if version, versionErr := schemaVersion(context.Background(), check.DB()); versionErr != nil || version != latestVersion(t) {
		t.Fatalf("the old command must not change the new service schema: version %d (%v)", version, versionErr)
	}
}

func TestOpenExistingRefusesDatabaseOwnedByAnotherUser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authors.db")
	db := openTest(t, path, source(twoMigrations))

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	otherUID := uint32(os.Geteuid()) + 1

	if _, err := openExistingAs(context.Background(), path, source(twoMigrations), otherUID); err == nil || err.Error() != "the database must be owned by the current user" {
		t.Fatalf("an operator command must refuse a database owned by another user: %v", err)
	}
}

func TestOpenExistingDoesNotCreateAMissingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "authors.db")

	if _, err := OpenExisting(context.Background(), path); err == nil {
		t.Fatal("an operator command must refuse a missing database")
	}

	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the operator command created a database: %v", err)
	}
}

func TestOpenExistingRefusesAnInsecureDatabaseMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authors.db")
	s := openTest(t, path, source(twoMigrations))

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := OpenExisting(context.Background(), path); err == nil {
		t.Fatal("operator commands must refuse a database readable by other users")
	}
}

func TestOpenSetsPragmas(t *testing.T) {
	s := openTest(t, filepath.Join(t.TempDir(), "authors.db"), source(twoMigrations))

	var mode string

	if err := s.DB().QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("want the wal journal, got %q (%v)", mode, err)
	}

	if n := count(t, s, "PRAGMA foreign_keys"); n != 1 {
		t.Error("foreign keys must be on")
	}

	if n := count(t, s, "PRAGMA busy_timeout"); n != 5000 {
		t.Errorf("want a 5000 ms busy timeout, got %d", n)
	}
}

func TestSnapshotCopiesTheDatabase(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, filepath.Join(dir, "authors.db"), source(twoMigrations))
	dest := filepath.Join(dir, "backup.db")

	if err := s.SnapshotTo(context.Background(), dest); err != nil {
		t.Fatal(err)
	}

	copied := openTest(t, dest, source(twoMigrations))

	if n := count(t, copied, "SELECT COUNT(*) FROM items"); n != 1 {
		t.Errorf("the snapshot must hold the data, got %d rows", n)
	}

	if err := s.SnapshotTo(context.Background(), dest); err == nil {
		t.Error("a snapshot must not overwrite a file")
	}
}

func TestConcurrentReadThenWriteTransactionsAllSucceed(t *testing.T) {
	s := openTest(t, filepath.Join(t.TempDir(), "authors.db"), source(map[string]string{
		"0001_counter.sql": "CREATE TABLE counter (n INTEGER NOT NULL) STRICT; INSERT INTO counter (n) VALUES (0);",
	}))

	const workers, rounds = 8, 25

	var wg sync.WaitGroup

	failures := make(chan error, workers*rounds)

	for range workers {
		wg.Add(1)

		go func() {
			defer wg.Done()

			for range rounds {
				failures <- bump(s)
			}
		}()
	}

	wg.Wait()
	close(failures)

	for err := range failures {
		if err != nil {
			t.Fatalf("a transaction that reads and then writes must wait for the lock, not fail: %v", err)
		}
	}

	if n := count(t, s, "SELECT n FROM counter"); n != workers*rounds {
		t.Errorf("want %d, got %d", workers*rounds, n)
	}
}

func bump(s *Store) error {
	tx, err := s.DB().BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}

	var n int

	if err := tx.QueryRow("SELECT n FROM counter").Scan(&n); err != nil {
		_ = tx.Rollback()

		return err
	}

	if _, err := tx.Exec("UPDATE counter SET n = ?", n+1); err != nil {
		_ = tx.Rollback()

		return err
	}

	return tx.Commit()
}

func TestAMigrationAnotherOpenerAppliedFirstIsSkipped(t *testing.T) {
	s := openTest(t, filepath.Join(t.TempDir(), "authors.db"), source(map[string]string{"README.md": ""}))

	list, err := source(twoMigrations).load()
	if err != nil {
		t.Fatal(err)
	}

	// The second call is the opener that read the version before the first one finished.
	for range 2 {
		if err := apply(context.Background(), s.DB(), list[0]); err != nil {
			t.Fatalf("an applied migration must be skipped, not run again: %v", err)
		}
	}

	if n := count(t, s, "SELECT COUNT(*) FROM schema_migrations"); n != 1 {
		t.Errorf("want one record, got %d", n)
	}
}

func TestTwoOpenersOnOneNewFile(t *testing.T) {
	src := source(map[string]string{"0001_two.sql": "CREATE TABLE a (x INTEGER); CREATE TABLE b (x INTEGER);"})

	for range 10 {
		path := filepath.Join(t.TempDir(), "authors.db")
		results := make(chan error, 2)

		for range 2 {
			go func() {
				s, err := open(context.Background(), path, src)
				if err == nil {
					err = s.Close()
				}

				results <- err
			}()
		}

		for range 2 {
			if err := <-results; err != nil {
				t.Fatalf("two processes opening one new file must both succeed: %v", err)
			}
		}
	}
}

// A database of the version before submissions, with an account, a name and builds an operator queued by hand, opens with
// the current code: everything stays, the builds belong to nobody, and the new table holds only what it should.
func TestSubmissionsMigrationKeepsOperatorBuildsUnattached(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authors.db")
	oldFiles := make(map[string]string)

	for _, name := range []string{
		"0001_accounts.sql",
		"0002_request_limits.sql",
		"0003_reset_links.sql",
		"0004_admin_authentication.sql",
		"0005_plugin_registrations.sql",
		"0006_build_jobs.sql",
		"0007_build_archives.sql",
	} {
		data, err := fs.ReadFile(migrationFiles, "migrations/"+name)
		if err != nil {
			t.Fatal(err)
		}

		oldFiles[name] = string(data)
	}

	old := openTest(t, path, source(oldFiles))

	for _, statement := range []string{
		`INSERT INTO accounts (email, email_key, display_name, display_name_key, author_id, password_hash, created_at)
			VALUES ('person@example.org', 'person@example.org', 'Person', 'person', 'person-id', 'hash', 123)`,
		`INSERT INTO plugin_registrations (account_id, name, name_fold, source_url, folder, license, created_at, updated_at)
			VALUES (1, 'ping', 'ping', 'https://git.example.org/ping', '', 'MIT', 100, 100)`,
		`INSERT INTO build_jobs (state, source_url, tag, folder, created_at, attempts, finished_at, commit_sha)
			VALUES ('succeeded', 'https://git.example.org/ping', 'v1', 'p', 1, 1, 2, '` + strings.Repeat("a", 40) + `')`,
		`INSERT INTO build_jobs (state, source_url, tag, folder, created_at, attempts, finished_at, error_code)
			VALUES ('failed', 'https://git.example.org/ping', 'v2', 'p', 3, 1, 4, 'build-failed')`,
	} {
		if _, err := old.DB().Exec(statement); err != nil {
			t.Fatal(err)
		}
	}

	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	current, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = current.Close() }()

	if count(t, current, "SELECT COUNT(*) FROM accounts") != 1 || count(t, current, "SELECT COUNT(*) FROM plugin_registrations") != 1 ||
		count(t, current, "SELECT COUNT(*) FROM build_jobs WHERE state IN ('succeeded', 'failed')") != 2 ||
		count(t, current, "SELECT COUNT(*) FROM plugin_submissions") != 0 {
		t.Fatal("the account, the name and the operator's builds stay, and no build is given to anybody")
	}

	insert := func(job int, registration any, outcome, closed any) error {
		_, execErr := current.DB().Exec(
			`INSERT INTO plugin_submissions (account_id, registration_id, plugin_name, source_url, folder, license, tag, lang, job_id,
				created_at, outcome, closed_at) VALUES (1, ?, 'ping', 'https://git.example.org/ping', 'p', 'MIT', 'v1', 'en', ?, 5, ?, ?)`,
			registration, job, outcome, closed,
		)

		return execErr
	}

	if err = insert(1, 1, nil, nil); err != nil {
		t.Fatal(err)
	}

	for _, refused := range []struct {
		why      string
		job      int
		reg      any
		outcome  any
		closedAt any
	}{
		{"a second open submission of one plugin", 2, 1, nil, nil},
		{"a second submission of one build", 1, nil, "failed", 6},
		{"a build that does not exist", 99, nil, "failed", 6},
		{"an outcome with no end time", 2, nil, "failed", nil},
		{"an end time with no outcome", 2, nil, nil, 6},
	} {
		if insertErr := insert(refused.job, refused.reg, refused.outcome, refused.closedAt); insertErr == nil {
			t.Errorf("the table must refuse %s", refused.why)
		}
	}

	if err = insert(2, 1, "failed", 6); err != nil {
		t.Fatalf("a closed submission does not stop another open one: %v", err)
	}

	if _, err = current.DB().Exec("DELETE FROM plugin_registrations WHERE id = 1"); err != nil {
		t.Fatalf("a name can be removed while closed submissions refer to it: %v", err)
	}
}
