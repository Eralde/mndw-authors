// Package review is what an administrator sees of a submission that waits for approval: the queue, the page of one
// version and the files behind it. Reading changes nothing. Everything about a submission was written by its author,
// so every text that comes from it is cut and made visible (visible) before a template escapes it.
package review

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/eralde/mndw-authors/internal/clock"
	"github.com/eralde/mndw-authors/internal/jobs"
	"github.com/eralde/mndw-authors/internal/store"
	"github.com/eralde/mndw-authors/internal/web"
)

const (
	queueLimit = 200

	// The longest names and lines of author text a page shows.
	maxName = 80
	maxText = 300
)

// Options is what the review pages need.
type Options struct {
	Store  *store.Store
	Clock  clock.Clock
	Logger *slog.Logger
	Jobs   *jobs.Service
}

// Service owns the review pages.
type Service struct {
	db    *store.Store
	clock clock.Clock
	log   *slog.Logger
	jobs  *jobs.Service
	site  *web.Server
}

// New makes the service.
func New(opts Options) (*Service, error) {
	if opts.Store == nil || opts.Clock == nil || opts.Logger == nil || opts.Jobs == nil {
		return nil, errors.New("review: a store, clock, logger and build queue are required")
	}

	return &Service{db: opts.Store, clock: opts.Clock, log: opts.Logger, jobs: opts.Jobs}, nil
}

// Register adds the pages. Each is for a verified administrator only, the downloads too.
func (s *Service) Register(site *web.Server) {
	s.site = site

	site.Handle("GET /admin/submissions", web.RequireAdmin(http.HandlerFunc(s.getQueue)))
	site.Handle("GET /admin/submissions/{id}", web.RequireAdmin(http.HandlerFunc(s.getPage)))
	site.Handle("GET /admin/submissions/{id}/files/{name}", web.RequireAdmin(http.HandlerFunc(s.getFile)))
}

// visible cuts author text to limit characters and shows what would be invisible or confusing as [U+XXXX]: controls,
// direction marks, zero-width and odd space characters. A text that a person reads is the text that the page holds.
func visible(text string, limit int) string {
	var out strings.Builder

	for n := 0; len(text) > 0; n++ {
		if n == limit {
			out.WriteString("…")

			break
		}

		r, size := utf8.DecodeRuneInString(text)
		text = text[size:]

		switch {
		case r == utf8.RuneError && size <= 1:
			out.WriteString("[invalid UTF-8]")
		case hidden(r):
			fmt.Fprintf(&out, "[U+%04X]", r)
		default:
			out.WriteRune(r)
		}
	}

	return out.String()
}

// hidden says that a character must be spelled out: everything that is not printable, and the characters that print as
// nothing or as blanks although the standard calls them printable (fillers, joiners of variants, the blank braille cell).
func hidden(r rune) bool {
	if r == ' ' {
		return false
	}

	return !unicode.IsPrint(r) || r == 0x2800 || unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) ||
		unicode.Is(unicode.Variation_Selector, r)
}

// record is a submission as the review pages need it.
type record struct {
	id, jobID, accountID int64
	plugin, source       string
	folder, license, tag string
	outcome, checkState  string
	version, level       string
	since                time.Time
	authorName, authorID string
}

const recordColumns = `s.id, s.job_id, s.account_id, s.plugin_name, s.source_url, s.folder, s.license, s.tag,
	COALESCE(s.outcome, ''), s.check_state, s.check_version, s.check_level, COALESCE(j.finished_at, s.created_at),
	COALESCE(a.display_name, ''), COALESCE(a.author_id, '')
	FROM plugin_submissions s JOIN build_jobs j ON j.id = s.job_id LEFT JOIN accounts a ON a.id = s.account_id`

type scanner interface{ Scan(dest ...any) error }

func scanRecord(row scanner) (record, error) {
	var (
		r     record
		since int64
	)

	err := row.Scan(&r.id, &r.jobID, &r.accountID, &r.plugin, &r.source, &r.folder, &r.license, &r.tag, &r.outcome,
		&r.checkState, &r.version, &r.level, &since, &r.authorName, &r.authorID)
	r.since = time.UnixMicro(since).UTC()

	return r, err
}

