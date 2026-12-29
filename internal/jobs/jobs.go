// Package jobs is the queue of build jobs and the builder's side of the Unix socket (service side). The service puts a
// job in ("fetch this tag of this repository"), the builder takes it with a lease, reports progress, and gives back
// the commit, the source snapshot and the difference to the previous approved snapshot.
//
// The builder is treated as hostile when this package answers it: it may have been taken over. It can fail jobs,
// stall them and send wrong content for the lease it holds, and nothing more: it cannot name a file, read another
// job, change a finished job, or make the service run, extract or render what it sends.
package jobs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/eralde/mndw-authors/internal/clock"
	"github.com/eralde/mndw-authors/internal/snapshot"
	"github.com/eralde/mndw-authors/internal/store"
)

const (
	// maxAttempts is how many times a job may be taken: a lost lease puts it back once, the second loss fails it.
	maxAttempts = 2

	defaultLeaseTTL  = 90 * time.Second
	defaultMaxRun    = 45 * time.Minute
	defaultMaxQueued = 100

	snapshotFile = "snapshot.tar"
	patchFile    = "patch.diff"
	lockFile     = "lockfiles.diff"
	entryFile    = "entry.json"
	logFile      = "log.txt"
	tempFolder   = ".tmp"
)

var (
	ErrNotFound      = errors.New("job not found")
	ErrQueueFull     = errors.New("the build queue is full")
	ErrLeaseLost     = errors.New("the lease is not held: it expired, was replaced or the job is final")
	ErrFinished      = errors.New("the job is already final")
	ErrCommitChanged = errors.New("the commit of a job cannot change")
	ErrBadResult     = errors.New("the result is not valid")
	ErrNoPrevious    = errors.New("the previous job has no snapshot")
)

// State is where a job is in its life. Succeeded and failed are final.
type State string

const (
	StateQueued    State = "queued"
	StateRunning   State = "running"
	StateSucceeded State = "succeeded"
	StateFailed    State = "failed"
)

// Limits caps what the service takes from a builder.
type Limits struct {
	Snapshot snapshot.Limits
	// PatchBytes and LockBytes cap the two difference files; the log is kept up to LogBytes.
	PatchBytes int64
	LockBytes  int64
	LogBytes   int64
}

// DefaultLimits are the caps unless the settings say otherwise.
var DefaultLimits = Limits{
	Snapshot:   snapshot.DefaultLimits,
	PatchBytes: 1 << 20,
	LockBytes:  2 << 20,
	LogBytes:   256 << 10,
}

// Options is what the queue needs.
type Options struct {
	Store  *store.Store
	Clock  clock.Clock
	Logger *slog.Logger
	// Dir holds the files of the jobs, one folder per job number. The queue creates it (mode 0700).
	Dir string
	// AllowLocal accepts file:// sources. Only a development run sets it.
	AllowLocal bool
	Limits     Limits
	// LeaseTTL is how long a lease lives without a heartbeat; MaxRun is the longest an attempt may run, heartbeats or
	// not; MaxQueued refuses new jobs when that many wait.
	LeaseTTL  time.Duration
	MaxRun    time.Duration
	MaxQueued int
}

// Service is the queue.
type Service struct {
	db         *store.Store
	clock      clock.Clock
	log        *slog.Logger
	dir        string
	allowLocal bool
	limits     Limits
	leaseTTL   time.Duration
	maxRun     time.Duration
	maxQueued  int
}

// New builds the queue. It writes nothing to the disk: a command that only reads a job (the operator's "job show") makes
// a Service too, and must not touch the files of the service that runs. The server calls ClearUploads once at its start.
func New(opts Options) (*Service, error) {
	if opts.Store == nil || opts.Clock == nil || opts.Logger == nil || opts.Dir == "" {
		return nil, errors.New("jobs: a store, clock, logger and folder are required")
	}

	s := &Service{
		db:         opts.Store,
		clock:      opts.Clock,
		log:        opts.Logger,
		dir:        opts.Dir,
		allowLocal: opts.AllowLocal,
		limits:     opts.Limits,
		leaseTTL:   opts.LeaseTTL,
		maxRun:     opts.MaxRun,
		maxQueued:  opts.MaxQueued,
	}

	if s.limits == (Limits{}) {
		s.limits = DefaultLimits
	}

	if s.leaseTTL <= 0 {
		s.leaseTTL = defaultLeaseTTL
	}

	if s.maxRun <= 0 {
		s.maxRun = defaultMaxRun
	}

	if s.maxQueued <= 0 {
		s.maxQueued = defaultMaxQueued
	}

	return s, nil
}

