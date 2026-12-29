package builder

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/jobs"
	"github.com/eralde/mndw-authors/internal/snapshot"
)

var testLimits = jobs.Limits{
	Snapshot:   snapshot.Limits{MaxEntries: 200, MaxBytes: 64 << 10},
	PatchBytes: 4096,
	LockBytes:  4096,
	LogBytes:   64 << 10,
}

func requireTool(t *testing.T, name string) {
	t.Helper()

	if _, err := exec.LookPath(name); err != nil {
		t.Skipf("%s is not installed", name)
	}
}

// gitEnv isolates a test's git from the machine's own configuration.
func gitEnv(dir string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + dir,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.org", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.org",
		"GIT_AUTHOR_DATE=2026-12-28T10:00:00Z", "GIT_COMMITTER_DATE=2026-12-28T10:00:00Z",
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()

	cmd := exec.Command("git", args...)

	cmd.Dir = dir
	cmd.Env = gitEnv(dir)

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}

	return strings.TrimSpace(string(out))
}

// testRepo is a repository on disk that a development builder reads through file://.
type testRepo struct {
	t   *testing.T
	dir string
}

func newRepo(t *testing.T) *testRepo {
	t.Helper()

	requireTool(t, "git")

	dir := filepath.Join(t.TempDir(), "repo")

	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	git(t, dir, "init", "-q", "-b", "main")

	return &testRepo{t: t, dir: dir}
}

func (r *testRepo) write(name, content string) {
	r.t.Helper()

	path := filepath.Join(r.dir, name)

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *testRepo) commit(message string) string {
	r.t.Helper()

	git(r.t, r.dir, "add", "-A")
	git(r.t, r.dir, "commit", "-q", "--allow-empty", "-m", message)

	return git(r.t, r.dir, "rev-parse", "HEAD")
}

func (r *testRepo) url() string {
	return "file://" + r.dir
}

// hostRunner runs a stage script on the host, with git and sh of this machine, in place of a container: the
// container's paths are mapped to folders of the test. It keeps every Spec it was given.
type hostRunner struct {
	t        *testing.T
	scripts  string
	checkCLI string

	mu    sync.Mutex
	specs []Spec

	// path is put before PATH: a fake program of the build image (pnpm).
	path string

	// after runs when a stage whose name contains the key has ended (to move a tag between two stages).
	after map[string]func()
	// replace answers a stage instead of running it.
	replace func(ctx context.Context, spec Spec) (int, error, bool)
}

func (h *hostRunner) calls() []Spec {
	h.mu.Lock()

	defer h.mu.Unlock()

	return append([]Spec(nil), h.specs...)
}

func (h *hostRunner) Run(ctx context.Context, spec Spec) (int, error) {
	h.mu.Lock()

	h.specs = append(h.specs, spec)

	h.mu.Unlock()

	if h.replace != nil {
		if code, err, done := h.replace(ctx, spec); done {
			return code, err
		}
	}

	work := scratchDir(h.t)
	in := scratchDir(h.t)

	mapPath := func(value string) string {
		if value == "/opt/mndw-check/mndw" {
			return h.checkCLI
		}

		for _, m := range spec.Mounts {
			if value == m.Target {
				return m.Source
			}
		}

		if rest, ok := strings.CutPrefix(value, "/mndw/scripts"); ok {
			return h.scripts + rest
		}

		if rest, ok := strings.CutPrefix(value, "/work"); ok {
			return work + rest
		}

		return value
	}

	for _, m := range spec.Mounts {
		if strings.HasPrefix(m.Target, "/mndw/in/") {
			if err := os.Symlink(m.Source, filepath.Join(in, filepath.Base(m.Target))); err != nil {
				h.t.Fatal(err)
			}
		}
	}

	command := spec.Command

	// The relay is a container's way to the proxy; here the stage runs without it.
	if len(command) > 1 && command[0] == "/mndw/builder" {
		for i, word := range command {
			if word == "--" {
				command = command[i+1:]

				break
			}
		}
	}

	argv := make([]string, 0, len(command))

	for _, word := range command[1:] {
		argv = append(argv, mapPath(word))
	}

	cmd := exec.CommandContext(ctx, command[0], argv...)

	cmd.Env = []string{
		"PATH=" + h.path + string(os.PathListSeparator) + os.Getenv("PATH"),
		"MNDW_WORK=" + work,
		"MNDW_IN=" + in,
		"MNDW_CHECK_CLI=" + h.checkCLI,
	}

	for name, value := range spec.Env {
		cmd.Env = append(cmd.Env, name+"="+mapPath(value))
	}

	cmd.Stdout = spec.Stdout
	cmd.Stderr = spec.Stderr

	err := cmd.Run()

	for key, fn := range h.after {
		if strings.Contains(spec.Name, key) {
			fn()
		}
	}

	var exit *exec.ExitError

	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &exit):
		return exit.ExitCode(), nil
	default:
		return 0, err
	}
}

