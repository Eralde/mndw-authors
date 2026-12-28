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

const maxLogPiece = 24 << 10

// WorkerOptions configures the loop that takes jobs.
type WorkerOptions struct {
	Client  *Client
	Builder *Builder
	Logger  *slog.Logger
	// Poll is how long the worker waits when no job waits.
	Poll time.Duration
	// HeartbeatEvery is the time between heartbeats of a running job; zero takes a third of the lease.
	HeartbeatEvery time.Duration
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

	mu  sync.Mutex
	log []byte
}

func (s *session) Log(text string) {
	s.mu.Lock()

	defer s.mu.Unlock()

	if len(s.log) < 4*maxLogPiece {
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
	req.Log = s.piece()

	err := s.client.Progress(ctx, s.id, s.lease, req)
	if errors.Is(err, ErrLeaseLost) {
		s.cancel(ErrLeaseLost)
	}

	return err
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

// heartbeat sends the log and keeps the lease until ctx ends. A lease that is gone cancels the job.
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

	s := &session{client: w.opts.Client, id: taken.Job.ID, lease: taken.Lease, cancel: cancel}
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

	// The log that is still buffered goes with the end of the stage, before the result.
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
	}

	if sendErr := w.opts.Client.SendResult(jobCtx, taken.Job.ID, taken.Lease, res); sendErr != nil && !errors.Is(sendErr, ErrLeaseLost) {
		log.Error("the result could not be sent", "err", sendErr)
	}

	cancel(nil)

	<-beat
}

// flush sends what is left of the log.
func (s *session) flush(ctx context.Context) {
	for range 8 {
		s.mu.Lock()

		empty := len(s.log) == 0

		s.mu.Unlock()

		if empty || s.send(ctx, jobs.ProgressRequest{}) != nil {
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
		meta := jobs.ResultMeta{OK: true, Commit: out.Commit}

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