// ClearUploads empties the folder of half-written uploads: nothing that was being written when the service stopped is
// of any use. Only the server calls it, once, before it opens the socket; two programs that share the folder (the
// server and an operator command) must never both do it.
func (s *Service) ClearUploads() error {
	temp := filepath.Join(s.dir, tempFolder)

	if err := os.RemoveAll(temp); err != nil {
		return fmt.Errorf("jobs: clear the upload folder: %w", err)
	}

	if err := os.MkdirAll(temp, 0o700); err != nil {
		return fmt.Errorf("jobs: create the upload folder: %w", err)
	}

	return nil
}

// Limits returns the caps in force.
func (s *Service) Limits() Limits {
	return s.limits
}

// LeaseTTL is how long a lease lives without a heartbeat.
func (s *Service) LeaseTTL() time.Duration {
	return s.leaseTTL
}

// Request is a job to run.
type Request struct {
	SourceURL string
	Tag       string
	Folder    string
	// PreviousJobID is the job whose snapshot is the last approved version, or 0. The builder diffs against it.
	PreviousJobID int64
}

// Job is a row.
type Job struct {
	ID             int64
	State          State
	SourceURL      string
	Tag            string
	Folder         string
	PreviousJobID  int64
	CreatedAt      time.Time
	FinishedAt     *time.Time
	Attempts       int
	Stage          Stage
	Commit         string
	ErrorCode      Code
	LogSize        int64
	LogTruncated   bool
	SnapshotSize   int64
	SnapshotSHA256 string
	// Diffed says that a difference to the previous snapshot was made. The patch of a job that was not diffed is not
	// "no change": there is none.
	Diffed         bool
	PatchSize      int64
	PatchTruncated bool
	LockSize       int64
	LockTruncated  bool
	// PluginName and PluginVersion are what the builder read from the manifest in the snapshot, the name the archives
	// carry. They are the builder's word until the check of the archives agrees.
	PluginName    string
	PluginVersion string
}

const jobColumns = `id, state, source_url, tag, folder, COALESCE(previous_job_id, 0), created_at, finished_at, attempts,
	stage, commit_sha, error_code, log_size, log_truncated, snapshot_size, snapshot_sha256, diffed, patch_size,
	patch_truncated, lock_size, lock_truncated, plugin_name, plugin_version`

type scanner interface {
	Scan(dest ...any) error
}

func scanJob(row scanner) (Job, error) {
	var (
		j                                       Job
		state, stage, code                      string
		created                                 int64
		finished                                sql.NullInt64
		logTrunc, diffed, patchTrunc, lockTrunc int64
	)

	err := row.Scan(&j.ID, &state, &j.SourceURL, &j.Tag, &j.Folder, &j.PreviousJobID, &created, &finished, &j.Attempts,
		&stage, &j.Commit, &code, &j.LogSize, &logTrunc, &j.SnapshotSize, &j.SnapshotSHA256, &diffed, &j.PatchSize,
		&patchTrunc, &j.LockSize, &lockTrunc, &j.PluginName, &j.PluginVersion)
	if err != nil {
		return Job{}, err
	}

	j.State = State(state)
	j.Stage = Stage(stage)
	j.ErrorCode = Code(code)
	j.CreatedAt = time.UnixMicro(created).UTC()
	j.LogTruncated = logTrunc == 1
	j.Diffed = diffed == 1
	j.PatchTruncated = patchTrunc == 1
	j.LockTruncated = lockTrunc == 1

	if finished.Valid {
		at := time.UnixMicro(finished.Int64).UTC()
		j.FinishedAt = &at
	}

	return j, nil
}

func (s *Service) now() int64 {
	return s.clock.Now().UTC().UnixMicro()
}

// inTx runs fn in a write transaction; the store begins every transaction as "immediate".
func (s *Service) inTx(ctx context.Context, action string, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("jobs: begin %s: %w", action, err)
	}

	defer func() { _ = tx.Rollback() }()

	if err = fn(tx); err != nil {
		return err
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("jobs: finish %s: %w", action, err)
	}

	return nil
}

