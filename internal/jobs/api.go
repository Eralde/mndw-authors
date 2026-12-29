package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/eralde/mndw-authors/internal/snapshot"
)

const (
	// MinTokenLength is the shortest worker token the service accepts.
	MinTokenLength = 32

	maxProgressBody = 64 << 10
	maxLogPiece     = 32 << 10
	maxMetaBody     = 4 << 10

	// LeaseHeader carries the lease on the calls after "take".
	LeaseHeader = "X-Mndw-Lease"

	requestTimeout = 30 * time.Second
	uploadTimeout  = 3 * time.Minute
)

// API is the builder's side of the socket: three calls (take, progress, result) and one download (the previous
// snapshot, because the builder cannot read the service's files).
type API struct {
	svc           *Service
	log           *slog.Logger
	tokenDigest   [sha256.Size]byte
	uploadTimeout time.Duration
	// slot is held by the one result upload that may run at a time: there is one builder, and an upload can be
	// large, so a second one is refused rather than written next to it.
	slot chan struct{}
}

// NewAPI builds the handler. The token is the one shared secret of the socket; it is kept only as its digest and is
// never logged.
func NewAPI(svc *Service, token string, logger *slog.Logger) (*API, error) {
	if len(token) < MinTokenLength {
		return nil, fmt.Errorf("jobs: the worker token must be at least %d characters", MinTokenLength)
	}

	return &API{svc: svc, log: logger, tokenDigest: sha256.Sum256([]byte(token)), uploadTimeout: uploadTimeout,
		slot: make(chan struct{}, 1)}, nil
}

// Handler is the routes of the socket.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /v1/take", a.take)
	mux.HandleFunc("POST /v1/jobs/{id}/progress", a.progress)
	mux.HandleFunc("POST /v1/jobs/{id}/result", a.result)
	mux.HandleFunc("GET /v1/jobs/{id}/previous", a.previous)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")

		if !a.authorized(r) {
			a.log.Warn("builder socket: a request without the worker token was refused", "method", r.Method)
			writeError(w, http.StatusUnauthorized, "unauthorized")

			return
		}

		mux.ServeHTTP(w, r)
	})
}

func (a *API) authorized(r *http.Request) bool {
	const prefix = "Bearer "

	header := r.Header.Get("Authorization")

	if len(header) <= len(prefix) || header[:len(prefix)] != prefix {
		return false
	}

	digest := sha256.Sum256([]byte(header[len(prefix):]))

	return subtle.ConstantTimeCompare(digest[:], a.tokenDigest[:]) == 1
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, reason string) {
	writeJSON(w, status, map[string]string{"error": reason})
}

// jobID reads the number from the path. Only digits pass; the number selects a row and a folder, so nothing else may.
func jobID(r *http.Request) (int64, bool) {
	raw := r.PathValue("id")

	if raw == "" || len(raw) > 18 {
		return 0, false
	}

	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}

	id, err := strconv.ParseInt(raw, 10, 64)

	return id, err == nil && id > 0
}

func deadline(w http.ResponseWriter, d time.Duration) {
	rc := http.NewResponseController(w)

	_ = rc.SetReadDeadline(time.Now().Add(d))
	_ = rc.SetWriteDeadline(time.Now().Add(d + 30*time.Second))
}

type WireLimits struct {
	SnapshotEntries int   `json:"snapshot_entries"`
	SnapshotBytes   int64 `json:"snapshot_bytes"`
	PatchBytes      int64 `json:"patch_bytes"`
	LockBytes       int64 `json:"lock_bytes"`
	LogBytes        int64 `json:"log_bytes"`
}

type WireJob struct {
	ID        int64      `json:"id"`
	SourceURL string     `json:"source_url"`
	Tag       string     `json:"tag"`
	Folder    string     `json:"folder"`
	Previous  *WireBlob  `json:"previous,omitempty"`
	Limits    WireLimits `json:"limits"`
}

type WireBlob struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// TakeResponse is the answer to "take" when a job is waiting.
type TakeResponse struct {
	Job          WireJob `json:"job"`
	Lease        string  `json:"lease"`
	LeaseSeconds int     `json:"lease_seconds"`
}

// ProgressRequest is the body of the progress call.
type ProgressRequest struct {
	Stage  string `json:"stage"`
	Commit string `json:"commit"`
	Log    string `json:"log"`
}