// Status says why a submission is or is not on the review list.
const (
	statusWaiting  = "waiting"
	statusCanceled = "canceled"
	statusDecided  = "decided"
	statusOther    = "other"
)

func (r record) status() string {
	switch {
	case r.outcome == "canceled":
		return statusCanceled
	case r.checkState == "approved" || r.checkState == "rejected" || r.outcome == "approved" || r.outcome == "rejected":
		return statusDecided
	case r.checkState == "waiting-review" && r.outcome == "":
		return statusWaiting
	}

	return statusOther
}

// age is how long something has waited, in the two largest units.
type age struct{ Days, Hours, Minutes int }

func ageOf(d time.Duration) age {
	d = max(d, 0)

	return age{Days: int(d / (24 * time.Hour)), Hours: int(d / time.Hour % 24), Minutes: int(d / time.Minute % 60)}
}

type queueRow struct {
	ID      int64
	Plugin  string
	Version string
	Level   string
	Author  string
	Wait    age
}

type queueData struct {
	Rows []queueRow
	More bool
}

func (s *Service) getQueue(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.DB().QueryContext(
		r.Context(),
		"SELECT "+recordColumns+" WHERE s.outcome IS NULL AND s.check_state = 'waiting-review' ORDER BY COALESCE(j.finished_at, s.created_at), s.id LIMIT ?",
		queueLimit+1,
	)
	if err != nil {
		s.fail(w, r, "list the submissions to review", err)

		return
	}

	defer func() { _ = rows.Close() }()

	var data queueData

	for rows.Next() {
		rec, scanErr := scanRecord(rows)

		if scanErr != nil {
			s.fail(w, r, "read a submission to review", scanErr)

			return
		}

		data.Rows = append(data.Rows, queueRow{
			ID:      rec.id,
			Plugin:  visible(rec.plugin, maxName),
			Version: visible(rec.version, maxName),
			Level:   visible(rec.level, maxName),
			Author:  visible(rec.authorName, maxName),
			Wait:    ageOf(s.clock.Now().Sub(rec.since)),
		})
	}

	if err = rows.Err(); err != nil {
		s.fail(w, r, "list the submissions to review", err)

		return
	}

	if data.More = len(data.Rows) > queueLimit; data.More {
		data.Rows = data.Rows[:queueLimit]
	}

	s.site.Render(w, r, http.StatusOK, web.View{Name: "admin-queue", TitleKey: "review.queue_title", Data: data})
}

// load reads one submission; a missing one is sql.ErrNoRows.
func (s *Service) load(ctx context.Context, id int64) (record, error) {
	return scanRecord(s.db.DB().QueryRowContext(ctx, "SELECT "+recordColumns+" WHERE s.id = ?", id))
}

// loadByJob reads the submission of a build; a missing one is sql.ErrNoRows.
func (s *Service) loadByJob(ctx context.Context, jobID int64) (record, error) {
	return scanRecord(s.db.DB().QueryRowContext(ctx, "SELECT "+recordColumns+" WHERE s.job_id = ?", jobID))
}

// lastApproved reads the newest approved submission of the same plugin name before this one.
func (s *Service) lastApproved(ctx context.Context, rec record) (record, bool, error) {
	prev, err := scanRecord(s.db.DB().QueryRowContext(
		ctx,
		"SELECT "+recordColumns+" WHERE s.plugin_name = ? AND s.check_state = 'approved' AND s.id <> ? ORDER BY s.id DESC LIMIT 1",
		rec.plugin,
		rec.id,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return record{}, false, nil
	}

	return prev, err == nil, err
}

// fail logs the reason and answers with the plain error page: the page never shows what went wrong.
func (s *Service) fail(w http.ResponseWriter, r *http.Request, action string, err error) {
	account, _ := web.CurrentAccount(r.Context())

	s.log.Error("review: "+action, "account", account.ID, "err", err)
	web.Error(w, r, http.StatusInternalServerError)
}
