package plugins

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/eralde/mndw-authors/internal/jobs"
	"github.com/eralde/mndw-authors/internal/mail"
)

// Four letters go out about a submission, all to the address the account has now, both in the language of the page
// the submission was made from, both built from texts of the catalog and from values the service checked itself: the
// plugin name, the tag, the address and the fixed text of a failure code. Nothing a build printed is in a letter.
//
//   - When a version is submitted: an account that is taken over shows itself here, because the person who owns the
//     address gets a letter for something they did not do. It holds the way to cancel and the way to a new password.
//   - When a build fails, once: the reason, and what to do. A build that succeeds sends none here (the submission is
//     not at its end); a build the author canceled sends none.
//   - When an administrator approves or rejects the version, once each: the reason of a rejection is the one text of a
//     person in a letter, and it is the administrator's.

// emailOf is the address of an account, or empty when the account has none (a deleted one).
func (s *Service) emailOf(ctx context.Context, accountID int64) string {
	var email sql.NullString

	err := s.db.DB().QueryRowContext(ctx, "SELECT email FROM accounts WHERE id = ?", accountID).Scan(&email)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.log.Error("read the address for a letter", "account", accountID, "err", err)
	}

	return email.String
}

// send hands a letter to the sender after the answer; a service with no sender sends none.
func (s *Service) send(ctx context.Context, kind string, accountID int64, lang, subjectKey, textKey string, args ...any) {
	if s.letters == nil || s.catalog == nil {
		return
	}

	// The request that made the submission may be over (a client that closes the connection at once is exactly the
	// taken-over account the notice is for), and a letter is not the request's to cancel.
	to := s.emailOf(context.WithoutCancel(ctx), accountID)

	if to == "" {
		return
	}

	tr := s.catalog.Translator(lang)

	s.letters(kind, accountID, mail.Message{
		To:      to,
		Subject: tr.T(subjectKey),
		Text:    tr.T(textKey, args...) + "\n\n" + tr.T("letter.signature") + "\n",
	})
}

func (s *Service) submissionURL(pluginID, id int64) string {
	return s.baseURL + "/plugins/" + strconv.FormatInt(pluginID, 10) + "/submissions/" + strconv.FormatInt(id, 10)
}

func (s *Service) sendSubmitted(ctx context.Context, accountID, id int64, plugin Plugin, tag, lang string) {
	s.send(ctx, "submission", accountID, lang, "letter.submitted.subject", "letter.submitted.first",
		plugin.Name, tag, plugin.SourceURL, timeLabel(s.clock.Now()), s.submissionURL(plugin.ID, id), s.baseURL+"/reset")
}

// sendEnded sends the letter of every failed submission in the list.
func (s *Service) sendEnded(ctx context.Context, list []ended) {
	if s.catalog == nil {
		return
	}

	for _, e := range list {
		if e.Outcome != outcomeFailed {
			continue
		}

		tr := s.catalog.Translator(e.Lang)

		subjectKey := "letter.failed.subject"
		textKey := "letter.failed.first"
		kind := "build failed"

		if checkCode(e.Code) {
			subjectKey = "letter.check-failed.subject"
			textKey = "letter.check-failed.first"
			kind = "check failed"
		}

		s.send(ctx, kind, e.AccountID, e.Lang, subjectKey, textKey,
			e.Tag, e.Name, tr.T(codeKey(e.Code)), s.submissionURL(e.PluginID, e.ID))
	}
}

// codeKey is the catalog key of the text of a failure code.
func codeKey(code jobs.Code) string {
	return "submission.code." + string(code)
}

// Decision is what the letter of an administrator's decision says. Version and Tag are values the service checked.
type Decision struct {
	ID        int64
	PluginID  int64
	AccountID int64
	Lang      string
	Name      string
	Version   string
	Tag       string
	Approved  bool
	Reason    string
}

// SendDecision hands the letter of a decision to the sender. The review package calls it once its transaction has
// committed, so a letter always follows a decision that exists, and the decision is never undone by a letter.
func (s *Service) SendDecision(ctx context.Context, d Decision) {
	if d.Approved {
		s.send(ctx, "version approved", d.AccountID, d.Lang, "letter.approved.subject", "letter.approved.first",
			d.Version, d.Name, s.submissionURL(d.PluginID, d.ID))

		return
	}

	s.send(ctx, "version rejected", d.AccountID, d.Lang, "letter.rejected.subject", "letter.rejected.first",
		d.Version, d.Tag, d.Name, quoted(d.Reason), s.submissionURL(d.PluginID, d.ID))
}

// quoted puts "> " before every line of an administrator's reason, so that the letter shows where the reason ends and
// the service's own words begin again.
func quoted(text string) string {
	lines := strings.Split(text, "\n")

	for i, line := range lines {
		lines[i] = strings.TrimRight("> "+line, " ")
	}

	return strings.Join(lines, "\n")
}