// expire applies the clock to the running jobs: a lease that ran out, or an attempt that ran too long, puts the job
// back once and fails it with "builder lost" the second time. It runs in a transaction of its own, so the change
// stays when the call that needed it then answers "lease lost".
func (s *Service) expire(ctx context.Context) error {
	now := s.now()
	runLimit := s.maxRun.Microseconds()

	return s.inTx(ctx, "expiry", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE build_jobs
			SET state = 'queued', lease_hash = NULL, lease_expires_at = NULL, attempt_started_at = NULL, stage = '',
				commit_sha = ''
			WHERE state = 'running' AND attempts < ? AND (lease_expires_at <= ? OR attempt_started_at + ? <= ?)`,
			maxAttempts, now, runLimit, now); err != nil {
			return fmt.Errorf("jobs: put lost jobs back: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `UPDATE build_jobs
			SET state = 'failed', error_code = ?, finished_at = ?, lease_hash = NULL, lease_expires_at = NULL, stage = ''
			WHERE state = 'running' AND attempts >= ? AND (lease_expires_at <= ? OR attempt_started_at + ? <= ?)`,
			string(CodeBuilderLost), now, maxAttempts, now, runLimit, now); err != nil {
			return fmt.Errorf("jobs: fail lost jobs: %w", err)
		}

		return nil
	})
}

// Enqueue puts a job in the queue and returns its number.
func (s *Service) Enqueue(ctx context.Context, req Request) (int64, error) {
	var id int64

	err := s.inTx(ctx, "enqueue", func(tx *sql.Tx) error {
		var err error

		id, err = s.EnqueueIn(ctx, tx, req)

		return err
	})

	return id, err
}

// EnqueueIn puts a job in the queue inside a transaction of the caller, so that a job and the row that owns it are
// made together or not at all. It checks the request as Enqueue does. A full queue is ErrQueueFull and writes nothing.
func (s *Service) EnqueueIn(ctx context.Context, tx *sql.Tx, req Request) (int64, error) {
	if _, err := ParseSource(req.SourceURL, s.allowLocal); err != nil {
		return 0, err
	}

	if err := ValidateTag(req.Tag); err != nil {
		return 0, err
	}

	if err := ValidateFolder(req.Folder); err != nil {
		return 0, err
	}

	var queued int

	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM build_jobs WHERE state = 'queued'").Scan(&queued); err != nil {
		return 0, fmt.Errorf("jobs: count the queue: %w", err)
	}

	if queued >= s.maxQueued {
		return 0, ErrQueueFull
	}

	var previous any

	if req.PreviousJobID != 0 {
		var has int

		err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM build_jobs WHERE id = ? AND state = 'succeeded' AND snapshot_sha256 != ''",
			req.PreviousJobID).Scan(&has)
		if err != nil {
			return 0, fmt.Errorf("jobs: look up the previous job: %w", err)
		}

		if has == 0 {
			return 0, ErrNoPrevious
		}

		previous = req.PreviousJobID
	}

	res, err := tx.ExecContext(ctx, `INSERT INTO build_jobs (state, source_url, tag, folder, previous_job_id, created_at)
		VALUES ('queued', ?, ?, ?, ?, ?)`, req.SourceURL, req.Tag, req.Folder, previous, s.now())
	if err != nil {
		return 0, fmt.Errorf("jobs: add a job: %w", err)
	}

	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("jobs: read the job number: %w", err)
	}

	return id, nil
}

// Expire applies the clock to the running jobs now: a lease that ran out puts its job back, or fails it for good the
// second time. The queue does it before every call that reads or changes a job; whoever has to see a failure that
// nobody asked about (the letter of a lost build) calls it.
func (s *Service) Expire(ctx context.Context) error {
	return s.expire(ctx)
}

// Get returns a job as it is now: a lease that ran out is applied first.
func (s *Service) Get(ctx context.Context, id int64) (Job, error) {
	if err := s.expire(ctx); err != nil {
		return Job{}, err
	}

	job, err := scanJob(s.db.DB().QueryRowContext(ctx, "SELECT "+jobColumns+" FROM build_jobs WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrNotFound
	}

	if err != nil {
		return Job{}, fmt.Errorf("jobs: read a job: %w", err)
	}

	return job, nil
}

// Cancel stops a job that is not final. A running builder learns it at its next heartbeat ("lease lost").
func (s *Service) Cancel(ctx context.Context, id int64) error {
	if err := s.expire(ctx); err != nil {
		return err
	}

	return s.inTx(ctx, "cancel", func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE build_jobs
			SET state = 'failed', error_code = ?, finished_at = ?, lease_hash = NULL, lease_expires_at = NULL, stage = ''
			WHERE id = ? AND state IN ('queued', 'running')`, string(CodeCanceled), s.now(), id)
		if err != nil {
			return fmt.Errorf("jobs: cancel a job: %w", err)
		}

		if n, _ := res.RowsAffected(); n == 1 {
			return nil
		}

		var exists int

		if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM build_jobs WHERE id = ?", id).Scan(&exists); err != nil {
			return fmt.Errorf("jobs: look up a job: %w", err)
		}

		if exists == 0 {
			return ErrNotFound
		}

		return ErrFinished
	})
}

