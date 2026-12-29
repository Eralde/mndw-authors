package review

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"

	"github.com/eralde/mndw-authors/internal/web"
)

// getApprove is the page that asks once more. It is a page of its own, so that a press on "Approve" decides nothing:
// it names the plugin, the version, the author and the commit, repeats the red marks and the count of highlighted
// lines, and carries the commit and the archives it showed back to the decision.
func (s *Service) getApprove(w http.ResponseWriter, r *http.Request) {
	id, ok := submissionID(w, r)

	if !ok {
		return
	}

	rec, data, ok := s.readPage(w, r, id)

	if !ok {
		return
	}

	if data.Status != statusWaiting {
		// Nothing to approve any more: the page of the version says why.
		http.Redirect(w, r, "/admin/submissions/"+strconv.FormatInt(rec.id, 10), http.StatusSeeOther)

		return
	}

	s.site.Render(w, r, http.StatusOK, web.View{Name: "admin-approve", TitleKey: "review.confirm_title", Data: data})
}

func (s *Service) postApprove(w http.ResponseWriter, r *http.Request) {
	s.postDecision(w, r, true)
}

func (s *Service) postReject(w http.ResponseWriter, r *http.Request) {
	s.postDecision(w, r, false)
}

// postDecision takes a decision from a form. What the form carries back (the commit and the archives' hash) is what
// the page showed; a decision is written only when the build still is that. Every refusal shows the page of the
// version again with the reason at the top, and writes nothing.
func (s *Service) postDecision(w http.ResponseWriter, r *http.Request, approve bool) {
	id, ok := submissionID(w, r)

	if !ok {
		return
	}

	if !web.ParseForm(w, r) {
		return
	}

	account, _ := web.CurrentAccount(r.Context())
	d := decision{
		submission: id,
		admin:      account.ID,
		approve:    approve,
		commit:     r.PostForm.Get("commit"),
		archives:   r.PostForm.Get("archives"),
	}

	if !approve {
		typed := r.PostForm.Get("reason")

		var problem reasonProblem

		if d.reason, problem = cleanReason(typed); problem != reasonFine {
			s.showPage(w, r, id, http.StatusBadRequest, problem, typed)

			return
		}
	}

	letter, err := s.decide(r.Context(), d)

	switch {
	case err == nil:
		s.log.Info("review: a version was decided", "submission", id, "admin", account.ID, "decision", decisionWord(approve))
		s.plugins.SendDecision(r.Context(), letter)
		http.Redirect(w, r, "/admin/submissions/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
	case errors.Is(err, errNotAdmin):
		s.log.Warn("review: a decision from an account that is not an administrator", "submission", id, "account", account.ID)
		web.Error(w, r, http.StatusForbidden)
	case errors.Is(err, errChanged):
		s.log.Warn("review: a decision was refused, the version changed", "submission", id, "admin", account.ID)
		s.showPage(w, r, id, http.StatusConflict, reasonProblem{Key: "review.changed"}, d.reason)
	case errors.Is(err, errNotWaiting):
		s.log.Info("review: a decision came too late", "submission", id, "admin", account.ID)
		s.showPage(w, r, id, http.StatusConflict, reasonProblem{Key: "review.too_late"}, "")
	case errors.Is(err, errAuthorBlocked), errors.Is(err, errManifestUnreadable):
		s.log.Warn("review: an approval was refused, the version cannot be approved", "submission", id, "admin", account.ID, "err", err)
		s.showPage(w, r, id, http.StatusConflict, reasonProblem{Key: "review.cannot_approve"}, "")
	case errors.Is(err, sql.ErrNoRows):
		web.Error(w, r, http.StatusNotFound)
	default:
		s.fail(w, r, "decide a version", err)
	}
}

func decisionWord(approve bool) string {
	if approve {
		return outcomeApproved
	}

	return outcomeRejected
}
