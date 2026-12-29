package jobs

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/clock"
	"github.com/eralde/mndw-authors/internal/snapshot"
	"github.com/eralde/mndw-authors/internal/store"
)

const (
	testURL    = "https://git.example.org/team/ping"
	testCommit = "0123456789abcdef0123456789abcdef01234567"
)

type env struct {
	svc   *Service
	clock *clock.Fake
	db    *store.Store
	dir   string
}

type envOption func(*Options)

func newEnv(t *testing.T, options ...envOption) *env {
	t.Helper()

	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "authors.db"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })

	fake := clock.NewFake(time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC))
	dir := filepath.Join(t.TempDir(), "jobs")
	opts := Options{
		Store:    db,
		Clock:    fake,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Dir:      dir,
		LeaseTTL: time.Minute,
		MaxRun:   10 * time.Minute,
		Limits: Limits{
			Snapshot:   snapshot.Limits{MaxEntries: 50, MaxBytes: 4096},
			PatchBytes: 1024,
			LockBytes:  2048,
			LogBytes:   200,
		},
	}

	for _, option := range options {
		option(&opts)
	}

	svc, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}

	return &env{svc: svc, clock: fake, db: db, dir: dir}
}

func (e *env) enqueue(t *testing.T) int64 {
	t.Helper()

	id, err := e.svc.Enqueue(context.Background(), Request{SourceURL: testURL, Tag: "v1.0.0", Folder: "plugins/ping"})
	if err != nil {
		t.Fatal(err)
	}

	return id
}

func (e *env) take(t *testing.T) *Lease {
	t.Helper()

	lease, err := e.svc.Take(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if lease == nil {
		t.Fatal("a job was expected")
	}

	return lease
}

func (e *env) state(t *testing.T, id int64) Job {
	t.Helper()

	job, err := e.svc.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}

	return job
}

// upload writes a file into the upload folder the way the socket handler does.
func (e *env) upload(t *testing.T, content string) *Upload {
	t.Helper()

	f, err := e.svc.tempFile()
	if err != nil {
		t.Fatal(err)
	}

	if _, err = f.WriteString(content); err != nil {
		t.Fatal(err)
	}

	if err = f.Close(); err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256([]byte(content))

	return &Upload{TempPath: f.Name(), Size: int64(len(content)), SHA256: hex.EncodeToString(sum[:])}
}

func success(e *env, t *testing.T) Result {
	t.Helper()

	return Result{
		OK:            true,
		Commit:        testCommit,
		Snapshot:      e.upload(t, "snapshot bytes"),
		Entry:         e.upload(t, `{"version":"1.0.0"}`),
		Archives:      []ArchiveUpload{{Upload: e.upload(t, "archive bytes")}},
		PluginName:    "ping-widget",
		PluginVersion: "1.0.0",
	}
}

func TestEnqueueRefusesWhatABuildMayNotTake(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.MaxQueued = 2 })
	ctx := context.Background()

	for _, refused := range []struct {
		why string
		req Request
		err error
	}{
		{"an http address", Request{SourceURL: "http://git.example.org/a", Tag: "v1"}, ErrSourceInvalid},
		{"a file address without development mode", Request{SourceURL: "file:///srv/repo", Tag: "v1"}, ErrSourceInvalid},
		{"a tag that reads as an option", Request{SourceURL: testURL, Tag: "--upload-pack=x"}, ErrTagInvalid},
		{"a folder that leaves the sources", Request{SourceURL: testURL, Tag: "v1", Folder: "../x"}, ErrFolderInvalid},
		{"a previous job that does not exist", Request{SourceURL: testURL, Tag: "v1", PreviousJobID: 99}, ErrNoPrevious},
	} {
		if _, err := e.svc.Enqueue(ctx, refused.req); !errors.Is(err, refused.err) {
			t.Errorf("%s: want %v, got %v", refused.why, refused.err, err)
		}
	}

	e.enqueue(t)
	e.enqueue(t)

	if _, err := e.svc.Enqueue(ctx, Request{SourceURL: testURL, Tag: "v1"}); !errors.Is(err, ErrQueueFull) {
		t.Errorf("a full queue must refuse: %v", err)
	}
}