// Spec is what a builder gets with a job.
type Spec struct {
	ID        int64
	SourceURL string
	Tag       string
	Folder    string
	// Previous describes the snapshot to diff against; nil when there is none.
	Previous *Blob
	Limits   Limits
}

// Blob names a stored file by its size and digest.
type Blob struct {
	Size   int64
	SHA256 string
}

// Lease is a job a builder holds.
type Lease struct {
	Spec Spec
	// Token proves the lease on every later call. It is shown once and kept only as its SHA-256.
	Token     string
	ExpiresAt time.Time
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))

	return hex.EncodeToString(sum[:])
}

func sameHash(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// Take gives the oldest waiting job to a builder, or nil when none waits. Two builders never get the same job: the
// choice and the lease are one transaction.
func (s *Service) Take(ctx context.Context) (*Lease, error) {
	if err := s.expire(ctx); err != nil {
		return nil, err
	}

	var lease *Lease

	err := s.inTx(ctx, "take", func(tx *sql.Tx) error {
		job, err := scanJob(tx.QueryRowContext(ctx,
			"SELECT "+jobColumns+" FROM build_jobs WHERE state = 'queued' ORDER BY id LIMIT 1"))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		if err != nil {
			return fmt.Errorf("jobs: pick a job: %w", err)
		}

		raw := make([]byte, 32)

		if _, err = rand.Read(raw); err != nil {
			return fmt.Errorf("jobs: make a lease: %w", err)
		}

		token := hex.EncodeToString(raw)
		now := s.now()
		expires := now + s.leaseTTL.Microseconds()

		_, err = tx.ExecContext(ctx, `UPDATE build_jobs
			SET state = 'running', attempts = attempts + 1, lease_hash = ?, lease_expires_at = ?, attempt_started_at = ?,
				stage = '', commit_sha = '', log_size = 0, log_truncated = 0
			WHERE id = ? AND state = 'queued'`, hashToken(token), expires, now, job.ID)
		if err != nil {
			return fmt.Errorf("jobs: lease a job: %w", err)
		}

		// A new attempt starts a new log.
		if err = os.Remove(s.path(job.ID, logFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("jobs: start a new log: %w", err)
		}

		spec := Spec{ID: job.ID, SourceURL: job.SourceURL, Tag: job.Tag, Folder: job.Folder, Limits: s.limits}

		if job.PreviousJobID != 0 {
			var blob Blob

			err = tx.QueryRowContext(ctx, "SELECT snapshot_size, snapshot_sha256 FROM build_jobs WHERE id = ?",
				job.PreviousJobID).Scan(&blob.Size, &blob.SHA256)
			if err != nil {
				return fmt.Errorf("jobs: read the previous snapshot: %w", err)
			}

			spec.Previous = &blob
		}

		lease = &Lease{Spec: spec, Token: token, ExpiresAt: time.UnixMicro(expires).UTC()}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return lease, nil
}

// Progress is what a builder reports with a heartbeat.
type Progress struct {
	Stage Stage
	// Commit is the commit the tag led to. It is recorded once per attempt and then cannot change.
	Commit string
	// Log is a piece of the log of the attempt, in the builder's words; it is cleaned before it is kept.
	Log string
}

// holdLease reads a running job and checks the lease by its hash and by the clock.
func (s *Service) holdLease(ctx context.Context, tx *sql.Tx, id int64, token string) (Job, error) {
	var hash sql.NullString

	var expires sql.NullInt64

	row := tx.QueryRowContext(ctx, "SELECT lease_hash, lease_expires_at FROM build_jobs WHERE id = ? AND state = 'running'", id)

	if err := row.Scan(&hash, &expires); errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrLeaseLost
	} else if err != nil {
		return Job{}, fmt.Errorf("jobs: read the lease: %w", err)
	}

	if !hash.Valid || !sameHash(hash.String, hashToken(token)) || expires.Int64 <= s.now() {
		return Job{}, ErrLeaseLost
	}

	job, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+jobColumns+" FROM build_jobs WHERE id = ?", id))
	if err != nil {
		return Job{}, fmt.Errorf("jobs: read a job: %w", err)
	}

	return job, nil
}

// Heartbeat extends the lease and records the stage, the commit and a piece of the log. A lease that is not held
// gets ErrLeaseLost and changes nothing.
func (s *Service) Heartbeat(ctx context.Context, id int64, token string, p Progress) error {
	if !p.Stage.valid() || (p.Commit != "" && !validCommit(p.Commit)) {
		return ErrBadResult
	}

	if err := s.expire(ctx); err != nil {
		return err
	}

	return s.inTx(ctx, "heartbeat", func(tx *sql.Tx) error {
		job, err := s.holdLease(ctx, tx, id, token)
		if err != nil {
			return err
		}

		if p.Commit != "" && job.Commit != "" && job.Commit != p.Commit {
			return ErrCommitChanged
		}

		stage := string(job.Stage)

		if p.Stage != "" {
			stage = string(p.Stage)
		}

		commit := job.Commit

		if p.Commit != "" {
			commit = p.Commit
		}

		logSize, truncated, err := s.appendLog(job, p.Log)
		if err != nil {
			return err
		}

		_, err = tx.ExecContext(ctx, `UPDATE build_jobs
			SET lease_expires_at = ?, stage = ?, commit_sha = ?, log_size = ?, log_truncated = ?
			WHERE id = ?`, s.now()+s.leaseTTL.Microseconds(), stage, commit, logSize, btoi(truncated), id)
		if err != nil {
			return fmt.Errorf("jobs: record progress: %w", err)
		}

		return nil
	})
}

func btoi(b bool) int {
	if b {
		return 1
	}

	return 0
}

func validCommit(commit string) bool {
	if len(commit) != 40 {
		return false
	}

	for i := 0; i < len(commit); i++ {
		c := commit[i]

		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

// path is the file of a job. The name comes from the job number and a fixed list, never from anyone's text.
func (s *Service) path(id int64, name string) string {
	return filepath.Join(s.dir, strconv.FormatInt(id, 10), name)
}

// Upload is a file a builder sent, written to a temporary file inside the job folder by the socket handler.
type Upload struct {
	TempPath string
	Size     int64
	SHA256   string
}

// Result is the end of an attempt.
type Result struct {
	OK     bool
	Code   Code
	Commit string
	// Snapshot is required with OK; Patch and Locks only when Diffed.
	Snapshot       *Upload
	Patch          *Upload
	Locks          *Upload
	Entry          *Upload
	Diffed         bool
	PatchTruncated bool
	LockTruncated  bool
	// Archives and the name and version they were built for are required with OK and refused without it.
	Archives      []ArchiveUpload
	PluginName    string
	PluginVersion string
}

// ArchiveUpload is an archive a builder sent; Target is empty for a plugin without a backend.
type ArchiveUpload struct {
	Target string
	Upload *Upload
}

// CheckedArchive is an archive whose in-memory bytes passed the repository checks.
type CheckedArchive struct {
	Target string
	Bytes  []byte
}

// resultFile is an upload and the name it is kept under in the job's folder.
type resultFile struct {
	up   *Upload
	name string
}

// Finish ends a job. It checks the lease and the result; on success the uploads become the job's files and the job is
// final.
//
// The order is: the files are moved into place, they and their folders are synced to the disk, and only then does the
// row become "succeeded" (the transaction commits). So a row that says "succeeded" always has whole files behind it,
// also after a power loss. A crash between the move and the commit can leave files that no row knows; a failed move or
// a failed commit removes them again. After a crash nothing removes them (no cleanup was asked for): they stay where
// they are, Open never gives them out (it needs a "succeeded" row), and a new attempt of the same job replaces them.
func (s *Service) Finish(ctx context.Context, id int64, token string, res Result) error {
	if err := s.expire(ctx); err != nil {
		return err
	}

	moved := []string{}

	err := s.inTx(ctx, "finish", func(tx *sql.Tx) error {
		job, err := s.holdLease(ctx, tx, id, token)
		if err != nil {
			return err
		}

		if err = s.checkResult(job, res); err != nil {
			return err
		}

		commit := job.Commit

		if res.Commit != "" {
			commit = res.Commit
		}

		if !res.OK {
			_, err = tx.ExecContext(ctx, `UPDATE build_jobs
				SET state = 'failed', error_code = ?, finished_at = ?, lease_hash = NULL, lease_expires_at = NULL,
					stage = '', commit_sha = ?
				WHERE id = ?`, string(res.Code), s.now(), commit, id)
			if err != nil {
				return fmt.Errorf("jobs: record a failure: %w", err)
			}

			return nil
		}

		if err = os.MkdirAll(filepath.Join(s.dir, strconv.FormatInt(id, 10)), 0o700); err != nil {
			return fmt.Errorf("jobs: create the job folder: %w", err)
		}

		parts := []resultFile{{res.Snapshot, snapshotFile}, {res.Patch, patchFile}, {res.Locks, lockFile}, {res.Entry, entryFile}}

		for _, archive := range res.Archives {
			parts = append(parts, resultFile{archive.Upload, archiveFile(archive.Target)})
		}

		for _, part := range parts {
			if part.up == nil {
				continue
			}

			dest := s.path(id, part.name)

			if err = syncFile(part.up.TempPath); err != nil {
				return fmt.Errorf("jobs: sync a result file: %w", err)
			}

			if err = os.Rename(part.up.TempPath, dest); err != nil {
				return fmt.Errorf("jobs: keep a result file: %w", err)
			}

			moved = append(moved, dest)
		}

		if err = syncDir(filepath.Join(s.dir, strconv.FormatInt(id, 10))); err != nil {
			return fmt.Errorf("jobs: sync the job folder: %w", err)
		}

		if err = syncDir(s.dir); err != nil {
			return fmt.Errorf("jobs: sync the jobs folder: %w", err)
		}

		var patchSize, lockSize int64

		if res.Patch != nil {
			patchSize = res.Patch.Size
		}

		if res.Locks != nil {
			lockSize = res.Locks.Size
		}

		_, err = tx.ExecContext(ctx, `UPDATE build_jobs
			SET state = 'succeeded', error_code = '', finished_at = ?, lease_hash = NULL, lease_expires_at = NULL,
				stage = '', commit_sha = ?, snapshot_size = ?, snapshot_sha256 = ?, diffed = ?, patch_size = ?,
				patch_truncated = ?, lock_size = ?, lock_truncated = ?, plugin_name = ?, plugin_version = ?
			WHERE id = ?`, s.now(), commit, res.Snapshot.Size, res.Snapshot.SHA256, btoi(res.Diffed), patchSize,
			btoi(res.PatchTruncated), lockSize, btoi(res.LockTruncated), res.PluginName, res.PluginVersion, id)
		if err != nil {
			return fmt.Errorf("jobs: record a result: %w", err)
		}

		for _, archive := range res.Archives {
			_, err = tx.ExecContext(ctx, "INSERT INTO build_archives (job_id, target, size, sha256) VALUES (?, ?, ?, ?)",
				id, archive.Target, archive.Upload.Size, archive.Upload.SHA256)
			if err != nil {
				return fmt.Errorf("jobs: record an archive: %w", err)
			}
		}

		return nil
	})
	if err != nil {
		for _, name := range moved {
			_ = os.Remove(name)
		}

		// Only an empty folder goes; one with the log in it stays.
		_ = os.Remove(filepath.Join(s.dir, strconv.FormatInt(id, 10)))
	}

	return err
}

// syncFile makes the bytes of a file durable.
func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}

	if err = f.Sync(); err != nil {
		_ = f.Close()

		return fmt.Errorf("sync: %w", err)
	}

	return f.Close()
}

// syncDir makes the entries of a folder durable.
func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}

	if err = d.Sync(); err != nil {
		_ = d.Close()

		return fmt.Errorf("sync: %w", err)
	}

	return d.Close()
}

