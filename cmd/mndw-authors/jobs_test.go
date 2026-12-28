package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/config"
	"github.com/eralde/mndw-authors/internal/store"
)

func newJobsDatabase(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()

	db, err := store.Open(context.Background(), filepath.Join(dir, config.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}

	if err = db.Close(); err != nil {
		t.Fatal(err)
	}

	return dir
}

func runJob(t *testing.T, settings config.Settings, args ...string) (int, string, string) {
	t.Helper()

	var stdout, stderr bytes.Buffer

	code := runJobCommand(context.Background(), settings, append([]string{"job"}, args...), &stdout, &stderr)

	return code, stdout.String(), stderr.String()
}

func TestOnlyADevelopmentRunTakesAFileSourceThroughTheJobCommand(t *testing.T) {
	dir := newJobsDatabase(t)
	production := config.Settings{DataDir: dir}
	development := config.Settings{DataDir: dir, Dev: true}

	if code, out, stderr := runJob(t, production, "enqueue", "https://git.example.org/team/ping", "v1.0.0", "plugins/ping"); code != 0 || out != "1\n" {
		t.Fatalf("an https source: %d %q %s", code, out, stderr)
	}

	if code, _, stderr := runJob(t, production, "enqueue", "file:///srv/repo", "v1.0.0"); code == 0 || !strings.Contains(stderr, "not allowed") {
		t.Fatalf("a server without --dev must refuse a file source: %d %s", code, stderr)
	}

	if code, out, stderr := runJob(t, development, "enqueue", "file:///srv/repo", "v1.0.0"); code != 0 || out != "2\n" {
		t.Fatalf("--dev takes a file source: %d %q %s", code, out, stderr)
	}

	if code, out, _ := runJob(t, production, "show", "1"); code != 0 || !strings.HasPrefix(out, "state=queued ") ||
		!strings.HasSuffix(out, " plugin= version= archives=0\n") {
		t.Fatalf("show: %d %q", code, out)
	}

	for _, bad := range [][]string{
		{"enqueue"}, {"enqueue", "https://git.example.org/a"}, {"enqueue", "https://git.example.org/a", "--x"}, {"show"}, {"show", "x"}, {"show", "99"},
	} {
		if code, _, _ := runJob(t, production, bad...); code == 0 {
			t.Errorf("job %v must fail", bad)
		}
	}

	if code, _, stderr := runJob(t, config.Settings{}, "show", "1"); code == 0 || !strings.Contains(stderr, "--data-dir") {
		t.Errorf("a command never creates a database: %d %s", code, stderr)
	}
}

func TestADevelopmentRunOpensTheBuilderSocketAndAServerWithoutATokenDoesNot(t *testing.T) {
	dir := t.TempDir()
	ctx, stop := context.WithCancel(context.Background())

	defer stop()

	var stderr bytes.Buffer

	ready := make(chan struct{}, 1)
	code := make(chan int, 1)

	go func() {
		code <- run(ctx, []string{"--dev", "--data-dir", dir, "--listen", "127.0.0.1:0", "--base-url", "http://127.0.0.1:1"},
			io.Discard, &stderr, func(string) { ready <- struct{}{} })
	}()

	select {
	case <-ready:
	case c := <-code:
		t.Fatalf("the service exited with %d: %s", c, stderr.String())
	case <-time.After(10 * time.Second):
		t.Fatal("the service did not start")
	}

	socket := filepath.Join(dir, "jobs.sock")
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}

	req, _ := http.NewRequest("POST", "http://builder/v1/take", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the socket needs the token: %d", resp.StatusCode)
	}

	req.Header.Set("Authorization", "Bearer "+config.DevBuilderToken)

	if resp, err = client.Do(req); err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("the development token is accepted: %d", resp.StatusCode)
	}

	client.CloseIdleConnections()
	stop()

	if c := <-code; c != 0 {
		t.Fatalf("a stop must exit 0, got %d: %s", c, stderr.String())
	}

	if _, err = os.Stat(socket); err == nil {
		t.Fatal("the socket must be gone after the stop")
	}
}

func TestWithoutATokenNoSocketIsOpened(t *testing.T) {
	dir := t.TempDir()

	stopped, err := serveJobs(context.Background(), config.Settings{JobsSocket: filepath.Join(dir, "jobs.sock")}, nil, dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-stopped:
	default:
		t.Fatal("with nothing to serve the channel is already closed")
	}

	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("nothing may be created: %v", entries)
	}
}

// "job show" and "job enqueue" run beside the server and change nothing on its disk: a running upload stays, and no
// folder is made.
func TestAJobCommandLeavesTheUploadsOfARunningServerAlone(t *testing.T) {
	dir := newJobsDatabase(t)
	temp := filepath.Join(dir, jobsFolder, ".tmp")

	if err := os.MkdirAll(temp, 0o700); err != nil {
		t.Fatal(err)
	}

	running := filepath.Join(temp, "up-running")

	if err := os.WriteFile(running, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	settings := config.Settings{DataDir: dir}

	if code, _, stderr := runJob(t, settings, "enqueue", "https://git.example.org/team/ping", "v1.0.0"); code != 0 {
		t.Fatalf("enqueue: %d %s", code, stderr)
	}

	if code, _, stderr := runJob(t, settings, "show", "1"); code != 0 {
		t.Fatalf("show: %d %s", code, stderr)
	}

	if _, err := os.Stat(running); err != nil {
		t.Fatalf("a job command removed a running upload: %v", err)
	}
}
