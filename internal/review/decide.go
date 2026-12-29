package review

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/eralde/mndw-authors/internal/plugins"
)

const (
	outcomeApproved = "approved"
	outcomeRejected = "rejected"

	// maxReason is the longest reason a rejection may give, in characters.
	maxReason = 2000
)

var (
	// errNotWaiting says that the submission no longer waits for review: somebody decided it, or the author canceled it.
	errNotWaiting = errors.New("the submission does not wait for review")
	// errChanged says that the commit or the archives are not the ones the administrator saw.
	errChanged = errors.New("the commit or the archives changed since the page was shown")
	// errNotAdmin says that the account of the request is no longer an administrator.
	errNotAdmin = errors.New("the account is not an administrator")
	// errAuthorBlocked says that an approval was asked for a version of a blocked account. A rejection is still fine.
	errAuthorBlocked = errors.New("the author's account is blocked")
	// errManifestUnreadable says that an approval was asked for a version whose manifest cannot be read: nobody saw what
	// it asks for.
	errManifestUnreadable = errors.New("the manifest cannot be read")
)

// reasonProblem is why a reason is refused; its value is the key of the text that says so. For a character that cannot be
// seen the problem also names the character and its line.
type reasonProblem struct {
	Key  string
	Char rune
	Line int
}

var (
	reasonFine   = reasonProblem{}
	reasonLength = reasonProblem{Key: "review.reason_needed"}
)

// cleanReason is the reason as it is stored and sent: line ends made one kind, spaces of other widths (a no-break space
// comes with a paste) made plain spaces, and the ends trimmed. A reason has 1 to maxReason characters and nothing that
// cannot be seen (a tab and a new line are fine): the author reads it as plain text and the letter carries it as is.
func cleanReason(text string) (string, reasonProblem) {
	text = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Zs, r) {
			return ' '
		}

		return r
	}, strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text))
	text = strings.TrimSpace(text)

	if n := utf8.RuneCountInString(text); n == 0 || n > maxReason {
		return "", reasonLength
	}

	line := 1

	for _, r := range text {
		switch {
		case r == '\n':
			line++
		case r != '\t' && (hidden(r) || r == utf8.RuneError):
			return "", reasonProblem{Key: "review.reason_hidden", Char: r, Line: line}
		}
	}

	return text, reasonFine
}

// queryer is a database or a transaction.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// archivesHash is one value for the archives of a build: their targets and checksums. The page carries it in its
// forms, and a decision is taken only when the build still has the same archives. A decision keeps it
// (decision_hash). The step that publishes must refuse a version whose archive rows no longer give the hash of its
// decision, and one whose bytes on disk no longer give the checksums of the rows: the hash binds the rows, only the
// publishing step can bind the files.
func archivesHash(ctx context.Context, q queryer, jobID int64) (string, error) {
	rows, err := q.QueryContext(ctx, "SELECT target, sha256 FROM build_archives WHERE job_id = ? ORDER BY target", jobID)
	if err != nil {
		return "", err
	}

	defer func() { _ = rows.Close() }()

	sum := sha256.New()

	for rows.Next() {
		var target, hash string

		if err = rows.Scan(&target, &hash); err != nil {
			return "", err
		}

		// A hash.Hash never fails to write.
		_, _ = fmt.Fprintf(sum, "%d:%s\n%d:%s\n", len(target), target, len(hash), hash)
	}

	if err = rows.Err(); err != nil {
		return "", err
	}

	return hex.EncodeToString(sum.Sum(nil)), nil
}

// decision is what an administrator pressed and what the page showed when they did.
type decision struct {
	submission int64
	admin      int64
	approve    bool
	reason     string
	commit     string
	archives   string
	// readJob is the build whose manifest was read for an approval, before the transaction: the files are not part of it,
	// and the transaction checks that the submission still is that build.
	readJob int64
}