// checkResult is every rule of a result that does not need the database.
func (s *Service) checkResult(job Job, res Result) error {
	if !res.OK {
		if !res.Code.Valid() || res.Snapshot != nil || res.Patch != nil || res.Locks != nil || len(res.Archives) > 0 ||
			res.Entry != nil || res.PluginName != "" || res.PluginVersion != "" {
			return ErrBadResult
		}

		return s.checkCommit(job, res.Commit, false)
	}

	if res.Code != CodeNone || res.Snapshot == nil || !validSHA256(res.Snapshot.SHA256) || res.Entry == nil ||
		res.Entry.Size < 1 || res.Entry.Size > MaxEntryBytes || !validSHA256(res.Entry.SHA256) || !validArchives(res) {
		return ErrBadResult
	}

	if err := s.checkCommit(job, res.Commit, true); err != nil {
		return err
	}

	hasPrevious := job.PreviousJobID != 0

	if res.Diffed != hasPrevious || (!res.Diffed && (res.Patch != nil || res.Locks != nil || res.PatchTruncated || res.LockTruncated)) ||
		(res.Diffed && (res.Patch == nil || res.Locks == nil)) {
		return ErrBadResult
	}

	if (res.Patch != nil && res.Patch.Size > s.limits.PatchBytes) || (res.Locks != nil && res.Locks.Size > s.limits.LockBytes) {
		return ErrBadResult
	}

	return nil
}

