package plugins

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/eralde/mndw-authors/internal/jobs"
)

const (
	defaultSubmissionsPerDay = 10
	submissionWindow         = 24 * time.Hour
	listedSubmissions        = 20

	outcomeFailed   = "failed"
	outcomeCanceled = "canceled"
	// The two outcomes an administrator's decision writes (the review package owns the decision).
	outcomeApproved = "approved"
	outcomeRejected = "rejected"
)

var (
	ErrSubmissionOpen = errors.New("the plugin already has an open submission")
	ErrDailyLimit     = errors.New("the daily limit of submissions is reached")
	ErrTagUsed        = errors.New("a build of this tag failed because of the plugin")
	ErrBuildsOff      = errors.New("builds are not available")
)

// SubmissionState is what a person reads. It is one function of the job and of the submission's own outcome (see
// stateOf), never a column.
type SubmissionState string

const (
	StateQueued        SubmissionState = "queued"
	StateFetching      SubmissionState = "fetching"
	StateBuilding      SubmissionState = "building"
	StateChecking      SubmissionState = "checking"
	StateWaitingReview SubmissionState = "waiting-review"
	StateFailed        SubmissionState = "failed"
	StateCheckFailed   SubmissionState = "check-failed"
	StateCanceled      SubmissionState = "canceled"
	StateApproved      SubmissionState = "approved"
	StateRejected      SubmissionState = "rejected"
)

// tagAgain says, for every code a build can fail with, whether the same tag may be submitted again. A failure that
// the next try can change without a new commit may: the build server's own faults, a network that did not answer, a
// tag that did not exist yet, an address or folder the author can still correct. A failure that lies in the commit
// the tag points at will repeat, so the tag is spent and the author uses a new one. Every code of the queue needs a
// row (a test walks the list).
var tagAgain = map[jobs.Code]bool{
	jobs.CodeCanceled:             true,
	jobs.CodeBuilderLost:          true,
	jobs.CodeBuilderError:         true,
	jobs.CodeTagNotFound:          true,
	jobs.CodeTagMoved:             true,
	jobs.CodeHostNotAllowed:       true,
	jobs.CodeSourceUnavailable:    true,
	jobs.CodeFolderNotFound:       true,
	jobs.CodeTimeLimit:            true,
	jobs.CodeDependenciesFailed:   true,
	jobs.CodeTagNotCommit:         false,
	jobs.CodeSourceTooLarge:       false,
	jobs.CodeSourceInvalid:        false,
	jobs.CodeLockfileMissing:      false,
	jobs.CodeGoSumMissing:         false,
	jobs.CodeDependenciesTooLarge: false,
	jobs.CodeToolchainNotAllowed:  false,
	jobs.CodeBuildFailed:          false,
	jobs.CodeBuildTimeLimit:       false,
	jobs.CodeBuildOutOfMemory:     false,
	jobs.CodeBuildNoRoom:          false,
	jobs.CodeBuildNoArchive:       false,
	jobs.CodeArchivesTooLarge:     false,
	jobs.CodeCheckInvalid:         false,
	jobs.CodeCheckError:           true,
	jobs.CodeCheckLockfileMissing: false,
	jobs.CodeCheckArchiveInvalid:  false,
	jobs.CodeCheckNameMismatch:    false,
	jobs.CodeCheckVersionNotNew:   false,
	jobs.CodeCheckTagMoved:        false,
	jobs.CodeCheckTimeLimit:       true,
}

// stateOf reads the state from the job. The submission's outcome decides only what the job cannot say: a build that
// succeeded and was then canceled by the author. A failed job is failed (or canceled) whether or not the outcome has
// been written yet, so a page never waits for the settling.
func stateOf(outcome, checkState string, job jobs.State, stage jobs.Stage, code jobs.Code) SubmissionState {
	switch {
	case outcome == outcomeCanceled:
		return StateCanceled
	case outcome == outcomeApproved:
		return StateApproved
	case outcome == outcomeRejected:
		return StateRejected
	case job == jobs.StateFailed && code == jobs.CodeCanceled:
		return StateCanceled
	case checkState == checkFailed || (job == jobs.StateFailed && checkCode(code)):
		return StateCheckFailed
	case checkState == "waiting-review":
		return StateWaitingReview
	case job == jobs.StateFailed || outcome == outcomeFailed:
		return StateFailed
	case job == jobs.StateQueued:
		return StateQueued
	case job == jobs.StateRunning && stage == jobs.StageBuilding:
		return StateBuilding
	case job == jobs.StateRunning && stage == jobs.StageChecking:
		return StateChecking
	case job == jobs.StateRunning:
		return StateFetching
	case job == jobs.StateSucceeded:
		return StateChecking
	}

	return StateFailed
}

