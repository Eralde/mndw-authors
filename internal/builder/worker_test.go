package builder

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/clock"
	"github.com/eralde/mndw-authors/internal/jobs"
	"github.com/eralde/mndw-authors/internal/snapshot"
	"github.com/eralde/mndw-authors/internal/store"
)

const workerToken = "worker-token-worker-token-worker-token"

type stand struct {
	svc    *jobs.Service
	client *Client
	host   *hostRunner
	worker *Worker
	repo   *testRepo
}

// newStand joins the real service and its socket API, the client, the worker and the builder; only the container is
// the host's own git and sh.
func newStand(t *testing.T) *stand {
	t.Helper()

	repo := newRepo(t)

	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "authors.db"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	svc, err := jobs.New(jobs.Options{
		Store:      db,
		Clock:      clock.NewFake(time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)),
		Logger:     logger,
		Dir:        filepath.Join(t.TempDir(), "jobs"),
		AllowLocal: true,
		Limits: jobs.Limits{
			Snapshot:   snapshot.Limits{MaxEntries: 100, MaxBytes: 64 << 10},
			PatchBytes: 4096,
			LockBytes:  4096,
			LogBytes:   4096,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	api, err := jobs.NewAPI(svc, workerToken, logger)
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(api.Handler())

	t.Cleanup(srv.Close)

	host, b := newHost(t)
	client := &Client{http: srv.Client(), token: workerToken, base: srv.URL}

	worker, err := NewWorker(WorkerOptions{Client: client, Builder: b, Logger: logger, HeartbeatEvery: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}

	return &stand{svc: svc, client: client, host: host, worker: worker, repo: repo}
}

func (s *stand) enqueue(t *testing.T, tag string, previous int64) int64 {
	t.Helper()

	id, err := s.svc.Enqueue(context.Background(), jobs.Request{SourceURL: s.repo.url(), Tag: tag, PreviousJobID: previous})
	if err != nil {
		t.Fatal(err)
	}

	return id
}

func (s *stand) runOne(t *testing.T) {
	t.Helper()

	worked, err := s.worker.RunOnce(context.Background())
	if err != nil || !worked {
		t.Fatalf("worked = %v err = %v", worked, err)
	}
}

func (s *stand) job(t *testing.T, id int64) jobs.Job {
	t.Helper()

	job, err := s.svc.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}

	return job
}

func TestWorkerRunsAJobAndItsDifference(t *testing.T) {
	s := newStand(t)

	s.repo.write("a.txt", "one\n")

	commit1 := s.repo.commit("one")

	git(t, s.repo.dir, "tag", "v1")

	first := s.enqueue(t, "v1", 0)

	s.runOne(t)

	job := s.job(t, first)

	if job.State != jobs.StateSucceeded || job.Commit != commit1 || job.Diffed || job.SnapshotSize == 0 {
		t.Fatalf("first job = %+v", job)
	}

	s.repo.write("a.txt", "two\n")
	s.repo.write("pnpm-lock.yaml", "lock: 2\n")

	commit2 := s.repo.commit("two")

	git(t, s.repo.dir, "tag", "v2")

	second := s.enqueue(t, "v2", first)

	s.runOne(t)

	job = s.job(t, second)

	if job.State != jobs.StateSucceeded || job.Commit != commit2 || !job.Diffed || job.PatchSize == 0 || job.LockSize == 0 {
		t.Fatalf("second job = %+v", job)
	}

	file, err := s.svc.Open(context.Background(), second, jobs.FilePatch)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = file.Close() }()

	patch, _ := io.ReadAll(file)

	if !strings.Contains(string(patch), "+two") {
		t.Fatalf("patch = %q", patch)
	}
}

func TestWorkerReportsAFailureWithItsCodeAndLog(t *testing.T) {
	s := newStand(t)

	s.repo.write("a.txt", "one\n")
	s.repo.commit("one")

	id := s.enqueue(t, "v-missing", 0)

	s.runOne(t)

	job := s.job(t, id)

	if job.State != jobs.StateFailed || job.ErrorCode != jobs.CodeTagNotFound {
		t.Fatalf("job = %+v", job)
	}

}

func TestWorkerStopsWhenTheJobIsCanceled(t *testing.T) {
	s := newStand(t)

	s.repo.write("a.txt", "one\n")
	s.repo.commit("one")
	git(t, s.repo.dir, "tag", "v1")

	id := s.enqueue(t, "v1", 0)

	s.host.after = map[string]func(){"-resolve-": func() {
		if err := s.svc.Cancel(context.Background(), id); err != nil {
			t.Error(err)
		}
	}}

	s.runOne(t)

	job := s.job(t, id)

	if job.State != jobs.StateFailed || job.ErrorCode != jobs.CodeCanceled {
		t.Fatalf("job = %+v", job)
	}

	for _, spec := range s.host.calls() {
		if strings.Contains(spec.Name, "-fetch-") {
			t.Fatal("a stage ran after the lease was gone")
		}
	}
}

func TestWorkerErrorOfTheBuilderSendsNoText(t *testing.T) {
	s := newStand(t)

	s.repo.write("a.txt", "one\n")
	s.repo.commit("one")
	git(t, s.repo.dir, "tag", "v1")

	id := s.enqueue(t, "v1", 0)

	s.host.replace = func(context.Context, Spec) (int, error, bool) {
		return 0, errors.New("podman said /srv/secret/path"), true
	}

	s.runOne(t)

	job := s.job(t, id)

	if job.ErrorCode != jobs.CodeBuilderError {
		t.Fatalf("job = %+v", job)
	}

	file, err := s.svc.Open(context.Background(), id, jobs.FileLog)
	if err == nil {
		defer func() { _ = file.Close() }()

		log, _ := io.ReadAll(file)

		if strings.Contains(string(log), "secret") {
			t.Fatalf("the log holds text of the error: %q", log)
		}
	}
}

func TestWorkerTimeLimitIsAFailureOfTheJob(t *testing.T) {
	s := newStand(t)

	s.repo.write("a.txt", "one\n")
	s.repo.commit("one")
	git(t, s.repo.dir, "tag", "v1")

	id := s.enqueue(t, "v1", 0)

	s.host.replace = func(context.Context, Spec) (int, error, bool) { return 0, ErrTimeout, true }

	s.runOne(t)

	if job := s.job(t, id); job.ErrorCode != jobs.CodeTimeLimit {
		t.Fatalf("job = %+v", job)
	}
}

func TestClientErrorsNameNeitherTokenNorAddress(t *testing.T) {
	client := NewClient(filepath.Join(t.TempDir(), "none.sock"), "token-that-must-not-leak")

	_, err := client.Take(context.Background())
	if err == nil {
		t.Fatal("no error without a service")
	}

	for _, leak := range []string{"token-that-must-not-leak", "http://builder"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error %q holds %q", err, leak)
		}
	}
}