// validArchives says whether a successful result carries a whole set of archives for a name and a version it may
// have: each of a size the index accepts, each with a digest, and no target twice.
func validArchives(res Result) bool {
	targets := make([]string, 0, len(res.Archives))

	for _, archive := range res.Archives {
		up := archive.Upload

		if up == nil || up.Size < 1 || up.Size > MaxArchiveBytes || !validSHA256(up.SHA256) {
			return false
		}

		targets = append(targets, archive.Target)
	}

	return ValidPluginName(res.PluginName) && ValidPluginVersion(res.PluginVersion) && validTargets(targets)
}

// checkCommit requires, for a successful result, one 40-hex commit that agrees with the one recorded.
func (s *Service) checkCommit(job Job, commit string, required bool) error {
	switch {
	case commit != "" && !validCommit(commit):
		return ErrBadResult
	case commit != "" && job.Commit != "" && commit != job.Commit:
		return ErrCommitChanged
	case required && commit == "" && job.Commit == "":
		return ErrBadResult
	}

	return nil
}

func validSHA256(v string) bool {
	if len(v) != 64 {
		return false
	}

	for i := 0; i < len(v); i++ {
		c := v[i]

		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

// File names a stored file of a job.
type File string

const (
	FileSnapshot File = snapshotFile
	FilePatch    File = patchFile
	FileLockDiff File = lockFile
	FileEntry    File = entryFile
	FileLog      File = logFile
)

// Archives lists the archives a succeeded job stored, in target order. A job that failed, or finished before archives
// were kept, has none.
func (s *Service) Archives(ctx context.Context, id int64) ([]Archive, error) {
	rows, err := s.db.DB().QueryContext(ctx,
		"SELECT target, size, sha256 FROM build_archives WHERE job_id = ? ORDER BY target", id)
	if err != nil {
		return nil, fmt.Errorf("jobs: list archives: %w", err)
	}

	defer func() { _ = rows.Close() }()

	var list []Archive

	for rows.Next() {
		var a Archive

		if err = rows.Scan(&a.Target, &a.Size, &a.SHA256); err != nil {
			return nil, fmt.Errorf("jobs: read an archive: %w", err)
		}

		list = append(list, a)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("jobs: list archives: %w", err)
	}

	return list, nil
}

// KeepCheckedArchives atomically rewrites the bytes that passed validation and records sizes and hashes from those
// bytes. The builder cannot write to the service's job folder after Finish, but an on-disk file can still change; the
// in-memory bytes are the ones the service validated.
func (s *Service) KeepCheckedArchives(ctx context.Context, id int64, checked []CheckedArchive) error {
	job, err := s.Get(ctx, id)
	if err != nil {
		return err
	}

	if job.State != StateSucceeded || len(checked) == 0 || len(checked) > MaxArchives {
		return ErrBadResult
	}

	type kept struct {
		target string
		size   int64
		sha    string
	}

	files := make([]kept, 0, len(checked))
	dir := filepath.Join(s.dir, strconv.FormatInt(id, 10))

	for _, archive := range checked {
		if !slices.Contains(append([]string{""}, ArchiveTargets...), archive.Target) || len(archive.Bytes) == 0 ||
			int64(len(archive.Bytes)) > MaxArchiveBytes || slices.ContainsFunc(files, func(file kept) bool {
			return file.target == archive.Target
		}) {
			return ErrBadResult
		}

		path := filepath.Join(dir, string(ArchiveFile(archive.Target)))
		file, createErr := os.CreateTemp(dir, ".checked-archive-")

		if createErr != nil {
			return fmt.Errorf("jobs: create a checked archive: %w", createErr)
		}

		if err = file.Chmod(0o600); err == nil {
			_, err = file.Write(archive.Bytes)
		}

		if err == nil {
			err = file.Sync()
		}

		closeErr := file.Close()

		if err == nil {
			err = closeErr
		}

		if err != nil {
			_ = os.Remove(file.Name())

			return fmt.Errorf("jobs: write a checked archive: %w", err)
		}

		if err = os.Rename(file.Name(), path); err != nil {
			_ = os.Remove(file.Name())

			return fmt.Errorf("jobs: keep a checked archive: %w", err)
		}

		sum := sha256.Sum256(archive.Bytes)
		files = append(files, kept{target: archive.Target, size: int64(len(archive.Bytes)), sha: hex.EncodeToString(sum[:])})
	}

	if err = syncDir(dir); err != nil {
		return fmt.Errorf("jobs: sync checked archives: %w", err)
	}

	return s.inTx(ctx, "checked archives", func(tx *sql.Tx) error {
		for _, file := range files {
			result, updateErr := tx.ExecContext(ctx,
				"UPDATE build_archives SET size = ?, sha256 = ? WHERE job_id = ? AND target = ?",
				file.size,
				file.sha,
				id,
				file.target,
			)

			if updateErr != nil {
				return fmt.Errorf("jobs: record checked archive bytes: %w", updateErr)
			}

			if changed, rowsErr := result.RowsAffected(); rowsErr != nil || changed != 1 {
				return fmt.Errorf("jobs: record checked archive bytes: %w", ErrBadResult)
			}
		}

		return nil
	})
}

// Open opens a stored file of a job for reading. The caller closes it. The snapshot is given only for a succeeded job,
// an archive only for a succeeded job with a row for it, the differences only for a succeeded job that was diffed: a
// file that no such row knows (left by a crash) is never given out. The log of any job is given. A file that was never
// written is ErrNotFound.
func (s *Service) Open(ctx context.Context, id int64, file File) (*os.File, error) {
	job, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	switch file {
	case FileSnapshot:
		if job.State != StateSucceeded {
			return nil, ErrNotFound
		}
	case FilePatch, FileLockDiff:
		if job.State != StateSucceeded || !job.Diffed {
			return nil, ErrNotFound
		}
	case FileLog:
	case FileEntry:
		if job.State != StateSucceeded {
			return nil, ErrNotFound
		}
	default:
		target, ok := archiveTarget(file)

		if !ok || job.State != StateSucceeded {
			return nil, ErrNotFound
		}

		// Files of an attempt that did not finish stay behind: only an archive with a row is the job's.
		stored, listErr := s.Archives(ctx, id)

		if listErr != nil {
			return nil, listErr
		}

		if !slices.ContainsFunc(stored, func(a Archive) bool { return a.Target == target }) {
			return nil, ErrNotFound
		}
	}

	f, err := os.Open(s.path(id, string(file)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}

	if err != nil {
		return nil, fmt.Errorf("jobs: open a job file: %w", err)
	}

	return f, nil
}

// CheckLease says whether the lease is held now, without changing it.
func (s *Service) CheckLease(ctx context.Context, id int64, token string) error {
	if err := s.expire(ctx); err != nil {
		return err
	}

	return s.inTx(ctx, "lease check", func(tx *sql.Tx) error {
		_, err := s.holdLease(ctx, tx, id, token)

		return err
	})
}

// PreviousSnapshot opens the snapshot a running job is to diff against. The job and the file are named by the
// service's own rows; the builder names neither.
func (s *Service) PreviousSnapshot(ctx context.Context, id int64, token string) (*os.File, Blob, error) {
	if err := s.expire(ctx); err != nil {
		return nil, Blob{}, err
	}

	var (
		previous int64
		blob     Blob
	)

	err := s.inTx(ctx, "previous snapshot", func(tx *sql.Tx) error {
		job, err := s.holdLease(ctx, tx, id, token)
		if err != nil {
			return err
		}

		if job.PreviousJobID == 0 {
			return ErrNoPrevious
		}

		previous = job.PreviousJobID

		err = tx.QueryRowContext(ctx, "SELECT snapshot_size, snapshot_sha256 FROM build_jobs WHERE id = ?", previous).
			Scan(&blob.Size, &blob.SHA256)
		if err != nil {
			return fmt.Errorf("jobs: read the previous snapshot: %w", err)
		}

		return nil
	})
	if err != nil {
		return nil, Blob{}, err
	}

	f, err := os.Open(s.path(previous, snapshotFile))
	if err != nil {
		return nil, Blob{}, fmt.Errorf("jobs: open the previous snapshot: %w", err)
	}

	return f, blob, nil
}

// tempFile makes a file for an upload inside the service's own upload folder.
func (s *Service) tempFile() (*os.File, error) {
	temp := filepath.Join(s.dir, tempFolder)

	if err := os.MkdirAll(temp, 0o700); err != nil {
		return nil, fmt.Errorf("jobs: create the upload folder: %w", err)
	}

	f, err := os.CreateTemp(temp, "up-*")
	if err != nil {
		return nil, fmt.Errorf("jobs: make an upload file: %w", err)
	}

	return f, nil
}

// snapshotInputMax is the most bytes of a snapshot stream the service reads.
func (s *Service) snapshotInputMax() int64 {
	return s.limits.Snapshot.MaxBytes + int64(s.limits.Snapshot.MaxEntries)*8192 + 2<<20
}