// Live says that the build is still going on, so a page reloads itself.
func (s SubmissionState) Live() bool {
	return s == StateQueued || s == StateFetching || s == StateBuilding || s == StateChecking
}

// Open says that the submission still holds its plugin: nobody else can start one.
func (s SubmissionState) Open() bool {
	return s.Live() || s == StateWaitingReview
}

// SubmissionRow is a line of the list on the plugin's page.
type SubmissionRow struct {
	ID           int64
	Tag          string
	State        SubmissionState
	CreatedLabel string
}

// ArchiveRow is an archive of a finished build. Size is a number in KiB, or in MiB when Big.
type ArchiveRow struct {
	Target string
	Size   string
	Big    bool
}

// Submission is the page of one submission.
type Submission struct {
	ID            int64
	PluginID      int64
	PluginName    string
	SourceURL     string
	SourceLink    string
	Folder        string
	License       string
	Tag           string
	Commit        string
	CommitLink    string
	State         SubmissionState
	Code          jobs.Code
	CreatedLabel  string
	FinishedLabel string
	// DecidedLabel and Reason are the administrator's decision on an approved or rejected version. The reason is
	// plain text, empty for an approval.
	DecidedLabel string
	Reason       string
	Archives     []ArchiveRow
	Log          string
	LogCut       bool
	// Stopping is true for the minute after a build that a build server had taken was canceled: the server may still
	// be running it.
	Stopping bool
}

// ended is a submission that Settle closed.
type ended struct {
	ID        int64
	AccountID int64
	PluginID  int64
	Lang      string
	Name      string
	Tag       string
	Outcome   string
	Code      jobs.Code
}