func TestOnlyDevelopmentTakesFileSources(t *testing.T) {
	dev := newEnv(t, func(o *Options) { o.AllowLocal = true })

	if _, err := dev.svc.Enqueue(context.Background(), Request{SourceURL: "file:///srv/repo", Tag: "v1"}); err != nil {
		t.Fatalf("development mode takes a file source: %v", err)
	}
}

func TestTwoWorkersNeverHoldOneJob(t *testing.T) {
	e := newEnv(t)

	for range 6 {
		e.enqueue(t)
	}

	var (
		mu    sync.Mutex
		taken = map[int64]int{}
		wg    sync.WaitGroup
	)

	for range 12 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			lease, err := e.svc.Take(context.Background())
			if err != nil || lease == nil {
				return
			}

			mu.Lock()

			taken[lease.Spec.ID]++

			mu.Unlock()
		}()
	}

	wg.Wait()

	if len(taken) != 6 {
		t.Fatalf("every job must be taken once: %v", taken)
	}

	for id, n := range taken {
		if n != 1 {
			t.Errorf("job %d was taken %d times", id, n)
		}
	}
}

func TestALostLeasePutsTheJobBackOnceThenFailsIt(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(t)

	first := e.take(t)

	e.clock.Advance(2 * time.Minute)

	if job := e.state(t, id); job.State != StateQueued || job.Attempts != 1 {
		t.Fatalf("the first lost lease puts the job back: %+v", job)
	}

	second := e.take(t)

	if second.Token == first.Token {
		t.Fatal("a new lease must be a new token")
	}

	e.clock.Advance(2 * time.Minute)

	job := e.state(t, id)

	if job.State != StateFailed || job.ErrorCode != CodeBuilderLost || job.FinishedAt == nil {
		t.Fatalf("the second lost lease fails the job with builder lost: %+v", job)
	}

	if lease, err := e.svc.Take(context.Background()); err != nil || lease != nil {
		t.Fatalf("a failed job is not taken again: %v %v", lease, err)
	}
}

func TestALateAnswerOfAWorkerThatLostItsLeaseChangesNothing(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.enqueue(t)
	old := e.take(t)

	e.clock.Advance(2 * time.Minute)

	if err := e.svc.Heartbeat(ctx, id, old.Token, Progress{Stage: StageFetching, Log: "late"}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("a heartbeat after the expiry must be refused: %v", err)
	}

	renewed := e.take(t)

	if err := e.svc.Finish(ctx, id, old.Token, success(e, t)); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("a result with the old lease must be refused: %v", err)
	}

	job := e.state(t, id)

	if job.State != StateRunning || job.SnapshotSHA256 != "" || job.LogSize != 0 {
		t.Fatalf("the late answers must change nothing: %+v", job)
	}

	if err := e.svc.Heartbeat(ctx, id, renewed.Token, Progress{Stage: StageFetching}); err != nil {
		t.Fatalf("the new holder is not disturbed: %v", err)
	}
}

func TestAWrongLeaseTokenHoldsNothing(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(t)

	e.take(t)

	if err := e.svc.Heartbeat(context.Background(), id, strings.Repeat("0", 64), Progress{}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("another token must not hold the lease: %v", err)
	}
}

// The lease is checked against the clock where it is used, not only when the queue looks for lost leases: a lease that
// ran out a moment ago is gone even if nothing has put the job back yet.
func TestAnExpiredLeaseHoldsNothingEvenBeforeTheQueueNoticesIt(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(t)
	lease := e.take(t)

	e.clock.Advance(2 * time.Minute)

	err := e.svc.inTx(context.Background(), "test", func(tx *sql.Tx) error {
		_, holdErr := e.svc.holdLease(context.Background(), tx, id, lease.Token)

		return holdErr
	})
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("an expired lease must hold nothing: %v", err)
	}
}

