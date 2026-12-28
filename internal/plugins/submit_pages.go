package plugins

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/eralde/mndw-authors/internal/i18n"
	"github.com/eralde/mndw-authors/internal/jobs"
	"github.com/eralde/mndw-authors/internal/web"
)

// refreshSeconds is how often the page of a build that is going on reloads itself. The service has no script, and a
// reload shows the new state without one. It is not shorter because a reload can take the focus from the cancel button.
const refreshSeconds = 30

// tagProblemKeys are the texts of the reasons a tag is refused, in the order the rules are tried.
var tagProblemKeys = map[jobs.TagProblem]string{
	jobs.TagEmpty:      "submission.tag_empty",
	jobs.TagTooLong:    "submission.tag_too_long",
	jobs.TagStart:      "submission.tag_start",
	jobs.TagCharacters: "submission.tag_characters",
	jobs.TagShape:      "submission.tag_shape",
}

type submissionData struct {
	Submission     Submission
	RefreshSeconds int
}

func (s *Service) registerSubmissions(site *web.Server) {
	site.Handle("POST /plugins/{id}/submissions", web.RequireAccount(http.HandlerFunc(s.postSubmit)))
	site.Handle("GET /plugins/{id}/submissions/{n}", web.RequireAccount(http.HandlerFunc(s.getSubmission)))
	site.Handle("POST /plugins/{id}/submissions/{n}/cancel", web.RequireAccount(http.HandlerFunc(s.postCancel)))
}

// fillSubmissions adds what the plugin page shows about builds: the form's availability and the newest submissions.
func (s *Service) fillSubmissions(r *http.Request, data *formData) {
	data.BuildsOn = s.builds
	data.SubmissionsPerDay = s.perDay

	if data.Plugin.ID == 0 {
		return
	}

	list, err := s.listSubmissions(r.Context(), data.Plugin.ID)
	if err != nil {
		s.log.Error("list submissions", "plugin", data.Plugin.ID, "err", err)

		return
	}

	data.Submissions = list

	for _, row := range list {
		if row.State.Open() {
			open := row
			data.OpenSubmission = &open
		}
	}
}

func (s *Service) postSubmit(w http.ResponseWriter, r *http.Request) {
	if !web.ParseForm(w, r) {
		return
	}

	account, _ := web.CurrentAccount(r.Context())

	plugin, ok := s.ownPlugin(w, r, account.ID)

	if !ok {
		return
	}

	form := pluginForm(plugin)
	form.Tag = strings.TrimSpace(r.PostForm.Get("tag"))

	id, err := s.submit(r.Context(), account.ID, plugin.ID, form.Tag, i18n.Match(r.Header.Get("Accept-Language")))
	if err == nil {
		http.Redirect(w, r, s.pagePath(plugin.ID, id), http.StatusSeeOther)

		return
	}

	var tagErr *jobs.TagError

	switch {
	case errors.Is(err, ErrNotFound):
		web.Error(w, r, http.StatusNotFound)

		return
	case errors.As(err, &tagErr):
		form.TagErrorKey = tagProblemKeys[tagErr.Problem]

		s.render(w, r, http.StatusBadRequest, "plugin", "plugins.plugin_title", form)

		return
	}

	for _, refusal := range []struct {
		err    error
		status int
		key    string
	}{
		{ErrBuildsOff, http.StatusServiceUnavailable, ""},
		{ErrSubmissionOpen, http.StatusConflict, "submission.open_exists"},
		{ErrTagUsed, http.StatusConflict, "submission.tag_used"},
		{ErrDailyLimit, http.StatusTooManyRequests, "submission.daily_limit"},
		{jobs.ErrQueueFull, http.StatusServiceUnavailable, "submission.queue_full"},
	} {
		if errors.Is(err, refusal.err) {
			form.SubmitMessageKey = refusal.key

			s.render(w, r, refusal.status, "plugin", "plugins.plugin_title", form)

			return
		}
	}

	s.fail(w, r, account.ID, "submit a version", err)
}

func (s *Service) pagePath(pluginID, id int64) string {
	return "/plugins/" + strconv.FormatInt(pluginID, 10) + "/submissions/" + strconv.FormatInt(id, 10)
}

// pathNumbers reads the plugin and submission numbers of the path; a bad one answers not found.
func pathNumbers(w http.ResponseWriter, r *http.Request) (int64, int64, bool) {
	pluginID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	id, idErr := strconv.ParseInt(r.PathValue("n"), 10, 64)

	if err != nil || idErr != nil || pluginID <= 0 || id <= 0 {
		web.Error(w, r, http.StatusNotFound)

		return 0, 0, false
	}

	return pluginID, id, true
}

func (s *Service) getSubmission(w http.ResponseWriter, r *http.Request) {
	account, _ := web.CurrentAccount(r.Context())

	pluginID, id, ok := pathNumbers(w, r)

	if !ok {
		return
	}

	sub, err := s.submission(r.Context(), account.ID, pluginID, id)
	if errors.Is(err, ErrNotFound) {
		web.Error(w, r, http.StatusNotFound)

		return
	}

	if err != nil {
		s.fail(w, r, account.ID, "read a submission", err)

		return
	}

	s.renderSubmission(w, r, http.StatusOK, sub)
}

func (s *Service) renderSubmission(w http.ResponseWriter, r *http.Request, status int, sub Submission) {
	data := submissionData{Submission: sub}

	if sub.State.Live() {
		data.RefreshSeconds = refreshSeconds
	}

	s.site.Render(w, r, status, web.View{Name: "submission", TitleKey: "submission.title", Data: data})
}

func (s *Service) postCancel(w http.ResponseWriter, r *http.Request) {
	account, _ := web.CurrentAccount(r.Context())

	pluginID, id, ok := pathNumbers(w, r)

	if !ok {
		return
	}

	if err := s.cancel(r.Context(), account.ID, pluginID, id); err != nil {
		if errors.Is(err, ErrNotFound) {
			web.Error(w, r, http.StatusNotFound)

			return
		}

		s.fail(w, r, account.ID, "cancel a submission", err)

		return
	}

	http.Redirect(w, r, s.pagePath(pluginID, id), http.StatusSeeOther)
}