// ResultMeta is the first part of the result call.
type ResultMeta struct {
	OK             bool   `json:"ok"`
	Code           string `json:"code"`
	Commit         string `json:"commit"`
	Diffed         bool   `json:"diffed"`
	PatchTruncated bool   `json:"patch_truncated"`
	LockTruncated  bool   `json:"lock_truncated"`
	// Name and Version are what the builder read from the manifest of the snapshot; empty for a failure.
	Name    string `json:"name"`
	Version string `json:"version"`
}

func (a *API) take(w http.ResponseWriter, r *http.Request) {
	deadline(w, requestTimeout)

	_, _ = io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 1<<10))

	lease, err := a.svc.Take(r.Context())
	if err != nil {
		a.fail(w, "take", err)

		return
	}

	if lease == nil {
		w.WriteHeader(http.StatusNoContent)

		return
	}

	limits := lease.Spec.Limits
	job := WireJob{
		ID:        lease.Spec.ID,
		SourceURL: lease.Spec.SourceURL,
		Tag:       lease.Spec.Tag,
		Folder:    lease.Spec.Folder,
		Limits: WireLimits{
			SnapshotEntries: limits.Snapshot.MaxEntries,
			SnapshotBytes:   limits.Snapshot.MaxBytes,
			PatchBytes:      limits.PatchBytes,
			LockBytes:       limits.LockBytes,
			LogBytes:        limits.LogBytes,
		},
	}

	if lease.Spec.Previous != nil {
		job.Previous = &WireBlob{Size: lease.Spec.Previous.Size, SHA256: lease.Spec.Previous.SHA256}
	}

	writeJSON(w, http.StatusOK, TakeResponse{Job: job, Lease: lease.Token, LeaseSeconds: int(a.svc.leaseTTL.Seconds())})
}

func (a *API) progress(w http.ResponseWriter, r *http.Request) {
	deadline(w, requestTimeout)

	id, ok := jobID(r)

	if !ok {
		writeError(w, http.StatusNotFound, "not-found")

		return
	}

	var req ProgressRequest

	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxProgressBody))

	dec.DisallowUnknownFields()

	if err := dec.Decode(&req); err != nil || len(req.Log) > maxLogPiece {
		var tooBig *http.MaxBytesError

		if errors.As(err, &tooBig) || len(req.Log) > maxLogPiece {
			writeError(w, http.StatusRequestEntityTooLarge, "too-large")

			return
		}

		writeError(w, http.StatusBadRequest, "bad-request")

		return
	}

	err := a.svc.Heartbeat(r.Context(), id, r.Header.Get(LeaseHeader), Progress{
		Stage:  Stage(req.Stage),
		Commit: req.Commit,
		Log:    req.Log,
	})
	if err != nil {
		a.fail(w, "progress", err)

		return
	}

	writeJSON(w, http.StatusOK, map[string]int{"lease_seconds": int(a.svc.leaseTTL.Seconds())})
}

func (a *API) previous(w http.ResponseWriter, r *http.Request) {
	deadline(w, 10*time.Minute)

	id, ok := jobID(r)

	if !ok {
		writeError(w, http.StatusNotFound, "not-found")

		return
	}

	f, blob, err := a.svc.PreviousSnapshot(r.Context(), id, r.Header.Get(LeaseHeader))
	if err != nil {
		a.fail(w, "previous", err)

		return
	}

	defer func() { _ = f.Close() }()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(blob.Size, 10))
	w.Header().Set("X-Mndw-Sha256", blob.SHA256)

	_, _ = io.Copy(w, f)
}

// fail answers an error of the queue. A lease that is not held is the one thing the builder must act on: it stops.
func (a *API) fail(w http.ResponseWriter, call string, err error) {
	switch {
	case errors.Is(err, ErrLeaseLost):
		writeError(w, http.StatusConflict, "lease-lost")
	case errors.Is(err, ErrCommitChanged):
		writeError(w, http.StatusConflict, "commit-changed")
	case errors.Is(err, ErrBadResult):
		writeError(w, http.StatusBadRequest, "bad-request")
	case errors.Is(err, ErrNoPrevious):
		writeError(w, http.StatusNotFound, "no-previous")
	default:
		a.log.Error("builder socket: a call failed", "call", call, "err", err)
		writeError(w, http.StatusInternalServerError, "internal")
	}
}

// violation is a result that no honest builder sends: the job fails with "builder error" and the builder is told.
type violation struct {
	status int
	reason string
}

func (v violation) Error() string {
	return v.reason
}

