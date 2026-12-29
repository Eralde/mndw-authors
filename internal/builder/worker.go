package builder

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/eralde/mndw-authors/internal/jobs"
)

const (
	maxLogPiece = 24 << 10
	// maxLogBuffer is what waits to be sent. The stages' own caps (see stageLog) keep a job's whole log far below it, so
	// a stage cannot push another one's lines out; the cap only bounds the memory when calls keep failing.
	maxLogBuffer = 1 << 20
	// maxFlushPieces is the most pieces the end of a job sends before its result.
	maxFlushPieces = maxLogBuffer / maxLogPiece
)

// WorkerOptions configures the loop that takes jobs.
type WorkerOptions struct {
	Client  *Client
	Builder *Builder
	Logger  *slog.Logger
	// Poll is how long the worker waits when no job waits.
	Poll time.Duration
	// HeartbeatEvery is the time between heartbeats of a running job; zero takes a third of the lease.
	HeartbeatEvery time.Duration
	// ProgressTimeout is the time limit of one progress call; zero means 30 seconds.
	ProgressTimeout time.Duration
}

// Worker takes jobs from the service one at a time and runs them.
type Worker struct {
	opts WorkerOptions
}

// NewWorker makes the loop.
func NewWorker(opts WorkerOptions) (*Worker, error) {
	if opts.Client == nil || opts.Builder == nil || opts.Logger == nil {
		return nil, errors.New("builder: a client, a builder and a logger are required")
	}

	if opts.Poll <= 0 {
		opts.Poll = 2 * time.Second
	}

	if opts.ProgressTimeout <= 0 {
		opts.ProgressTimeout = 30 * time.Second
	}

	return &Worker{opts: opts}, nil
}

// Run takes and runs jobs until ctx ends. A failed call to the service is logged and tried again after the poll time.
func (w *Worker) Run(ctx context.Context) {
	for ctx.Err() == nil {
		worked, err := w.RunOnce(ctx)
		if err != nil && ctx.Err() == nil {
			w.opts.Logger.Error("builder: a call to the service failed", "err", err)
		}

		if worked && err == nil {
			continue
		}

		select {
		case <-ctx.Done():
		case <-time.After(w.opts.Poll):
		}
	}
}

// RunOnce takes one job if there is one and runs it. It says whether a job was taken.
func (w *Worker) RunOnce(ctx context.Context) (bool, error) {
	// A container that is still there after its run holds the memory of a job: no job is taken until it is gone.
	if err := w.opts.Builder.Ready(ctx); err != nil {
		if ctx.Err() == nil {
			w.opts.Logger.Error("builder: no job is taken while a container of an earlier job is still there", "err", err)
		}

		return false, nil
	}

	taken, err := w.opts.Client.Take(ctx)
	if err != nil || taken == nil {
		return false, err
	}

	w.runJob(ctx, taken)

	return true, nil
}

// session is one job's link to the service: the heartbeat, the log buffer and the lease.
type session struct {
	client *Client
	id     int64
	lease  string
	cancel context.CancelCauseFunc
	// timeout is the time limit of one progress call.
	timeout time.Duration

	// call is held from the moment a piece of the log is taken to the end of the call that carries it: the final flush
	// waits for a heartbeat that is on its way, and no piece can reach the service after a later one.
	call sync.Mutex

	mu  sync.Mutex
	log []byte
}

func (s *session) Log(text string) {
	s.mu.Lock()

	defer s.mu.Unlock()

	if len(s.log) < maxLogBuffer {
		s.log = append(s.log, text...)
	}
}

// piece takes up to a piece of the buffered log, cut at a character boundary.
func (s *session) piece() string {
	s.mu.Lock()

	defer s.mu.Unlock()

	n := min(len(s.log), maxLogPiece)

	// The log is cleaned text: every character is whole, so only a cut inside one needs care.
	for n > 0 && n < len(s.log) && s.log[n]&0xc0 == 0x80 {
		n--
	}

	text := string(s.log[:n])

	s.log = s.log[n:]

	return text
}

func (s *session) send(ctx context.Context, req jobs.ProgressRequest) error {
	s.call.Lock()

	defer s.call.Unlock()

	return s.sendLocked(ctx, req)
}

// sendLocked makes one progress call with the next piece of the log. A piece whose call failed goes back to the front
// of the buffer, so the next call carries it; a job whose lease is gone has no use for it.
func (s *session) sendLocked(ctx context.Context, req jobs.ProgressRequest) error {
	req.Log = s.piece()

	callCtx, cancel := context.WithTimeout(ctx, s.timeout)

	defer cancel()

	err := s.client.Progress(callCtx, s.id, s.lease, req)

	switch {
	case errors.Is(err, ErrLeaseLost):
		s.cancel(ErrLeaseLost)
	case err != nil:
		s.putBack(req.Log)
	}

	return err
}