func TestSessionLogPiecesKeepCharactersWhole(t *testing.T) {
	s := &session{}

	s.Log(strings.Repeat("é", maxLogPiece))

	piece := s.piece()

	if len(piece) > maxLogPiece || !strings.HasSuffix(piece, "é") || len(piece)%2 != 0 {
		t.Fatalf("piece of %d bytes cuts a character", len(piece))
	}
}

// A job that is canceled while a container runs: the next heartbeat finds the lease gone and the container is stopped,
// not left to run to its own time limit.
func TestWorkerStopsARunningContainerWhenTheLeaseIsGone(t *testing.T) {
	s := newStand(t)

	s.repo.write("a.txt", "one\n")
	s.repo.commit("one")
	git(t, s.repo.dir, "tag", "v1")

	id := s.enqueue(t, "v1", 0)
	stopped := make(chan error, 1)

	s.host.replace = func(ctx context.Context, spec Spec) (int, error, bool) {
		if !strings.Contains(spec.Name, "-resolve-") {
			return 0, nil, false
		}

		if err := s.svc.Cancel(context.Background(), id); err != nil {
			t.Error(err)
		}

		select {
		case <-ctx.Done():
			stopped <- ctx.Err()
		case <-time.After(5 * time.Second):
			stopped <- errors.New("the container was left running")
		}

		return 0, ctx.Err(), true
	}

	s.runOne(t)

	if err := <-stopped; !errors.Is(err, context.Canceled) {
		t.Fatalf("the container: %v", err)
	}

	if job := s.job(t, id); job.ErrorCode != jobs.CodeCanceled {
		t.Fatalf("job = %+v", job)
	}
}

func TestOutcomeOfAnErrorOfTheBuilderIsOnlyTheCode(t *testing.T) {
	w := &Worker{opts: WorkerOptions{Logger: newTestLogger()}}

	meta, ok := w.outcome(nil, errors.New("podman said /srv/secret/path"))

	if ok || meta.Code != string(jobs.CodeBuilderError) || meta.OK {
		t.Fatalf("meta = %+v ok = %v", meta, ok)
	}
}

// A full piece of log made of characters that JSON usually escapes still goes through the progress call's body cap.
func TestAFullPieceOfLogWithMarkupCharactersFitsTheProgressCall(t *testing.T) {
	raw, err := encodeJSON(jobs.ProgressRequest{Log: strings.Repeat("<", maxLogPiece)})
	if err != nil {
		t.Fatal(err)
	}

	if len(raw) > 32<<10 || strings.Contains(string(raw), "\\u003c") {
		t.Fatalf("%d bytes for %d characters", len(raw), maxLogPiece)
	}
}
