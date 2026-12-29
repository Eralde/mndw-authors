package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/config"
	"github.com/eralde/mndw-authors/internal/mail"
	"github.com/eralde/mndw-authors/internal/store"
)

func TestDevServiceServesAndStopsCleanly(t *testing.T) {
	tmp := t.TempDir()

	t.Setenv("TMPDIR", tmp)

	ctx, stop := context.WithCancel(context.Background())

	defer stop()

	var stderr bytes.Buffer

	addr := make(chan string, 1)
	code := make(chan int, 1)

	go func() {
		code <- run(ctx, []string{"--dev", "--listen", "127.0.0.1:0", "--base-url", "http://127.0.0.1:1"}, &bytes.Buffer{}, &stderr, func(a string) { addr <- a })
	}()

	var listening string

	select {
	case listening = <-addr:
	case c := <-code:
		t.Fatalf("the service exited with %d: %s", c, stderr.String())
	case <-time.After(10 * time.Second):
		t.Fatal("the service did not start")
	}

	resp, err := http.Get("http://" + listening + "/healthz")
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("want /healthz 200, got %d", resp.StatusCode)
	}

	// The plugin pages are registered: an anonymous visitor is sent to sign in, not told that the page is missing.
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	resp, err = noRedirect.Get("http://" + listening + "/plugins")
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Errorf("want /plugins to send an anonymous visitor to /login, got %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	req, err := http.NewRequest("GET", "http://"+listening+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}

	req.Host = "authors.example.org"

	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusMisdirectedRequest {
		t.Errorf("--dev must refuse a request for another host with 421, got %d", resp.StatusCode)
	}

	// A connection the client opened but never used would keep the server waiting for its grace period.
	http.DefaultClient.CloseIdleConnections()
	stop()

	if c := <-code; c != 0 {
		t.Errorf("a stop must exit 0, got %d: %s", c, stderr.String())
	}

	if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
		t.Errorf("the temporary data folder must be removed after the stop, found %d entries", len(entries))
	}
}

func TestPluginPagesTakeTheReservedNamesOfTheSettings(t *testing.T) {
	options := pluginOptions(config.Settings{ReservedPluginNames: []string{"mndw", "team-tools"}}, nil, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))

	if !slices.Equal(options.ReservedPluginNames, []string{"mndw", "team-tools"}) {
		t.Fatalf("the reserved names of the settings must reach the plugin pages: %v", options.ReservedPluginNames)
	}
}

func TestStartRefusesProductionSettingsWithoutDev(t *testing.T) {
	var stderr bytes.Buffer

	if c := run(context.Background(), []string{"--outbox-dir", "/tmp/outbox"}, &bytes.Buffer{}, &stderr, nil); c != 2 {
		t.Errorf("want exit code 2, got %d", c)
	}

	if !strings.Contains(stderr.String(), "outbox_dir") {
		t.Errorf("the refusal must name the setting: %q", stderr.String())
	}
}

func TestHelpPrintsTheFlags(t *testing.T) {
	var stdout bytes.Buffer

	if c := run(context.Background(), []string{"--help"}, &stdout, &bytes.Buffer{}, nil); c != 0 ||
		!strings.Contains(stdout.String(), "--dev") || !strings.Contains(stdout.String(), "admin grant") || !strings.Contains(stdout.String(), "account export") {
		t.Errorf("want exit 0 and the flag list, got %d %q", c, stdout.String())
	}
}

func TestOperatorCommandConfigurationErrorIsOneLine(t *testing.T) {
	var stderr bytes.Buffer
	args := []string{
		"--listen", "not-an-address",
		"--base-url", "not-a-url",
		"--data-dir", "relative",
		"admin", "grant", "operator-id",
	}

	if code := run(context.Background(), args, &bytes.Buffer{}, &stderr, nil); code != 2 {
		t.Fatalf("bad command settings must exit 2, got %d", code)
	}

	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")

	if len(lines) != 1 || !strings.Contains(lines[0], "; ") {
		t.Fatalf("configuration errors must be one joined stderr line: %q", stderr.String())
	}
}