// decide writes one decision. The transaction takes the write lock first, so what it reads is what its one
// conditional UPDATE then changes; the UPDATE still names every condition, so a statement that lost to another
// decision or to the author's cancel changes nothing and says so. The name of an approved plugin becomes the author's
// in the same transaction. The returned letter is for the caller to send after the commit.
func (s *Service) decide(ctx context.Context, d decision) (plugins.Decision, error) {
	if d.approve {
		// Nobody has seen what a version asks for when its manifest cannot be read, so it is not approved. The entry of a
		// finished build never changes.
		err := s.db.DB().QueryRowContext(ctx, "SELECT job_id FROM plugin_submissions WHERE id = ?", d.submission).Scan(&d.readJob)
		if err != nil {
			return plugins.Decision{}, fmt.Errorf("review: read the build to decide: %w", err)
		}

		if _, err = s.manifestOf(ctx, d.readJob); err != nil {
			return plugins.Decision{}, errManifestUnreadable
		}
	}

	tx, err := s.db.DB().BeginTx(ctx, nil)
	if err != nil {
		return plugins.Decision{}, fmt.Errorf("review: begin a decision: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	letter, err := s.decideIn(ctx, tx, d)
	if err != nil {
		return plugins.Decision{}, err
	}

	if err = tx.Commit(); err != nil {
		return plugins.Decision{}, fmt.Errorf("review: commit a decision: %w", err)
	}

	return letter, nil
}

func (s *Service) decideIn(ctx context.Context, tx *sql.Tx, d decision) (plugins.Decision, error) {
	var admin int

	err := tx.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM accounts WHERE id = ? AND is_admin = 1 AND is_blocked = 0 AND email_key IS NOT NULL",
		d.admin,
	).Scan(&admin)
	if err != nil {
		return plugins.Decision{}, fmt.Errorf("review: check the administrator: %w", err)
	}

	if admin != 1 {
		return plugins.Decision{}, errNotAdmin
	}

	var (
		letter       = plugins.Decision{ID: d.submission, Approved: d.approve, Reason: d.reason}
		registration sql.NullInt64
		jobID        int64
		commit       string
		waiting      bool
		blocked      bool
	)

	err = tx.QueryRowContext(
		ctx,
		`SELECT s.account_id, s.registration_id, s.lang, s.plugin_name, s.tag, s.check_version, s.job_id, j.commit_sha,
			s.outcome IS NULL AND s.check_state = 'waiting-review',
			COALESCE((SELECT is_blocked = 1 FROM accounts WHERE id = s.account_id), 0)
		FROM plugin_submissions s JOIN build_jobs j ON j.id = s.job_id WHERE s.id = ?`,
		d.submission,
	).Scan(&letter.AccountID, &registration, &letter.Lang, &letter.Name, &letter.Tag, &letter.Version, &jobID, &commit, &waiting, &blocked)
	if err != nil {
		// A missing submission reads as the one that is gone: the page of it answers not found.
		return plugins.Decision{}, fmt.Errorf("review: read the submission to decide: %w", err)
	}

	if !waiting {
		return plugins.Decision{}, errNotWaiting
	}

	hash, err := archivesHash(ctx, tx, jobID)
	if err != nil {
		return plugins.Decision{}, fmt.Errorf("review: read the archives to decide: %w", err)
	}

	if commit != d.commit || hash != d.archives {
		return plugins.Decision{}, errChanged
	}

	if d.approve && blocked {
		return plugins.Decision{}, errAuthorBlocked
	}

	if d.approve && jobID != d.readJob {
		return plugins.Decision{}, errChanged
	}

	if !registration.Valid {
		return plugins.Decision{}, errors.New("review: the submission to decide has no registration")
	}

	letter.PluginID = registration.Int64

	if d.approve {
		if err = s.plugins.MarkApprovedIn(ctx, tx, registration.Int64); err != nil {
			return plugins.Decision{}, fmt.Errorf("review: keep the name of an approved plugin: %w", err)
		}
	}

	outcome := outcomeRejected

	if d.approve {
		outcome = outcomeApproved
	}

	result, err := tx.ExecContext(
		ctx,
		`UPDATE plugin_submissions SET outcome = ?, check_state = ?, closed_at = ?, decided_by = ?, decision_reason = ?,
			decision_hash = ?
		WHERE id = ? AND outcome IS NULL AND check_state = 'waiting-review'`,
		outcome,
		outcome,
		s.clock.Now().UTC().UnixMicro(),
		d.admin,
		d.reason,
		hash,
		d.submission,
	)
	if err != nil {
		return plugins.Decision{}, fmt.Errorf("review: write a decision: %w", err)
	}

	if changed, rowsErr := result.RowsAffected(); rowsErr != nil || changed != 1 {
		return plugins.Decision{}, errNotWaiting
	}

	return letter, nil
}