func TestAHeartbeatExtendsTheLeaseButNotPastTheLongestRun(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.enqueue(t)
	lease := e.take(t)

	for range 4 {
		e.clock.Advance(40 * time.Second)

		if err := e.svc.Heartbeat(ctx, id, lease.Token, Progress{}); err != nil {
			t.Fatalf("a heartbeat in time keeps the lease: %v", err)
		}
	}

	// 160 s have passed with a 60 s lease: only the heartbeats held it. The longest run is 10 minutes.
	for range 20 {
		e.clock.Advance(40 * time.Second)

		if err := e.svc.Heartbeat(ctx, id, lease.Token, Progress{}); err != nil {
			if !errors.Is(err, ErrLeaseLost) {
				t.Fatal(err)
			}

			return
		}
	}

	t.Fatal("an attempt must not run past the longest run, whatever it sends")
}

func TestTheCommitIsRecordedOnceAndNeverChanges(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.enqueue(t)
	lease := e.take(t)

	if err := e.svc.Heartbeat(ctx, id, lease.Token, Progress{Stage: StageResolving, Commit: testCommit}); err != nil {
		t.Fatal(err)
	}

	other := strings.Repeat("a", 40)

	if err := e.svc.Heartbeat(ctx, id, lease.Token, Progress{Commit: other}); !errors.Is(err, ErrCommitChanged) {
		t.Fatalf("a second commit must be refused: %v", err)
	}

	if err := e.svc.Heartbeat(ctx, id, lease.Token, Progress{Commit: "ABC"}); !errors.Is(err, ErrBadResult) {
		t.Fatalf("a commit must be 40 lower-case hex digits: %v", err)
	}

	res := success(e, t)

	res.Commit = other

	if err := e.svc.Finish(ctx, id, lease.Token, res); !errors.Is(err, ErrCommitChanged) {
		t.Fatalf("a result with another commit must be refused: %v", err)
	}

	if job := e.state(t, id); job.Commit != testCommit {
		t.Fatalf("the recorded commit must stay: %q", job.Commit)
	}
}

func TestANewAttemptForgetsTheCommitAndTheLog(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.enqueue(t)
	first := e.take(t)

	if err := e.svc.Heartbeat(ctx, id, first.Token, Progress{Commit: testCommit, Log: "first attempt\n"}); err != nil {
		t.Fatal(err)
	}

	e.clock.Advance(2 * time.Minute)

	second := e.take(t)

	if job := e.state(t, id); job.Commit != "" || job.LogSize != 0 || job.Stage != "" {
		t.Fatalf("an attempt starts clean: %+v", job)
	}

	if err := e.svc.Heartbeat(ctx, id, second.Token, Progress{Commit: strings.Repeat("b", 40), Log: "second\n"}); err != nil {
		t.Fatalf("the second attempt records its own commit: %v", err)
	}

	f, err := e.svc.Open(ctx, id, FileLog)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	text, _ := io.ReadAll(f)

	if string(text) != "second\n" {
		t.Fatalf("the log of the first attempt must be gone: %q", text)
	}
}

func TestAFinishedJobIsFinal(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.enqueue(t)
	lease := e.take(t)

	if err := e.svc.Finish(ctx, id, lease.Token, success(e, t)); err != nil {
		t.Fatal(err)
	}

	job := e.state(t, id)

	if job.State != StateSucceeded || job.Commit != testCommit || job.SnapshotSize != int64(len("snapshot bytes")) || job.Stage != "" {
		t.Fatalf("a successful job: %+v", job)
	}

	if err := e.svc.Finish(ctx, id, lease.Token, Result{Code: CodeBuilderError}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("a result for a final job must be refused: %v", err)
	}

	if err := e.svc.Heartbeat(ctx, id, lease.Token, Progress{}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("a heartbeat for a final job must be refused: %v", err)
	}

	if err := e.svc.Cancel(ctx, id); !errors.Is(err, ErrFinished) {
		t.Fatalf("a final job cannot be canceled: %v", err)
	}

	if after := e.state(t, id); after.State != StateSucceeded || after.ErrorCode != CodeNone {
		t.Fatalf("a final job must not change: %+v", after)
	}

	if f, err := e.svc.Open(ctx, id, FileSnapshot); err != nil {
		t.Fatalf("the snapshot is stored: %v", err)
	} else {
		_ = f.Close()
	}
}