func (a *API) result(w http.ResponseWriter, r *http.Request) {
	id, ok := jobID(r)

	if !ok {
		writeError(w, http.StatusNotFound, "not-found")

		return
	}

	lease := r.Header.Get(LeaseHeader)

	// A result for a lease that is gone is refused before its body is read.
	if err := a.svc.CheckLease(r.Context(), id, lease); err != nil {
		a.fail(w, "result", err)

		return
	}

	select {
	case a.slot <- struct{}{}:
		defer func() { <-a.slot }()
	default:
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusTooManyRequests, "upload-running")

		return
	}

	deadline(w, a.uploadTimeout)

	limits := a.svc.limits
	total := a.svc.snapshotInputMax() + limits.PatchBytes + limits.LockBytes + maxMetaBody + 256<<10 +
		MaxArchives*MaxArchiveBytes + MaxEntryBytes

	r.Body = http.MaxBytesReader(w, r.Body, total)

	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad-request")

		return
	}

	temps := []string{}

	defer func() {
		for _, name := range temps {
			_ = os.Remove(name)
		}
	}()

	res, err := a.readResult(mr, &temps)

	var tooBig *http.MaxBytesError

	var bad violation

	switch {
	case errors.As(err, &tooBig):
		bad = violation{http.StatusRequestEntityTooLarge, "too-large"}
	case errors.As(err, &bad):
	case err != nil:
		// The body ended too early or the connection broke: the job is untouched and the builder may send again.
		writeError(w, http.StatusBadRequest, "incomplete")

		return
	}

	if bad.reason != "" {
		a.rejectResult(r.Context(), w, id, lease, bad)

		return
	}

	if err = a.svc.Finish(r.Context(), id, lease, res); err != nil {
		if errors.Is(err, ErrBadResult) || errors.Is(err, ErrCommitChanged) {
			a.rejectResult(r.Context(), w, id, lease, violation{http.StatusBadRequest, "bad-result"})

			return
		}

		a.fail(w, "result", err)

		return
	}

	state := StateSucceeded

	if !res.OK {
		state = StateFailed
	}

	writeJSON(w, http.StatusOK, map[string]string{"state": string(state)})
}

// rejectResult fails the job with "builder error" (if the lease is still held) and answers the builder.
func (a *API) rejectResult(ctx context.Context, w http.ResponseWriter, id int64, lease string, bad violation) {
	a.log.Warn("builder socket: a result broke the protocol", "job", id, "reason", bad.reason)

	_ = a.svc.Finish(ctx, id, lease, Result{Code: CodeBuilderError})

	writeError(w, bad.status, bad.reason)
}

var partOrder = []string{"meta", "snapshot", "patch", "lockfiles", "archive", "archive-aarch64", "archive-mips", "archive-mipsel", "entry"}

// readResult reads the parts in their fixed order: meta, then snapshot, patch, lockfiles and the archives, each at most
// once. Every part name is checked against the list, never used as a file name; the files are made by the service.
func (a *API) readResult(mr *multipart.Reader, temps *[]string) (Result, error) {
	var (
		res  Result
		meta ResultMeta
		next int
	)

	for {
		part, err := mr.NextPart()

		// Only the bare io.EOF is the closing boundary. The reader wraps the same error for a body that stops short of
		// it, and that body must not count as the end.
		if err == io.EOF { //nolint:errorlint // see above
			break
		}

		if err != nil {
			return Result{}, fmt.Errorf("read the result: %w", err)
		}

		index := indexOf(part.FormName())

		// The first part is the meta part, so the rest is read knowing whether files may follow.
		if index < next || (next == 0 && index != 0) {
			return Result{}, violation{http.StatusBadRequest, "bad-part"}
		}

		next = index + 1

		switch partOrder[index] {
		case "meta":
			raw, readErr := io.ReadAll(io.LimitReader(part, maxMetaBody+1))

			if readErr != nil {
				return Result{}, fmt.Errorf("read the result: %w", readErr)
			}

			dec := json.NewDecoder(bytes.NewReader(raw))

			dec.DisallowUnknownFields()

			if len(raw) > maxMetaBody || dec.Decode(&meta) != nil || dec.More() {
				return Result{}, violation{http.StatusBadRequest, "bad-meta"}
			}

			res.OK = meta.OK
			res.Code = Code(meta.Code)
			res.Commit = meta.Commit
			res.Diffed = meta.Diffed
			res.PatchTruncated = meta.PatchTruncated
			res.LockTruncated = meta.LockTruncated
			res.PluginName = meta.Name
			res.PluginVersion = meta.Version

			if !meta.OK {
				// A failed result carries no files: any part after it is out of order.
				next = len(partOrder)
			}
		case "snapshot":
			up, upErr := a.receiveSnapshot(part, temps)

			if upErr != nil {
				return Result{}, upErr
			}

			res.Snapshot = up
		case "patch":
			up, upErr := a.receiveText(part, a.svc.limits.PatchBytes, temps)

			if upErr != nil {
				return Result{}, upErr
			}

			res.Patch = up
		case "lockfiles":
			up, upErr := a.receiveText(part, a.svc.limits.LockBytes, temps)

			if upErr != nil {
				return Result{}, upErr
			}

			res.Locks = up
		case "entry":
			up, upErr := a.receiveText(part, MaxEntryBytes, temps)

			if upErr != nil {
				return Result{}, upErr
			}

			res.Entry = up
		default:
			up, upErr := a.receiveText(part, MaxArchiveBytes, temps)

			if upErr != nil {
				return Result{}, upErr
			}

			res.Archives = append(res.Archives, ArchiveUpload{Target: partTarget(partOrder[index]), Upload: up})
		}
	}

	if next == 0 {
		return Result{}, violation{http.StatusBadRequest, "bad-meta"}
	}

	return res, nil
}