// submit queues a build of the tag for the plugin of the account. The registration is read inside the transaction
// that queues the job, so the address, folder and license kept with the submission are the ones of that moment.
func (s *Service) submit(ctx context.Context, accountID, pluginID int64, tag, lang string) (int64, error) {
	if !s.builds {
		return 0, ErrBuildsOff
	}

	if err := jobs.ValidateTag(tag); err != nil {
		return 0, err
	}

	if err := s.jobs.Expire(ctx); err != nil {
		return 0, err
	}

	var (
		id     int64
		plugin Plugin
		closed []ended
	)

	err := s.inTx(ctx, "submission", func(tx *sql.Tx) error {
		if err := requireActiveAuthor(ctx, tx, accountID); err != nil {
			return err
		}

		var err error

		// A submission whose build failed is closed here, so that a failure nobody has looked at yet never keeps the
		// plugin busy.
		closed, err = s.settleIn(ctx, tx, pluginID)
		if err != nil {
			return err
		}

		plugin, err = scanPlugin(tx.QueryRowContext(
			ctx,
			`SELECT id, name, source_url, folder, license, created_at, approved_at
			FROM plugin_registrations WHERE id = ? AND account_id = ? AND `+liveRows,
			pluginID,
			accountID,
			s.cutoff(),
		))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}

		if err != nil {
			return fmt.Errorf("plugins: read registration to submit: %w", err)
		}

		if err = s.checkSubmittable(ctx, tx, accountID, plugin, tag); err != nil {
			return err
		}

		previous, err := previousJob(ctx, tx, plugin.Name)
		if err != nil {
			return err
		}

		jobID, err := s.jobs.EnqueueIn(ctx, tx, jobs.Request{
			SourceURL:     plugin.SourceURL,
			Tag:           tag,
			Folder:        plugin.Folder,
			PreviousJobID: previous,
		})
		if err != nil {
			return err
		}

		result, err := tx.ExecContext(
			ctx,
			`INSERT INTO plugin_submissions (account_id, registration_id, plugin_name, source_url, folder, license, tag, lang,
				job_id, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			accountID,
			plugin.ID,
			plugin.Name,
			plugin.SourceURL,
			plugin.Folder,
			plugin.License,
			tag,
			lang,
			jobID,
			s.clock.Now().UTC().UnixMicro(),
		)
		if isUniqueViolation(err) {
			return ErrSubmissionOpen
		}

		if err != nil {
			return fmt.Errorf("plugins: insert submission: %w", err)
		}

		if id, err = result.LastInsertId(); err != nil {
			return fmt.Errorf("plugins: read submission id: %w", err)
		}

		return nil
	})
	if err != nil {
		return 0, err
	}

	s.sendEnded(ctx, closed)
	s.sendSubmitted(ctx, accountID, id, plugin, tag, lang)

	return id, nil
}

func previousJob(ctx context.Context, tx *sql.Tx, name string) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx,
		`SELECT job_id FROM plugin_submissions WHERE plugin_name = ? AND check_state = 'approved'
		ORDER BY id DESC LIMIT 1`,
		name,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}

	if err != nil {
		return 0, fmt.Errorf("plugins: find the last approved build: %w", err)
	}

	return id, nil
}

// requireNoOpenSubmission refuses while the plugin has a submission that is not closed.
func requireNoOpenSubmission(ctx context.Context, tx *sql.Tx, pluginID int64) error {
	var open int

	if err := tx.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM plugin_submissions WHERE registration_id = ? AND outcome IS NULL",
		pluginID,
	).Scan(&open); err != nil {
		return fmt.Errorf("plugins: look for an open submission: %w", err)
	}

	if open > 0 {
		return ErrSubmissionOpen
	}

	return nil
}

// checkSubmittable applies the rules that need the database, in the order a person can act on them.
func (s *Service) checkSubmittable(ctx context.Context, tx *sql.Tx, accountID int64, plugin Plugin, tag string) error {
	if err := requireNoOpenSubmission(ctx, tx, plugin.ID); err != nil {
		return err
	}

	// Only a failure of the same address and folder counts: after the author corrects either, the commit was not at
	// fault and the tag is free again.
	rows, err := tx.QueryContext(
		ctx,
		`SELECT COALESCE(NULLIF(s.check_code, ''), j.error_code) FROM plugin_submissions s JOIN build_jobs j ON j.id = s.job_id
		WHERE s.registration_id = ? AND s.tag = ? AND s.outcome = ? AND s.source_url = ? AND s.folder = ?`,
		plugin.ID,
		tag,
		outcomeFailed,
		plugin.SourceURL,
		plugin.Folder,
	)
	if err != nil {
		return fmt.Errorf("plugins: look for an earlier build of the tag: %w", err)
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var code string

		if err = rows.Scan(&code); err != nil {
			return fmt.Errorf("plugins: read an earlier build of the tag: %w", err)
		}

		if !tagAgain[jobs.Code(code)] {
			return ErrTagUsed
		}
	}

	if err = rows.Err(); err != nil {
		return fmt.Errorf("plugins: look for an earlier build of the tag: %w", err)
	}

	// Counted from the rows themselves, in the transaction that adds the next one: a refusal of the queue below
	// adds no row, so it costs nothing of the day.
	var today int

	if err = tx.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM plugin_submissions WHERE account_id = ? AND created_at > ?",
		accountID,
		s.clock.Now().UTC().Add(-submissionWindow).UnixMicro(),
	).Scan(&today); err != nil {
		return fmt.Errorf("plugins: count the submissions of the day: %w", err)
	}

	if today >= s.perDay {
		return ErrDailyLimit
	}

	return nil
}

// settleIn closes the open submissions whose job failed (of one plugin, or of all when pluginID is 0) and returns
// them. The one statement is the claim: a submission is closed once, so its letter is sent once, whoever settles it.
func (s *Service) settleIn(ctx context.Context, tx *sql.Tx, pluginID int64) ([]ended, error) {
	rows, err := tx.QueryContext(
		ctx,
		`UPDATE plugin_submissions
		SET outcome = CASE (SELECT error_code FROM build_jobs WHERE id = job_id) WHEN ? THEN ? ELSE ? END, closed_at = ?,
			check_state = CASE WHEN (SELECT error_code FROM build_jobs WHERE id = job_id) LIKE 'check-%' THEN ? ELSE check_state END,
			check_code = CASE WHEN (SELECT error_code FROM build_jobs WHERE id = job_id) LIKE 'check-%'
				THEN (SELECT error_code FROM build_jobs WHERE id = job_id) ELSE check_code END
		WHERE outcome IS NULL AND (? = 0 OR registration_id = ?)
			AND job_id IN (SELECT id FROM build_jobs WHERE state = 'failed')
		RETURNING id, account_id, COALESCE(registration_id, 0), lang, plugin_name, tag, outcome,
			COALESCE(NULLIF(check_code, ''), (SELECT error_code FROM build_jobs WHERE id = job_id))`,
		string(jobs.CodeCanceled),
		outcomeCanceled,
		outcomeFailed,
		s.clock.Now().UTC().UnixMicro(),
		checkFailed,
		pluginID,
		pluginID,
	)
	if err != nil {
		return nil, fmt.Errorf("plugins: settle submissions: %w", err)
	}

	defer func() { _ = rows.Close() }()

	var closed []ended

	for rows.Next() {
		var e ended

		var code string

		if err = rows.Scan(&e.ID, &e.AccountID, &e.PluginID, &e.Lang, &e.Name, &e.Tag, &e.Outcome, &code); err != nil {
			return nil, fmt.Errorf("plugins: read a settled submission: %w", err)
		}

		e.Code = jobs.Code(code)
		closed = append(closed, e)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("plugins: settle submissions: %w", err)
	}

	return closed, nil
}

// Settle learns of the end of every job that failed and closes its submission. It sends the letter of a failure, once:
// the closing is the claim. It is the only way a submission learns of a failure that nobody asked about (a build
// server that vanished twice, a service that was down when the job ended), so the server runs it at its start and
// then on a timer (RunSettle). A page does not wait for it: the page reads the job.
func (s *Service) Settle(ctx context.Context) error {
	if err := s.jobs.Expire(ctx); err != nil {
		return err
	}

	var closed []ended

	if err := s.inTx(ctx, "settle", func(tx *sql.Tx) error {
		var err error

		closed, err = s.settleIn(ctx, tx, 0)

		return err
	}); err != nil {
		return err
	}

	s.sendEnded(ctx, closed)

	if err := s.checkReady(ctx); err != nil {
		return err
	}

	return nil
}

// RunSettle settles now and then every interval until ctx ends.
func (s *Service) RunSettle(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)

	defer ticker.Stop()

	for {
		if err := s.Settle(ctx); err != nil && ctx.Err() == nil {
			s.log.Error("settle submissions", "err", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// cancel ends the author's submission. A queued or running job is canceled in the queue, which takes its lease: the
// build server learns it at its next heartbeat (within a third of the lease, 30 s) and stops the container. A build
// that already succeeded has nothing to stop; the submission alone is closed.
func (s *Service) cancel(ctx context.Context, accountID, pluginID, id int64) error {
	var jobID int64

	err := s.db.DB().QueryRowContext(
		ctx,
		`SELECT s.job_id FROM plugin_submissions s JOIN plugin_registrations ON plugin_registrations.id = s.registration_id
		WHERE s.id = ? AND plugin_registrations.id = ? AND plugin_registrations.account_id = ? AND `+liveRows,
		id,
		pluginID,
		accountID,
		s.cutoff(),
	).Scan(&jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}

	if err != nil {
		return fmt.Errorf("plugins: read a submission to cancel: %w", err)
	}

	if err = s.jobs.Cancel(ctx, jobID); err != nil && !errors.Is(err, jobs.ErrFinished) && !errors.Is(err, jobs.ErrNotFound) {
		return err
	}

	var closed []ended

	err = s.inTx(ctx, "cancel", func(tx *sql.Tx) error {
		// The job failed, by the cancel or on its own just before it: the submission closes as that.
		if closed, err = s.settleIn(ctx, tx, pluginID); err != nil {
			return err
		}

		// A job that had already succeeded has nothing to stop: only the submission is canceled.
		_, err = tx.ExecContext(
			ctx,
			"UPDATE plugin_submissions SET outcome = ?, closed_at = ? WHERE id = ? AND outcome IS NULL",
			outcomeCanceled,
			s.clock.Now().UTC().UnixMicro(),
			id,
		)
		if err != nil {
			return fmt.Errorf("plugins: cancel a submission: %w", err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	s.sendEnded(ctx, closed)

	return nil
}

// listSubmissions reads the newest submissions of a plugin.
func (s *Service) listSubmissions(ctx context.Context, pluginID int64) ([]SubmissionRow, error) {
	rows, err := s.db.DB().QueryContext(
		ctx,
		`SELECT s.id, s.tag, s.created_at, COALESCE(s.outcome, ''), s.check_state, j.state, j.stage, j.error_code
		FROM plugin_submissions s JOIN build_jobs j ON j.id = s.job_id
		WHERE s.registration_id = ? ORDER BY s.id DESC LIMIT ?`,
		pluginID,
		listedSubmissions,
	)
	if err != nil {
		return nil, fmt.Errorf("plugins: list submissions: %w", err)
	}

	defer func() { _ = rows.Close() }()

	list := []SubmissionRow{}

	for rows.Next() {
		var (
			row                                           SubmissionRow
			created                                       int64
			outcome, checkState, jobState, stage, jobCode string
		)

		if err = rows.Scan(&row.ID, &row.Tag, &created, &outcome, &checkState, &jobState, &stage, &jobCode); err != nil {
			return nil, fmt.Errorf("plugins: read a submission: %w", err)
		}

		row.State = stateOf(outcome, checkState, jobs.State(jobState), jobs.Stage(stage), jobs.Code(jobCode))
		row.CreatedLabel = timeLabel(time.UnixMicro(created))
		list = append(list, row)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("plugins: list submissions: %w", err)
	}

	return list, nil
}

// submission reads one submission for the owner of its plugin. A submission of another account's plugin, of a plugin
// whose name is no longer held and a missing one answer alike: ErrNotFound.
func (s *Service) submission(ctx context.Context, accountID, pluginID, id int64) (Submission, error) {
	var (
		sub                       Submission
		jobID                     int64
		created                   int64
		closed                    sql.NullInt64
		outcome                   string
		checkState, checkCodeText string
		reason                    string
	)

	err := s.db.DB().QueryRowContext(
		ctx,
		`SELECT s.id, plugin_registrations.id, s.plugin_name, s.source_url, s.folder, s.license, s.tag, s.job_id, s.created_at,
			COALESCE(s.outcome, ''), s.check_state, s.check_code, s.closed_at, s.decision_reason
		FROM plugin_submissions s JOIN plugin_registrations ON plugin_registrations.id = s.registration_id
		WHERE s.id = ? AND plugin_registrations.id = ? AND plugin_registrations.account_id = ? AND `+liveRows,
		id,
		pluginID,
		accountID,
		s.cutoff(),
	).Scan(&sub.ID, &sub.PluginID, &sub.PluginName, &sub.SourceURL, &sub.Folder, &sub.License, &sub.Tag, &jobID, &created,
		&outcome, &checkState, &checkCodeText, &closed, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return Submission{}, ErrNotFound
	}

	if err != nil {
		return Submission{}, fmt.Errorf("plugins: read a submission: %w", err)
	}

	job, err := s.jobs.Get(ctx, jobID)
	if err != nil {
		return Submission{}, fmt.Errorf("plugins: read the job of a submission: %w", err)
	}

	sub.State = stateOf(outcome, checkState, job.State, job.Stage, job.ErrorCode)

	switch sub.State {
	case StateCheckFailed:
		if checkCodeText == "" {
			checkCodeText = string(job.ErrorCode)
		}

		sub.Code = jobs.Code(checkCodeText)
	case StateFailed:
		sub.Code = job.ErrorCode
	}

	sub.CreatedLabel = timeLabel(time.UnixMicro(created))
	sub.Commit = job.Commit

	if checked, checkErr := normalizeSourceURL(sub.SourceURL); checkErr == nil && checked == sub.SourceURL {
		sub.SourceLink = checked
		sub.CommitLink = commitLink(checked, job.Commit)
	}

	end := job.FinishedAt

	if closed.Valid && outcome == outcomeCanceled {
		at := time.UnixMicro(closed.Int64).UTC()

		end = &at
	}

	if end != nil && !sub.State.Live() {
		sub.FinishedLabel = timeLabel(*end)
		sub.Stopping = job.ErrorCode == jobs.CodeCanceled && job.Attempts > 0 && s.clock.Now().Before(end.Add(s.jobs.LeaseTTL()))
	}

	if sub.State.Live() {
		return sub, nil
	}

	if sub.State == StateApproved || sub.State == StateRejected {
		sub.Reason = reason

		if closed.Valid {
			sub.DecidedLabel = timeLabel(time.UnixMicro(closed.Int64))
		}
	}

	if sub.State == StateWaitingReview || sub.State == StateApproved || sub.State == StateRejected {
		sub.Archives, err = s.archives(ctx, jobID)
		if err != nil {
			return Submission{}, err
		}
	}

	sub.Log, sub.LogCut, err = s.readLog(ctx, job)
	if err != nil {
		return Submission{}, err
	}

	return sub, nil
}

// archives lists the archives of a finished job.
func (s *Service) archives(ctx context.Context, jobID int64) ([]ArchiveRow, error) {
	stored, err := s.jobs.Archives(ctx, jobID)
	if err != nil {
		return nil, fmt.Errorf("plugins: list the archives of a submission: %w", err)
	}

	list := make([]ArchiveRow, 0, len(stored))

	for _, a := range stored {
		row := ArchiveRow{Target: a.Target, Size: fmt.Sprintf("%.1f", float64(a.Size)/1024), Big: a.Size >= 1<<20}

		if row.Big {
			row.Size = fmt.Sprintf("%.1f", float64(a.Size)/(1<<20))
		}

		list = append(list, row)
	}

	return list, nil
}

// readLog reads the log of a finished job for a page. The queue cleaned it when it stored it; it is cleaned again
// here, so a page never shows a control or direction character whatever the file holds. A log that is missing is
// empty. Whether the start is missing is the job's own flag, never a line of the text.
func (s *Service) readLog(ctx context.Context, job jobs.Job) (string, bool, error) {
	f, err := s.jobs.Open(ctx, job.ID, jobs.FileLog)
	if errors.Is(err, jobs.ErrNotFound) {
		return "", false, nil
	}

	if err != nil {
		return "", false, fmt.Errorf("plugins: open the log of a submission: %w", err)
	}

	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, s.jobs.Limits().LogBytes))
	if err != nil {
		return "", false, fmt.Errorf("plugins: read the log of a submission: %w", err)
	}

	return jobs.CleanText(string(data)), job.LogTruncated, nil
}

func timeLabel(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

// CommitLink is the link to a commit for a page other than the author's: the source must already be in the spelling the
// service stores, and only a host whose link form is known gets one.
func CommitLink(source, commit string) string {
	if checked, err := normalizeSourceURL(source); err != nil || checked != source {
		return ""
	}

	return commitLink(source, commit)
}

// commitLink is the address of a commit on the hosts whose scheme is known; any other host gets no link.
func commitLink(source, commit string) string {
	if commit == "" {
		return ""
	}

	switch {
	case hasHostPrefix(source, "github.com"), hasHostPrefix(source, "codeberg.org"):
		return source + "/commit/" + commit
	case hasHostPrefix(source, "gitlab.com"):
		return source + "/-/commit/" + commit
	}

	return ""
}

func hasHostPrefix(source, host string) bool {
	return strings.HasPrefix(source, "https://"+host+"/")
}