func TestAFailedResultKeepsItsCodeAndRefusesFiles(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.enqueue(t)
	lease := e.take(t)

	for _, bad := range []Result{
		{Code: "no-such-code"},
		{Code: ""},
		{Code: CodeTagNotFound, Snapshot: e.upload(t, "x")},
		{Code: CodeBuildFailed, Archives: []ArchiveUpload{{Upload: e.upload(t, "x")}}},
		{Code: CodeBuildFailed, PluginName: "ping-widget"},
	} {
		if err := e.svc.Finish(ctx, id, lease.Token, bad); !errors.Is(err, ErrBadResult) {
			t.Errorf("a failed result with code %q must be refused: %v", bad.Code, err)
		}
	}

	if err := e.svc.Finish(ctx, id, lease.Token, Result{Code: CodeTagNotFound}); err != nil {
		t.Fatal(err)
	}

	if job := e.state(t, id); job.State != StateFailed || job.ErrorCode != CodeTagNotFound {
		t.Fatalf("the code of the failure is kept: %+v", job)
	}
}

func TestASuccessfulResultMustBeComplete(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.enqueue(t)
	lease := e.take(t)

	good := success(e, t)

	for _, bad := range []struct {
		why    string
		mutate func(r *Result)
	}{
		{"no snapshot", func(r *Result) { r.Snapshot = nil }},
		{"no commit", func(r *Result) { r.Commit = "" }},
		{"a code on a success", func(r *Result) { r.Code = CodeTagMoved }},
		{"a patch without a previous job", func(r *Result) { r.Diffed = true }},
		{"a digest that is not a digest", func(r *Result) { r.Snapshot.SHA256 = "abc" }},
		{"no archive", func(r *Result) { r.Archives = nil }},
		{"an archive with no bytes", func(r *Result) { r.Archives[0].Upload.Size = 0 }},
		{"an archive over the cap", func(r *Result) { r.Archives[0].Upload.Size = MaxArchiveBytes + 1 }},
		{"an archive digest that is not a digest", func(r *Result) { r.Archives[0].Upload.SHA256 = "abc" }},
		{"an archive with no file", func(r *Result) { r.Archives[0].Upload = nil }},
		{"an archive of a target nobody builds", func(r *Result) { r.Archives[0].Target = "armv7" }},
		{"only one of the three targets", func(r *Result) { r.Archives[0].Target = "mips" }},
		{"the same target twice", func(r *Result) { r.Archives = append(r.Archives, r.Archives[0]) }},
		{"a name with a capital", func(r *Result) { r.PluginName = "Ping" }},
		{"a name that leaves its folder", func(r *Result) { r.PluginName = "../ping" }},
		{"a name over its length", func(r *Result) { r.PluginName = strings.Repeat("a", 65) }},
		{"no version", func(r *Result) { r.PluginVersion = "" }},
		{"a version with a space", func(r *Result) { r.PluginVersion = "1 0" }},
	} {
		res := good
		snap := *good.Snapshot
		archive := *good.Archives[0].Upload

		res.Snapshot = &snap
		res.Archives = []ArchiveUpload{{Upload: &archive}}

		bad.mutate(&res)

		if err := e.svc.Finish(ctx, id, lease.Token, res); !errors.Is(err, ErrBadResult) {
			t.Errorf("%s must be refused: %v", bad.why, err)
		}
	}

	if job := e.state(t, id); job.State != StateRunning {
		t.Fatalf("a refused result leaves the job running: %+v", job)
	}
}