// partTarget is the target an archive part stands for: "archive" has none, "archive-mips" is for mips.
func partTarget(name string) string {
	return strings.TrimPrefix(strings.TrimPrefix(name, "archive"), "-")
}

func indexOf(name string) int {
	for i, n := range partOrder {
		if n == name {
			return i
		}
	}

	// A name outside the list sorts before everything: it is refused whatever comes first.
	return -1
}

type countingWriter struct {
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))

	return len(p), nil
}

// receiveSnapshot parses the builder's tar and stores the service's own canonical tar of it.
func (a *API) receiveSnapshot(part io.Reader, temps *[]string) (*Upload, error) {
	f, err := a.svc.tempFile()
	if err != nil {
		return nil, err
	}

	*temps = append(*temps, f.Name())

	digest := sha256.New()
	count := &countingWriter{}

	_, err = snapshot.Rewrite(io.MultiWriter(f, digest, count), part, a.svc.limits.Snapshot)

	if closeErr := f.Close(); err == nil && closeErr != nil {
		err = closeErr
	}

	var tooBig *http.MaxBytesError

	switch {
	case errors.As(err, &tooBig):
		return nil, err
	case errors.Is(err, snapshot.ErrTooLarge):
		return nil, violation{http.StatusRequestEntityTooLarge, "too-large"}
	case errors.Is(err, snapshot.ErrInvalid):
		return nil, violation{http.StatusBadRequest, "bad-snapshot"}
	case errors.Is(err, snapshot.ErrMalformed):
		// A tar that stops short may be a broken connection: keep the job and let the builder send it again.
		return nil, fmt.Errorf("the snapshot is incomplete: %w", err)
	case err != nil:
		return nil, fmt.Errorf("store the snapshot: %w", err)
	}

	return &Upload{TempPath: f.Name(), Size: count.n, SHA256: hex.EncodeToString(digest.Sum(nil))}, nil
}

// receiveText stores a part that is kept byte for byte, a difference file or an archive, up to its cap. A longer part
// is a violation: the builder knows the cap.
func (a *API) receiveText(part io.Reader, limit int64, temps *[]string) (*Upload, error) {
	f, err := a.svc.tempFile()
	if err != nil {
		return nil, err
	}

	*temps = append(*temps, f.Name())

	digest := sha256.New()

	n, err := io.Copy(io.MultiWriter(f, digest), io.LimitReader(part, limit+1))

	if closeErr := f.Close(); err == nil && closeErr != nil {
		err = closeErr
	}

	if err != nil {
		return nil, fmt.Errorf("read a part: %w", err)
	}

	if n > limit {
		return nil, violation{http.StatusRequestEntityTooLarge, "too-large"}
	}

	return &Upload{TempPath: f.Name(), Size: n, SHA256: hex.EncodeToString(digest.Sum(nil))}, nil
}

// Limits is the caps a builder was given with a job, in the service's own type.
func (l WireLimits) Limits() Limits {
	return Limits{
		Snapshot:   snapshot.Limits{MaxEntries: l.SnapshotEntries, MaxBytes: l.SnapshotBytes},
		PatchBytes: l.PatchBytes,
		LockBytes:  l.LockBytes,
		LogBytes:   l.LogBytes,
	}
}
