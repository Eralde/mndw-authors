package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/config"
	"github.com/eralde/mndw-authors/internal/mail"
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

	if c := run(context.Background(), []string{"--help"}, &stdout, &bytes.Buffer{}, nil); c != 0 || !strings.Contains(stdout.String(), "--dev") {
		t.Errorf("want exit 0 and the flag list, got %d %q", c, stdout.String())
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
