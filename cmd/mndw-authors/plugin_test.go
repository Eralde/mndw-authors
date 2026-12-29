package main

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/config"
	"github.com/eralde/mndw-authors/internal/store"
)

// seedNames makes one account and the plugin names the commands are tried on.
func seedNames(t *testing.T, db *store.Store, now int64) {
	t.Helper()

	if _, err := db.DB().Exec(
		`INSERT INTO accounts (id, email, email_key, display_name, display_name_key, author_id, password_hash, created_at)
		VALUES (1, 'holder@example.org', 'holder@example.org', 'Holder', 'holder', 'holder', 'hash', ?)`,
		now,
	); err != nil {
		t.Fatal(err)
	}

	for i, row := range []struct {
		name     string
		approved bool
	}{{"free-up", false}, {"approved-one", true}, {"busy-one", false}} {
		var approvedAt any

		if row.approved {
			approvedAt = now
		}

		if _, err := db.DB().Exec(
			`INSERT INTO plugin_registrations (id, account_id, name, name_fold, source_url, folder, license, created_at, updated_at, approved_at)
			VALUES (?, 1, ?, ?, 'https://example.org/repo', '', 'MIT', ?, ?, ?)`,
			i+1,
			row.name,
			strings.ReplaceAll(row.name, "-", ""),
			now,
			now,
			approvedAt,
		); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := db.DB().Exec(
		`INSERT INTO build_jobs (id, state, source_url, tag, folder, created_at) VALUES (1, 'queued', 'https://example.org/repo', 'v1', '', ?)`,
		now,
	); err != nil {
		t.Fatal(err)
	}

	if _, err := db.DB().Exec(
		`INSERT INTO plugin_submissions (account_id, registration_id, plugin_name, source_url, folder, license, tag, lang, job_id, created_at)
		VALUES (1, 3, 'busy-one', 'https://example.org/repo', '', 'MIT', 'v1', 'en', 1, ?)`,
		now,
	); err != nil {
		t.Fatal(err)
	}
}

func TestPluginFreeRefusesAndFreesAndTellsWhoHeldTheName(t *testing.T) {
	dataDir := t.TempDir()
	db, err := store.Open(context.Background(), filepath.Join(dataDir, config.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}

	seedNames(t, db, time.Now().UnixMicro())

	settings := config.Settings{DataDir: dataDir, Dev: true}
	invoke := func(stdin string, args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := runOperatorCommand(context.Background(), settings, args, strings.NewReader(stdin), &stdout, &stderr)

		return code, stdout.String(), stderr.String()
	}

	count := func(name string) int {
		var n int

		if err = db.DB().QueryRow("SELECT COUNT(*) FROM plugin_registrations WHERE name = ?", name).Scan(&n); err != nil {
			t.Fatal(err)
		}

		return n
	}

	for _, row := range []struct {
		name, args, stdin, reason string
	}{
		{"an unknown name", "nothing-here --yes", "", "no plugin has this name"},
		{"an approved name", "approved-one --yes", "", "approved version"},
		{"a name with an open submission", "busy-one --yes", "", "reject or cancel it first"},
		{"a look-alike", "freeup --yes", "", "the registered name is free-up"},
		{"the wrong name typed", "free-up", "free-u\n", "was not freed"},
		{"no name", "--yes", "", "exactly one plugin name"},
		{"two names", "free-up busy-one --yes", "", "exactly one plugin name"},
	} {
		code, stdout, stderr := invoke(row.stdin, append([]string{"plugin", "free"}, strings.Fields(row.args)...)...)

		if code != 2 || !strings.Contains(stderr, row.reason) || strings.Contains(stderr, "holder@example.org") ||
			strings.Contains(stdout, "Freed") || strings.Contains(stdout, "holder@example.org") {
			t.Fatalf("%s: %d %q %q", row.name, code, stdout, stderr)
		}
	}

	for _, name := range []string{"free-up", "approved-one", "busy-one"} {
		if count(name) != 1 {
			t.Fatalf("a refusal changes nothing: %s", name)
		}
	}

	code, stdout, stderr := invoke("free-up\n", "plugin", "free", "free-up")

	if !strings.Contains(stdout, "The name is held by account 1. Type the plugin name to confirm: ") || strings.Contains(stderr, "Type the plugin name") {
		t.Fatalf("the prompt is on standard output and names the account id: %q %q", stdout, stderr)
	}

	if code != 0 || !strings.Contains(stdout, "free-up") || !strings.Contains(stdout, "holder@example.org") ||
		strings.Contains(stderr, "holder@example.org") || !strings.Contains(stderr, "plugin free account=1 name=free-up ok") || count("free-up") != 0 {
		t.Fatalf("the name is freed after the name is typed: %d %q %q", code, stdout, stderr)
	}

	for _, name := range []string{"approved-one", "busy-one"} {
		if count(name) != 1 {
			t.Fatalf("only the exact name is freed, not the others of the holder: %s", name)
		}
	}

	code, _, stderr = invoke("", "plugin", "free", "free-up", "--yes")

	if code != 2 || !strings.Contains(stderr, "no plugin has this name") {
		t.Fatalf("a name that is freed is unknown: %d %q", code, stderr)
	}
}

func TestPluginFreeWorksBesideARunningService(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")

	t.Setenv("TMPDIR", tmp)

	ctx, stop := context.WithCancel(context.Background())

	defer stop()

	var stderr bytes.Buffer

	addr := make(chan string, 1)
	code := make(chan int, 1)
	args := []string{"--dev", "--data-dir", dataDir, "--listen", "127.0.0.1:0", "--base-url", "http://127.0.0.1:1"}

	go func() {
		code <- run(ctx, args, &bytes.Buffer{}, &stderr, func(a string) { addr <- a })
	}()

	select {
	case <-addr:
	case c := <-code:
		t.Fatalf("the service exited with %d: %s", c, stderr.String())
	case <-time.After(10 * time.Second):
		t.Fatal("the service did not start")
	}

	// A second connection, as a second process has it: the service keeps its own open.
	db, err := store.OpenExisting(ctx, filepath.Join(dataDir, config.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = db.Close() }()

	seedNames(t, db, time.Now().UnixMicro())

	var stdout, commandLog bytes.Buffer

	if c := run(ctx, append(append([]string{}, args[:3]...), "plugin", "free", "free-up", "--yes"), &stdout, &commandLog, nil); c != 0 {
		t.Fatalf("the command beside the service: %d %q", c, commandLog.String())
	}

	var left int

	if err = db.DB().QueryRow("SELECT COUNT(*) FROM plugin_registrations WHERE name = 'free-up'").Scan(&left); err != nil || left != 0 {
		t.Fatalf("the name is freed in the service's database: %d %v", left, err)
	}

	if !strings.Contains(stdout.String(), "holder@example.org") {
		t.Fatalf("the output names the holder: %q", stdout.String())
	}

	stop()

	if c := <-code; c != 0 {
		t.Fatalf("the service stops cleanly after the command: %d %s", c, stderr.String())
	}
}

type brokenOutput struct{}

func (brokenOutput) Write([]byte) (int, error) { return 0, errors.New("no space left") }

func TestPluginFreeSaysThatTheNameWasFreedWhenTheOutputCannotBeWritten(t *testing.T) {
	dataDir := t.TempDir()
	db, err := store.Open(context.Background(), filepath.Join(dataDir, config.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}

	seedNames(t, db, time.Now().UnixMicro())

	var stderr bytes.Buffer

	code := runOperatorCommand(
		context.Background(),
		config.Settings{DataDir: dataDir, Dev: true},
		[]string{"plugin", "free", "free-up", "--yes"},
		strings.NewReader(""),
		brokenOutput{},
		&stderr,
	)

	var left int

	if err = db.DB().QueryRow("SELECT COUNT(*) FROM plugin_registrations WHERE name = 'free-up'").Scan(&left); err != nil {
		t.Fatal(err)
	}

	if left != 0 || code != 2 || !strings.Contains(stderr.String(), "plugin free account=1 name=free-up ok") ||
		!strings.Contains(stderr.String(), "the name was freed, but the output could not be written") {
		t.Fatalf("the log says the name is freed and for which account: %d %q", code, stderr.String())
	}
}

func TestTheDeletionPromptGoesToStandardOutput(t *testing.T) {
	dataDir := t.TempDir()
	db, err := store.Open(context.Background(), filepath.Join(dataDir, config.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}

	seedNames(t, db, time.Now().UnixMicro())

	var stdout, stderr bytes.Buffer

	code := runOperatorCommand(
		context.Background(),
		config.Settings{DataDir: dataDir, Dev: true},
		[]string{"account", "delete", "holder"},
		strings.NewReader("holder@example.org\n"),
		&stdout,
		&stderr,
	)

	if code != 0 || !strings.Contains(stdout.String(), "Type the account address to confirm deletion") ||
		strings.Contains(stderr.String(), "Type the account address") || strings.Contains(stderr.String(), "holder@example.org") {
		t.Fatalf("the prompt is on standard output: %d %q %q", code, stdout.String(), stderr.String())
	}
}