// fakeReporter records what a job reports.
type fakeReporter struct {
	mu       sync.Mutex
	stages   []jobs.Stage
	commits  []string
	log      strings.Builder
	previous []byte
	size     int64
	sum      string
}

func (f *fakeReporter) Stage(_ context.Context, stage jobs.Stage) error {
	f.mu.Lock()

	defer f.mu.Unlock()

	f.stages = append(f.stages, stage)

	return nil
}

func (f *fakeReporter) Commit(_ context.Context, commit string) error {
	f.mu.Lock()

	defer f.mu.Unlock()

	f.commits = append(f.commits, commit)

	return nil
}

func (f *fakeReporter) Log(text string) {
	f.mu.Lock()

	defer f.mu.Unlock()

	f.log.WriteString(text)
}

func (f *fakeReporter) Previous(_ context.Context, dst io.Writer) (int64, string, error) {
	_, err := dst.Write(f.previous)

	return f.size, f.sum, err
}

func newTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newTestBuilder(t *testing.T, runner Runner, dev bool) *Builder {
	t.Helper()

	// A Unix socket path is short; the name of a test is not.
	sockets, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(sockets) })

	b, err := New(Options{
		WorkDir:    filepath.Join(t.TempDir(), "work"),
		SocketDir:  sockets,
		Image:      "test-image",
		Executable: "/bin/true",
		Dev:        dev,
		Runner:     runner,
		Logger:     newTestLogger(),
		Limits:     DefaultLimits,
	})
	if err != nil {
		t.Fatal(err)
	}

	return b
}

func newHost(t *testing.T) (*hostRunner, *Builder) {
	t.Helper()

	checkDir := t.TempDir()
	checkCLI := filepath.Join(checkDir, "mndw-check")

	if err := os.WriteFile(checkCLI, []byte("#!/bin/sh\nprintf '%s\\n' '{\"version\":\"1.1.2\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	h := &hostRunner{t: t, checkCLI: checkCLI}
	b := newTestBuilder(t, h, true)

	h.scripts = b.scriptsDir

	return h, b
}

func writeExecutable(t *testing.T, name, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)

	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}

	return path
}

var jobCounter atomic.Int64

func jobOf(repo *testRepo, tag, folder string) jobs.Spec {
	return jobs.Spec{ID: jobCounter.Add(1), SourceURL: repo.url(), Tag: tag, Folder: folder, Limits: testLimits}
}

// failureCode runs a job and returns the code of its failure; "" for a success.
func failureCode(t *testing.T, b *Builder, spec jobs.Spec, rep Reporter) (jobs.Code, *Output) {
	t.Helper()

	out, err := b.run(context.Background(), spec, rep, false)

	var failure *Failure

	switch {
	case err == nil:
		t.Cleanup(func() { _ = out.Close() })

		return jobs.CodeNone, out
	case errors.As(err, &failure):
		return failure.Code, nil
	default:
		t.Fatalf("an error of the builder: %v", err)

		return "", nil
	}
}

// readTar lists a tar's regular files and links.
func readTar(t *testing.T, path string) map[string]string {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	files := map[string]string{}
	reader := tar.NewReader(bytes.NewReader(data))

	for {
		header, nextErr := reader.Next()

		if errors.Is(nextErr, io.EOF) {
			return files
		}

		if nextErr != nil {
			t.Fatal(nextErr)
		}

		body, _ := io.ReadAll(reader)

		if header.Typeflag == tar.TypeSymlink {
			files[header.Name] = "-> " + header.Linkname

			continue
		}

		files[header.Name] = string(body)
	}
}

// scratchDir is a folder that goes away with the test. A tool that was run on the host (go) may still be writing a
// telemetry file for a moment after it ended, so the removal tries again.
func scratchDir(t *testing.T) string {
	t.Helper()

	dir, err := os.MkdirTemp("", "mndw-run")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		for range 40 {
			if os.RemoveAll(dir) == nil {
				return
			}

			time.Sleep(25 * time.Millisecond)
		}

		t.Errorf("could not remove %s", dir)
	})

	return dir
}