// putBack returns a piece to the front of the buffer, within the buffer's cap and at a character boundary.
func (s *session) putBack(piece string) {
	if piece == "" {
		return
	}

	s.mu.Lock()

	defer s.mu.Unlock()

	s.log = append([]byte(piece), s.log...)

	if n := len(s.log); n > maxLogBuffer {
		n = maxLogBuffer

		for n > 0 && s.log[n]&0xc0 == 0x80 {
			n--
		}

		s.log = s.log[:n]
	}
}

func (s *session) Stage(ctx context.Context, stage jobs.Stage) error {
	return s.send(ctx, jobs.ProgressRequest{Stage: string(stage)})
}

func (s *session) Commit(ctx context.Context, commit string) error {
	return s.send(ctx, jobs.ProgressRequest{Commit: commit})
}

func (s *session) Previous(ctx context.Context, dst io.Writer) (int64, string, error) {
	n, sum, err := s.client.Previous(ctx, s.id, s.lease, dst)
	if errors.Is(err, ErrLeaseLost) {
		s.cancel(ErrLeaseLost)
	}

	return n, sum, err
}

// heartbeat sends the log and keeps the lease until ctx ends: it runs until the result is sent, because the upload of
// the result can take longer than the lease. A lease that is gone cancels the job.
func (s *session) heartbeat(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)

	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = s.send(ctx, jobs.ProgressRequest{})
		}
	}
}

func (w *Worker) runJob(ctx context.Context, taken *jobs.TakeResponse) {
	log := w.opts.Logger.With("job", taken.Job.ID)
	jobCtx, cancel := context.WithCancelCause(ctx)

	defer cancel(nil)

	s := &session{client: w.opts.Client, id: taken.Job.ID, lease: taken.Lease, cancel: cancel, timeout: w.opts.ProgressTimeout}
	every := w.opts.HeartbeatEvery

	if every <= 0 {
		every = time.Duration(taken.LeaseSeconds) * time.Second / 3
	}

	if every <= 0 {
		every = 10 * time.Second
	}

	beat := make(chan struct{})

	go func() {
		defer close(beat)

		s.heartbeat(jobCtx, every)
	}()

	spec := specOf(taken)
	out, err := w.opts.Builder.Run(jobCtx, spec, s)

	// The log that is still buffered goes before the result; the heartbeat goes on, and the flush waits for its call.
	s.flush(jobCtx)

	meta, ok := w.outcome(out, err)

	if out != nil {
		defer func() { _ = out.Close() }()
	}

	if jobCtx.Err() != nil {
		<-beat

		log.Warn("the job was stopped", "cause", context.Cause(jobCtx))

		return
	}

	res := Result{Meta: meta}

	if ok {
		res.SnapshotPath = out.SnapshotPath
		res.Diff = out.Diff
		res.Archives = out.Archives
		res.EntryPath = out.EntryPath
	}

	if sendErr := w.opts.Client.SendResult(jobCtx, taken.Job.ID, taken.Lease, res); sendErr != nil && !errors.Is(sendErr, ErrLeaseLost) {
		log.Error("the result could not be sent", "err", sendErr)
	}

	cancel(nil)

	<-beat
}

// flush sends what is left of the log, after the call that is on its way.
func (s *session) flush(ctx context.Context) {
	s.call.Lock()

	defer s.call.Unlock()

	for range maxFlushPieces {
		s.mu.Lock()

		empty := len(s.log) == 0

		s.mu.Unlock()

		if empty || s.sendLocked(ctx, jobs.ProgressRequest{}) != nil {
			return
		}
	}
}

// outcome turns the end of a run into the result's meta part. A failure carries its code; an error of the builder
// itself is "builder error", and nothing of the error's text is sent.
func (w *Worker) outcome(out *Output, err error) (jobs.ResultMeta, bool) {
	var failure *Failure

	switch {
	case err == nil:
		meta := jobs.ResultMeta{OK: true, Commit: out.Commit, Name: out.PluginName, Version: out.PluginVersion}

		if out.Diff != nil {
			meta.Diffed = true
			meta.PatchTruncated = out.Diff.PatchTruncated
			meta.LockTruncated = out.Diff.LocksTruncated
		}

		return meta, true
	case errors.As(err, &failure):
		commit := ""

		if out != nil {
			commit = out.Commit
		}

		return jobs.ResultMeta{Code: string(failure.Code), Commit: commit}, false
	default:
		w.opts.Logger.Error("builder: a job ended with an error of the builder", "err", err)

		return jobs.ResultMeta{Code: string(jobs.CodeBuilderError)}, false
	}
}

func specOf(taken *jobs.TakeResponse) jobs.Spec {
	job := taken.Job
	spec := jobs.Spec{
		ID:        job.ID,
		SourceURL: job.SourceURL,
		Tag:       job.Tag,
		Folder:    job.Folder,
		Limits:    job.Limits.Limits(),
	}

	if job.Previous != nil {
		spec.Previous = &jobs.Blob{Size: job.Previous.Size, SHA256: job.Previous.SHA256}
	}

	return spec
}
