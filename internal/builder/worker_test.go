package builder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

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
	clock  *clock.Fake
}

// newStand joins the real service and its socket API, the client, the worker and the builder; only the container is
// the host's own git and sh.
func newStand(t *testing.T) *stand {
	t.Helper()

	return newStandWithLog(t, 4096)
}

// newStandWithLog is a stand whose service keeps a log up to logBytes.
func newStandWithLog(t *testing.T, logBytes int64) *stand {
	t.Helper()

	return newStandWith(t, standOptions{logBytes: logBytes})
}

// standOptions changes what a stand has by default; a zero field keeps the default.
type standOptions struct {
	logBytes int64
	leaseTTL time.Duration
	// wrap puts a handler in front of the API; it gets the service's clock.
	wrap            func(http.Handler, *clock.Fake) http.Handler
	progressTimeout time.Duration
}

func newStandWith(t *testing.T, o standOptions) *stand {
	t.Helper()

	if o.logBytes == 0 {
		o.logBytes = 4096
	}

	repo := newRepo(t)

	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "authors.db"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	fake := clock.NewFake(time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC))

	svc, err := jobs.New(jobs.Options{
		Store:      db,
		Clock:      fake,
		LeaseTTL:   o.leaseTTL,
		Logger:     logger,
		Dir:        filepath.Join(t.TempDir(), "jobs"),
		AllowLocal: true,
		Limits: jobs.Limits{
			Snapshot:   snapshot.Limits{MaxEntries: 100, MaxBytes: 64 << 10},
			PatchBytes: 4096,
			LockBytes:  4096,
			LogBytes:   o.logBytes,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	api, err := jobs.NewAPI(svc, workerToken, logger)
	if err != nil {
		t.Fatal(err)
	}

	handler := api.Handler()

	if o.wrap != nil {
		handler = o.wrap(handler, fake)
	}

	srv := httptest.NewServer(handler)

	t.Cleanup(srv.Close)

	host, b := newHost(t)
	client := &Client{http: srv.Client(), token: workerToken, base: srv.URL}

	worker, err := NewWorker(WorkerOptions{
		Client:          client,
		Builder:         b,
		Logger:          logger,
		HeartbeatEvery:  20 * time.Millisecond,
		ProgressTimeout: o.progressTimeout,
	})
	if err != nil {
		t.Fatal(err)
	}

	return &stand{svc: svc, client: client, host: host, worker: worker, repo: repo, clock: fake}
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

	s.host.path = fakePnpmWithCLI(t, fakeCLI)

	writePlugin(s.repo, ".", backendPackage)
	s.repo.write("a.txt", "one\n")

	commit1 := s.repo.commit("one")

	git(t, s.repo.dir, "tag", "v1")

	first := s.enqueue(t, "v1", 0)

	s.runOne(t)

	job := s.job(t, first)

	if job.State != jobs.StateSucceeded || job.Commit != commit1 || job.Diffed || job.SnapshotSize == 0 {
		t.Fatalf("first job = %+v", job)
	}

	// The archives are the service's: a name, a version and one stored file for each target, byte for byte.
	archives, err := s.svc.Archives(context.Background(), first)
	if err != nil || len(archives) != 3 || job.PluginName != "ping-widget" || job.PluginVersion != "1.1.2" {
		t.Fatalf("archives %+v job %+v: %v", archives, job, err)
	}

	for _, archive := range archives {
		file, openErr := s.svc.Open(context.Background(), first, jobs.ArchiveFile(archive.Target))

		if openErr != nil {
			t.Fatal(openErr)
		}

		text, _ := io.ReadAll(file)

		_ = file.Close()

		sum := sha256.Sum256(text)

		if string(text) != "archive ping-widget "+archive.Target || archive.SHA256 != hex.EncodeToString(sum[:]) || archive.Size != int64(len(text)) {
			t.Errorf("archive %+v holds %q", archive, text)
		}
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

// The log of a failed build ends with the reason it failed, however much the build printed before, and the lines of an
// earlier stage are still in the stored file. It goes through the real client, the heartbeat and the service.
func TestTheStoredLogOfALongBuildKeepsTheEarlierStageAndTheReason(t *testing.T) {
	for _, kib := range []int{200, 2048} {
		t.Run(fmt.Sprintf("%d KiB", kib), func(t *testing.T) {
			s := newStandWithLog(t, 256<<10)

			s.host.path = fakePnpmWithCLI(t, "#!/bin/sh\nyes 'a line of build noise' | head -c "+strconv.Itoa(kib<<10)+" >&2\n"+
				"echo 'THE REASON IT FAILED' >&2\nexit 1\n")

			writePlugin(s.repo, ".", plainPackage)
			s.repo.commit("one")
			git(t, s.repo.dir, "tag", "v1")

			id := s.enqueue(t, "v1", 0)

			s.host.replace = func(_ context.Context, spec Spec) (int, error, bool) {
				if stageName(spec) == "resolve" {
					_, _ = io.WriteString(spec.Stderr, "A LINE OF THE FIRST STAGE\n")
				}

				return 0, nil, false
			}

			s.runOne(t)

			if job := s.job(t, id); job.ErrorCode != jobs.CodeBuildFailed {
				t.Fatalf("job = %+v", job)
			}

			file, err := s.svc.Open(context.Background(), id, jobs.FileLog)
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _ = file.Close() }()

			log, _ := io.ReadAll(file)
			text := string(log)

			if !strings.HasPrefix(text, "A LINE OF THE FIRST STAGE\n") || !strings.HasSuffix(text, "THE REASON IT FAILED\n") ||
				!strings.Contains(text, "bytes of this stage's log are missing here]") || len(log) > 256<<10 {
				t.Fatalf("the log of %d bytes: start %q, end %q", len(log), text[:min(80, len(text))], text[max(0, len(text)-80):])
			}
		})
	}
}

// The parts of a result go in the service's fixed order, whatever order the author's stream put the archives in.
func TestResultPartsOfTheArchivesGoInTheFixedOrder(t *testing.T) {
	dir := t.TempDir()
	res := Result{}
	res.EntryPath = filepath.Join(dir, "entry.json")

	if err := os.WriteFile(res.EntryPath, []byte(`{"version":"1.0.0"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, target := range []string{"mipsel", "aarch64", "mips"} {
		path := filepath.Join(dir, target)

		if err := os.WriteFile(path, []byte(target), 0o600); err != nil {
			t.Fatal(err)
		}

		res.Archives = append(res.Archives, Archive{Target: target, Path: path})
	}

	var body bytes.Buffer

	form := multipart.NewWriter(&body)

	if err := writeResult(form, res); err != nil {
		t.Fatal(err)
	}

	reader := multipart.NewReader(&body, form.Boundary())
	names := []string{}

	for {
		part, err := reader.NextPart()
		if err != nil {
			break
		}

		names = append(names, part.FormName())
	}

	if want := []string{"meta", "archive-aarch64", "archive-mips", "archive-mipsel", "entry"}; !slices.Equal(names, want) {
		t.Fatalf("parts: %v, want %v", names, want)
	}
}

// The upload of the result can take longer than the lease. The service's clock is moved by the test: while the result
// is being received, the clock goes half a lease ahead six times, so the upload takes three leases. The job is done all
// the same, because the heartbeat goes on until the result is sent. The clock moves only after a heartbeat that began
// after the last move has been answered, so a slow machine cannot end the lease between two of them.
func TestASlowUploadOfTheResultKeepsTheLease(t *testing.T) {
	// moved is the service's time after the last move of the clock. A heartbeat that began at or after it was handled
	// after that move, and the lease it renewed is counted from there.
	var moved, fresh atomic.Int64

	s := newStandWith(t, standOptions{
		leaseTTL: time.Second,
		wrap: func(next http.Handler, fake *clock.Fake) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/progress") {
					began := fake.Now().UnixNano()

					next.ServeHTTP(w, r)

					if began >= moved.Load() {
						fresh.Add(1)
					}

					return
				}

				if strings.HasSuffix(r.URL.Path, "/result") {
					for range 6 {
						seen := fresh.Load()

						for deadline := time.Now().Add(3 * time.Second); fresh.Load() == seen; time.Sleep(5 * time.Millisecond) {
							if time.Now().After(deadline) {
								t.Error("no heartbeat while the result is sent")

								return
							}
						}

						moved.Store(fake.Now().Add(500 * time.Millisecond).UnixNano())
						fake.Advance(500 * time.Millisecond)
					}
				}

				next.ServeHTTP(w, r)
			})
		},
	})

	s.host.path = fakePnpmWithCLI(t, fakeCLI)

	writePlugin(s.repo, ".", backendPackage)
	s.repo.commit("one")
	git(t, s.repo.dir, "tag", "v1")

	id := s.enqueue(t, "v1", 0)

	s.runOne(t)

	if job := s.job(t, id); job.State != jobs.StateSucceeded {
		t.Fatalf("job = %+v", job)
	}
}

// A piece of the log whose call failed goes back and is sent with the next call, once and in order; a call that hangs
// is ended at its time limit.
func TestAPieceOfTheLogWhoseCallFailedIsSentWithTheNextOne(t *testing.T) {
	var (
		mu       sync.Mutex
		received []string
		calls    int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jobs.ProgressRequest

		_ = json.NewDecoder(r.Body).Decode(&req)

		mu.Lock()

		calls++

		n := calls

		if n != 1 && n != 2 {
			received = append(received, req.Log)
		}

		mu.Unlock()

		switch n {
		case 1:
			http.Error(w, "broken", http.StatusInternalServerError)
		case 2:
			<-r.Context().Done()
		}
	}))

	t.Cleanup(srv.Close)

	s := &session{
		client:  &Client{http: srv.Client(), token: workerToken, base: srv.URL},
		id:      1,
		lease:   "lease",
		cancel:  func(error) {},
		timeout: 100 * time.Millisecond,
	}

	s.Log("the only line é\n")

	if err := s.send(context.Background(), jobs.ProgressRequest{}); err == nil {
		t.Fatal("a call answered with 500 is not an error")
	}

	s.Log("the second line\n")

	if err := s.send(context.Background(), jobs.ProgressRequest{}); err == nil {
		t.Fatal("a call that hangs is not an error")
	}

	s.Log("the third line\n")

	if err := s.send(context.Background(), jobs.ProgressRequest{}); err != nil {
		t.Fatal(err)
	}

	if err := s.send(context.Background(), jobs.ProgressRequest{}); err != nil {
		t.Fatal(err)
	}

	mu.Lock()

	defer mu.Unlock()

	if want := []string{"the only line é\nthe second line\nthe third line\n", ""}; !slices.Equal(received, want) {
		t.Fatalf("the service got %q, want %q", received, want)
	}
}

// A piece that goes back does not make the buffer larger than its cap, and is cut between characters.
func TestAPieceThatGoesBackStaysWithinTheBuffersCap(t *testing.T) {
	s := &session{}

	s.log = []byte(strings.Repeat("é", maxLogBuffer/2))

	s.putBack("é" + strings.Repeat("a", 10))

	if len(s.log) > maxLogBuffer || !utf8.Valid(s.log) || !strings.HasPrefix(string(s.log), "éaaaaaaaaaa") {
		t.Fatalf("the buffer is %d bytes, valid %v", len(s.log), utf8.Valid(s.log))
	}
}