func TestKeepCheckedArchivesKeepsTheBytesThatPassedValidation(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.enqueue(t)
	lease := e.take(t)

	if err := e.svc.Finish(ctx, id, lease.Token, success(e, t)); err != nil {
		t.Fatal(err)
	}

	checked := []byte("the exact bytes read for checking")

	if err := os.WriteFile(filepath.Join(e.dir, "1", string(ArchiveFile(""))), []byte("changed after checking"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := e.svc.KeepCheckedArchives(ctx, id, []CheckedArchive{{Bytes: checked}}); err != nil {
		t.Fatal(err)
	}

	f, err := e.svc.Open(ctx, id, ArchiveFile(""))
	if err != nil {
		t.Fatal(err)
	}

	kept, err := io.ReadAll(f)
	_ = f.Close()

	if err != nil || string(kept) != string(checked) {
		t.Fatalf("the retained archive is the checked data: %q, %v", kept, err)
	}

	sum := sha256.Sum256(checked)
	archives, err := e.svc.Archives(ctx, id)
	if err != nil || len(archives) != 1 || archives[0].Size != int64(len(checked)) ||
		archives[0].SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("the retained archive metadata comes from the checked bytes: %+v, %v", archives, err)
	}
}

func TestADifferenceIsRequiredWhenThereIsAPreviousSnapshot(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	first := e.enqueue(t)
	lease := e.take(t)

	if err := e.svc.Finish(ctx, first, lease.Token, success(e, t)); err != nil {
		t.Fatal(err)
	}

	id, err := e.svc.Enqueue(ctx, Request{SourceURL: testURL, Tag: "v1.1.0", PreviousJobID: first})
	if err != nil {
		t.Fatal(err)
	}

	lease = e.take(t)

	if lease.Spec.Previous == nil || lease.Spec.Previous.SHA256 == "" {
		t.Fatalf("the builder is told which snapshot to diff against: %+v", lease.Spec)
	}

	res := success(e, t)

	if err = e.svc.Finish(ctx, id, lease.Token, res); !errors.Is(err, ErrBadResult) {
		t.Fatalf("a result without a difference must be refused when there is a previous snapshot: %v", err)
	}

	res = success(e, t)
	res.Diffed = true
	res.Patch = e.upload(t, "")
	res.Locks = e.upload(t, "")

	if err = e.svc.Finish(ctx, id, lease.Token, res); err != nil {
		t.Fatalf("an empty difference is a difference: %v", err)
	}

	if job := e.state(t, id); !job.Diffed || job.PatchSize != 0 || job.PatchTruncated {
		t.Fatalf("no change is recorded as diffed with nothing in it: %+v", job)
	}
}

func TestACappedDifferenceIsMarkedAndNeverLooksLikeNoChange(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	first := e.enqueue(t)
	lease := e.take(t)

	if err := e.svc.Finish(ctx, first, lease.Token, success(e, t)); err != nil {
		t.Fatal(err)
	}

	id, err := e.svc.Enqueue(ctx, Request{SourceURL: testURL, Tag: "v1.1.0", PreviousJobID: first})
	if err != nil {
		t.Fatal(err)
	}

	lease = e.take(t)

	res := success(e, t)
	res.Diffed = true
	res.PatchTruncated = true
	res.Patch = e.upload(t, strings.Repeat("x", 1024))
	res.Locks = e.upload(t, "")

	if err = e.svc.Finish(ctx, id, lease.Token, res); err != nil {
		t.Fatal(err)
	}

	if job := e.state(t, id); !job.PatchTruncated || job.PatchSize != 1024 {
		t.Fatalf("the cap is visible: %+v", job)
	}

	over := success(e, t)

	over.Diffed = true
	over.Patch = e.upload(t, strings.Repeat("x", 1025))
	over.Locks = e.upload(t, "")

	other, _ := e.svc.Enqueue(ctx, Request{SourceURL: testURL, Tag: "v1.2.0", PreviousJobID: first})
	lease = e.take(t)

	if err = e.svc.Finish(ctx, other, lease.Token, over); !errors.Is(err, ErrBadResult) {
		t.Fatalf("a patch over its cap must be refused: %v", err)
	}
}

func TestAPreviousJobMustHaveASnapshot(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	first := e.enqueue(t)
	lease := e.take(t)

	if err := e.svc.Finish(ctx, first, lease.Token, Result{Code: CodeTagNotFound}); err != nil {
		t.Fatal(err)
	}

	if _, err := e.svc.Enqueue(ctx, Request{SourceURL: testURL, Tag: "v2", PreviousJobID: first}); !errors.Is(err, ErrNoPrevious) {
		t.Fatalf("a failed job has no snapshot to diff against: %v", err)
	}
}

func TestTheLogIsCleanedAndCapped(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.enqueue(t)
	lease := e.take(t)

	if err := e.svc.Heartbeat(ctx, id, lease.Token, Progress{Log: "ok\x1b[31mred\x1b[0m\rbad\xff\u202e done\n"}); err != nil {
		t.Fatal(err)
	}

	read := func() string {
		f, err := e.svc.Open(ctx, id, FileLog)
		if err != nil {
			t.Fatal(err)
		}

		defer func() { _ = f.Close() }()

		text, _ := io.ReadAll(f)

		return string(text)
	}

	want := "ok\u241b[31mred\u241b[0m\u240dbad\ufffd\ufffd done\n"

	if got := read(); got != want {
		t.Fatalf("terminal codes, carriage returns, bad bytes and direction marks must not survive: %q", got)
	}

	for i := range 10 {
		if err := e.svc.Heartbeat(ctx, id, lease.Token, Progress{Log: fmt.Sprintf("line %d of text\n", i)}); err != nil {
			t.Fatal(err)
		}
	}

	if err := e.svc.Heartbeat(ctx, id, lease.Token, Progress{Log: strings.Repeat("filler\n", 20) + "why it failed\n"}); err != nil {
		t.Fatal(err)
	}

	job := e.state(t, id)
	got := read()

	if job.LogSize > 200 || !job.LogTruncated || int64(len(got)) != job.LogSize {
		t.Fatalf("the log keeps its cap and says it was cut: size %d truncated %v", job.LogSize, job.LogTruncated)
	}

	// The end of a log is where a failure says why; the start is what goes.
	if !strings.HasPrefix(got, logCutMarker) || !strings.HasSuffix(got, "filler\nwhy it failed\n") || strings.Contains(got, "ok\u241b") {
		t.Fatalf("the log keeps its end behind a line that says the start is missing: %q", got)
	}

	// Another piece after the cut goes on from the end, with the marker once.
	if err := e.svc.Heartbeat(ctx, id, lease.Token, Progress{Log: "last words\n"}); err != nil {
		t.Fatal(err)
	}

	if got = read(); strings.Count(got, logCutMarker) != 1 || !strings.HasSuffix(got, "why it failed\nlast words\n") || int64(len(got)) > 200 {
		t.Fatalf("a log that was cut once goes on from its end: %q", got)
	}
}

func TestACanceledJobStopsAndTheWorkerIsToldByItsNextHeartbeat(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.enqueue(t)
	lease := e.take(t)

	if err := e.svc.Cancel(ctx, id); err != nil {
		t.Fatal(err)
	}

	if err := e.svc.Heartbeat(ctx, id, lease.Token, Progress{}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("a canceled job's worker must be told to stop: %v", err)
	}

	if job := e.state(t, id); job.State != StateFailed || job.ErrorCode != CodeCanceled {
		t.Fatalf("a canceled job: %+v", job)
	}

	if err := e.svc.Cancel(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a missing job: %v", err)
	}
}

func TestFilesNeverTakeANameFromTheCaller(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.enqueue(t)
	lease := e.take(t)

	res := success(e, t)

	if err := e.svc.Finish(ctx, id, lease.Token, res); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(filepath.Join(e.dir, "1"))
	if err != nil || len(entries) != 3 || entries[0].Name() != "archive.zip" || entries[1].Name() != "entry.json" ||
		entries[2].Name() != "snapshot.tar" {
		t.Fatalf("the job folder holds the fixed names only: %v %v", entries, err)
	}

	if _, err = e.svc.Open(ctx, id, File("../../etc/passwd")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a file outside the list must not open: %v", err)
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// A queue made by an operator command (job show, job enqueue) must change nothing on the disk of the server that
// runs: only the server clears uploads, once, at its start.
func TestOnlyTheServerClearsHalfWrittenUploads(t *testing.T) {
	e := newEnv(t)
	temp := filepath.Join(e.dir, tempFolder)

	if _, err := os.Stat(temp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("New must write nothing to the disk: %v", err)
	}

	if err := e.svc.ClearUploads(); err != nil {
		t.Fatal(err)
	}

	running := filepath.Join(temp, "up-running")

	if err := os.WriteFile(running, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Another program makes a queue on the same folder while an upload runs.
	if _, err := New(Options{Store: e.db, Clock: e.clock, Logger: discardLogger(), Dir: e.dir}); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(running); err != nil {
		t.Fatalf("a second queue must not remove a running upload: %v", err)
	}

	if err := e.svc.ClearUploads(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(running); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a half-written upload must be removed at the start of the server: %v", err)
	}
}

// A finish that fails after it moved some files leaves none of them: a job never has files without its row.
func TestAFinishThatFailsLeavesNoFileBehind(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	first := e.enqueue(t)

	if err := e.svc.Finish(ctx, first, e.take(t).Token, success(e, t)); err != nil {
		t.Fatal(err)
	}

	id, err := e.svc.Enqueue(ctx, Request{SourceURL: testURL, Tag: "v1.1.0", PreviousJobID: first})
	if err != nil {
		t.Fatal(err)
	}

	lease := e.take(t)
	res := success(e, t)

	res.Diffed = true
	res.Patch = e.upload(t, "patch")
	res.Locks = &Upload{TempPath: filepath.Join(e.dir, tempFolder, "missing"), Size: 0, SHA256: res.Patch.SHA256}

	if err = e.svc.Finish(ctx, id, lease.Token, res); err == nil {
		t.Fatal("a result whose last file is gone cannot be kept")
	}

	for _, name := range []string{snapshotFile, patchFile, lockFile} {
		if _, statErr := os.Stat(e.svc.path(id, name)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("%s was left behind by a finish that failed: %v", name, statErr)
		}
	}

	if job := e.state(t, id); job.State != StateRunning {
		t.Fatalf("the job is still running: %+v", job)
	}
}

// Files that no "succeeded" row knows (left by a crash between the move and the commit) are never given out.
func TestOpenGivesOnlyWhatASucceededRowKnows(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.enqueue(t)
	lease := e.take(t)

	if err := os.MkdirAll(filepath.Dir(e.svc.path(id, snapshotFile)), 0o700); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{snapshotFile, patchFile, lockFile} {
		if err := os.WriteFile(e.svc.path(id, name), []byte("left by a crash"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := e.svc.Finish(ctx, id, lease.Token, Result{Code: CodeTimeLimit}); err != nil {
		t.Fatal(err)
	}

	for _, file := range []File{FileSnapshot, FilePatch, FileLockDiff} {
		if _, err := e.svc.Open(ctx, id, file); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s of a failed job: %v", file, err)
		}
	}

	// A succeeded job without a difference has no patch, whatever is on the disk.
	second := e.enqueue(t)
	lease = e.take(t)

	if err := e.svc.Finish(ctx, second, lease.Token, success(e, t)); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(e.svc.path(second, patchFile), []byte("stray"), 0o600); err != nil {
		t.Fatal(err)
	}

	if f, err := e.svc.Open(ctx, second, FileSnapshot); err != nil {
		t.Fatalf("the snapshot of a succeeded job: %v", err)
	} else {
		_ = f.Close()
	}

	if _, err := e.svc.Open(ctx, second, FilePatch); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a patch of a job that was not diffed: %v", err)
	}
}

// The queue's own checks run in the caller's transaction, and a rolled-back transaction leaves no job.
func TestEnqueueInLeavesNothingWhenTheCallerRollsBack(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	tx, err := e.db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = e.svc.EnqueueIn(ctx, tx, Request{SourceURL: testURL, Tag: "--bad"}); !errors.Is(err, ErrTagInvalid) {
		t.Fatalf("the tag is checked with the queue's own function: %v", err)
	}

	if _, err = e.svc.EnqueueIn(ctx, tx, Request{SourceURL: testURL, Tag: "v1"}); err != nil {
		t.Fatal(err)
	}

	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	if lease, takeErr := e.svc.Take(ctx); takeErr != nil || lease != nil {
		t.Fatalf("a job of a rolled-back transaction must not exist: %v %v", lease, takeErr)
	}
}

// Deleting a job takes its archives and lets go of a job that named it as its previous snapshot; a running job loses its
// lease with its row.
func TestDeleteInRemovesJobsArchivesAndFolders(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	first := e.enqueue(t)
	lease := e.take(t)

	if err := e.svc.Finish(ctx, first, lease.Token, success(e, t)); err != nil {
		t.Fatal(err)
	}

	second, err := e.svc.Enqueue(ctx, Request{SourceURL: testURL, Tag: "v2", Folder: "plugins/ping", PreviousJobID: first})
	if err != nil {
		t.Fatal(err)
	}

	running := e.take(t)

	tx, err := e.db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	if err = DeleteIn(ctx, tx, []int64{first, second}); err != nil {
		t.Fatal(err)
	}

	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if err = e.svc.Heartbeat(ctx, second, running.Token, Progress{Stage: StageBuilding}); !errors.Is(err, ErrLeaseLost) && !errors.Is(err, ErrNotFound) {
		t.Fatalf("a running job whose row is gone loses its lease: %v", err)
	}

	var rows int

	if err = e.db.DB().QueryRow("SELECT (SELECT COUNT(*) FROM build_jobs) + (SELECT COUNT(*) FROM build_archives)").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("no job and no archive row stays: %d %v", rows, err)
	}

	if err = RemoveFiles(e.dir, []int64{first, second, 99}); err != nil {
		t.Fatal(err)
	}

	for _, id := range []int64{first, second} {
		if _, statErr := os.Stat(filepath.Join(e.dir, strconv.FormatInt(id, 10))); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("the folder of job %d is gone: %v", id, statErr)
		}
	}
}

func TestFailureCodesAreTheThirtyTwoOfTheTable(t *testing.T) {
	codes := FailureCodes()

	if len(codes) != 32 || !slices.IsSorted(codes) || len(slices.Compact(slices.Clone(codes))) != 32 {
		t.Fatalf("got %d codes: %v", len(codes), codes)
	}
}

// A folder that cannot be removed does not stop the others, and the error names it.
func TestRemoveFilesGoesOnAfterAnErrorAndNamesWhatIsLeft(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a folder cannot be made unremovable for root")
	}

	dir := t.TempDir()
	locked := filepath.Join(dir, "1", "inner")

	for _, path := range []string{locked, filepath.Join(dir, "2")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(locked, "log.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	err := RemoveFiles(dir, []int64{1, 2, 3})
	if err == nil || !strings.Contains(err.Error(), "job 1") || strings.Contains(err.Error(), "job 2") || strings.Contains(err.Error(), "job 3") {
		t.Fatalf("the error names the one folder that is left: %v", err)
	}

	if _, statErr := os.Stat(filepath.Join(dir, "2")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("the next folder was removed all the same: %v", statErr)
	}
}