func TestPrepareSender(t *testing.T) {
	const from = "authors@example.org"

	mailSettings := config.Settings{
		MailFrom:      from,
		MailProjectID: "project-1",
		MailAPIKey:    config.NewSecret("key-1"),
	}
	noMail := config.Settings{MailFrom: from}
	development := config.Settings{Dev: true, MailFrom: from}

	cases := []struct {
		name     string
		settings config.Settings
		wantType string
		wantWarn bool
	}{
		{"the provider", mailSettings, "*mail.Scaleway", false},
		{"files in development", development, "*mail.Outbox", false},
		{"no letters without the settings", noMail, "<nil>", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer

			sender, err := prepareSender(tc.settings, t.TempDir(), slog.New(slog.NewTextHandler(&logged, nil)))
			if err != nil {
				t.Fatal(err)
			}

			got := "<nil>"

			switch sender.(type) {
			case *mail.Scaleway:
				got = "*mail.Scaleway"
			case *mail.Outbox:
				got = "*mail.Outbox"
			}

			if got != tc.wantType || (sender == nil) != (tc.wantType == "<nil>") {
				t.Errorf("want %s, got %T", tc.wantType, sender)
			}

			if warned := strings.Contains(logged.String(), "no mail provider is set up"); warned != tc.wantWarn {
				t.Errorf("the warning that no letters are sent: want %v, log %q", tc.wantWarn, logged.String())
			}

			if strings.Contains(logged.String(), "key-1") {
				t.Errorf("the log shows the key: %q", logged.String())
			}
		})
	}
}

func TestOperatorCommandsUseTheExistingServiceDatabase(t *testing.T) {
	dataDir := t.TempDir()
	db, err := store.Open(context.Background(), filepath.Join(dataDir, config.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = db.Close() }()

	if _, err = db.DB().Exec(
		`INSERT INTO accounts (email, email_key, display_name, display_name_key, author_id, password_hash, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"operator@example.org",
		"operator@example.org",
		"Operator Person",
		"operator person",
		"operator-person",
		"stored-password-hash",
		1,
	); err != nil {
		t.Fatal(err)
	}

	settings := config.Settings{DataDir: dataDir, Dev: true}
	invoke := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := runOperatorCommand(context.Background(), settings, args, strings.NewReader(""), &stdout, &stderr)

		return code, stdout.String(), stderr.String()
	}

	code, grantOutput, grantLog := invoke("admin", "grant", "operator@example.org")

	if code != 0 || !strings.Contains(grantOutput, "One-use enrollment code") || !strings.Contains(grantLog, "admin grant account=1 ok") || strings.Contains(grantLog, "operator@example.org") {
		t.Fatalf("admin grant output/log mismatch: %d %q %q", code, grantOutput, grantLog)
	}

	grantCode := strings.TrimSpace(strings.TrimPrefix(grantOutput, "One-use enrollment code (expires in 24 hours): "))

	if grantCode == grantOutput || grantCode == "" {
		t.Fatalf("grant did not print a one-use code: %q", grantOutput)
	}

	if exitCode, resetOutput, resetLog := invoke("admin", "reset-totp", "operator-person"); exitCode != 0 || !strings.Contains(resetOutput, "One-use enrollment code") || !strings.Contains(resetLog, "admin reset-totp account=1 ok") {
		t.Fatalf("TOTP reset failed by author id: %d %q %q", exitCode, resetOutput, resetLog)
	}

	if exitCode, _, resetLog := invoke("admin", "revoke", "operator@example.org"); exitCode != 0 || !strings.Contains(resetLog, "admin revoke account=1 ok") {
		t.Fatalf("admin revoke failed: %d %q", exitCode, resetLog)
	}

	if exitCode, _, blockLog := invoke("account", "block", "operator-person"); exitCode != 0 || !strings.Contains(blockLog, "account block account=1 ok") {
		t.Fatalf("account block failed: %d %q", exitCode, blockLog)
	}

	if exitCode, _, unblockLog := invoke("account", "unblock", "operator@example.org"); exitCode != 0 || !strings.Contains(unblockLog, "account unblock account=1 ok") {
		t.Fatalf("account unblock failed: %d %q", exitCode, unblockLog)
	}

	code, exported, exportLog := invoke("account", "export", "operator-person")

	if code != 0 || !strings.Contains(exported, `"omitted_fields"`) || strings.Contains(exported, "stored-password-hash") || !strings.Contains(exportLog, "account export account=1 ok") {
		t.Fatalf("account export failed or leaked a password hash: %d %q %q", code, exported, exportLog)
	}

	if exitCode, _, deleteLog := invoke("account", "delete", "operator@example.org", "--yes"); exitCode != 0 || !strings.Contains(deleteLog, "account delete account=1 ok") {
		t.Fatalf("account delete failed: %d %q", exitCode, deleteLog)
	}

	var address any
	var displayName string

	if err = db.DB().QueryRow("SELECT email, display_name FROM accounts WHERE author_id = ?", "operator-person").Scan(&address, &displayName); err != nil {
		t.Fatal(err)
	}

	if address != nil || displayName != "Operator Person" {
		t.Fatalf("delete must clear the address and retain the public name: %v %q", address, displayName)
	}
}

func TestOperatorCommandRefusesMissingDatabaseWithOneLine(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "missing")
	var stdout, stderr bytes.Buffer
	code := runOperatorCommand(
		context.Background(),
		config.Settings{DataDir: dataDir, Dev: true},
		[]string{"account", "block", "nobody@example.org"},
		strings.NewReader(""),
		&stdout,
		&stderr,
	)

	if code == 0 || stdout.Len() != 0 || strings.Count(strings.TrimSpace(stderr.String()), "\n") != 0 {
		t.Fatalf("bad command must fail with one line and no output: %d %q %q", code, stdout.String(), stderr.String())
	}

	if _, err := os.Stat(filepath.Join(dataDir, config.DatabaseFile)); !os.IsNotExist(err) {
		t.Fatalf("a server command created a missing database: %v", err)
	}
}

func TestConcurrentOperatorCommandsWaitForSQLiteWrites(t *testing.T) {
	dataDir := t.TempDir()
	db, err := store.Open(context.Background(), filepath.Join(dataDir, config.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = db.Close() }()

	const accounts = 8

	for i := range accounts {
		authorID := fmt.Sprintf("person-%d", i)
		address := fmt.Sprintf("person-%d@example.org", i)

		if _, err = db.DB().Exec(
			`INSERT INTO accounts (email, email_key, display_name, display_name_key, author_id, password_hash, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			address,
			address,
			fmt.Sprintf("Person %d", i),
			fmt.Sprintf("person %d", i),
			authorID,
			"stored-password-hash",
			int64(i+1),
		); err != nil {
			t.Fatal(err)
		}
	}

	start := make(chan struct{})
	results := make(chan int, accounts)
	var workers sync.WaitGroup

	for i := range accounts {
		workers.Add(1)

		go func(i int) {
			defer workers.Done()

			<-start

			var stderr bytes.Buffer
			code := runOperatorCommand(
				context.Background(),
				config.Settings{DataDir: dataDir, Dev: true},
				[]string{"account", "block", fmt.Sprintf("person-%d", i)},
				strings.NewReader(""),
				&bytes.Buffer{},
				&stderr,
			)

			if code != 0 && !strings.Contains(stderr.String(), "database is locked") {
				t.Errorf("unexpected operator command error: %d %q", code, stderr.String())
			}

			results <- code
		}(i)
	}

	close(start)
	workers.Wait()
	close(results)

	for code := range results {
		if code != 0 {
			t.Errorf("concurrent account command failed with %d", code)
		}
	}

	var blocked int

	if err = db.DB().QueryRow("SELECT COUNT(*) FROM accounts WHERE is_blocked = 1").Scan(&blocked); err != nil {
		t.Fatal(err)
	}

	if blocked != accounts {
		t.Fatalf("all concurrent account changes must be committed, got %d of %d", blocked, accounts)
	}
}

func TestAccountDeletionConfirmationMatchesTypedAddress(t *testing.T) {
	var prompt bytes.Buffer

	if !confirmAccountDeletion(strings.NewReader("Person@Example.org\n"), &prompt, "person@example.org") {
		t.Fatal("the typed account address should confirm deletion without case sensitivity")
	}

	if confirmAccountDeletion(strings.NewReader("person@example.org extra\n"), &prompt, "person@example.org") {
		t.Fatal("extra text must not confirm deletion")
	}

	if !confirmAccountDeletion(strings.NewReader("person@example.org"), &prompt, "person@example.org") {
		t.Fatal("an exact address ending at EOF should confirm deletion")
	}
}
