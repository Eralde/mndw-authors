package plugins

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/eralde/mndw-authors/internal/web"
)

// Register adds the plugin pages to the web server.
func (s *Service) Register(site *web.Server) {
	s.site = site

	site.Handle("GET /plugins", web.RequireAccount(http.HandlerFunc(s.getList)))
	site.Handle("GET /plugins/new", web.RequireAccount(http.HandlerFunc(s.getNew)))
	site.Handle("POST /plugins", web.RequireAccount(http.HandlerFunc(s.postNew)))
	site.Handle("GET /plugins/{id}", web.RequireAccount(http.HandlerFunc(s.getPlugin)))
	site.Handle("POST /plugins/{id}", web.RequireAccount(http.HandlerFunc(s.postPlugin)))
	site.Handle("POST /plugins/{id}/release", web.RequireAccount(http.HandlerFunc(s.postRelease)))

	s.registerSubmissions(site)
}

type formData struct {
	ID               int64
	Name             string
	SourceURL        string
	Folder           string
	License          string
	NameErrorKey     string
	SourceErrorKey   string
	FolderErrorKey   string
	LicenseErrorKey  string
	MessageKey       string
	LimitReached     bool
	MaxRegistrations int
	Licenses         []string
	Plugins          []Plugin
	Plugin           Plugin
	IsNew            bool

	// The part of the plugin page that submits and lists versions.
	Tag               string
	TagErrorKey       string
	SubmitMessageKey  string
	BuildsOn          bool
	SubmissionsPerDay int
	Submissions       []SubmissionRow
	OpenSubmission    *SubmissionRow
}

func (s *Service) getList(w http.ResponseWriter, r *http.Request) {
	account, _ := web.CurrentAccount(r.Context())

	plugins, err := s.list(r.Context(), account.ID)
	if err != nil {
		s.fail(w, r, account.ID, "list plugin registrations", err)

		return
	}

	s.render(w, r, http.StatusOK, "plugins", "plugins.title", formData{Plugins: plugins})
}

func (s *Service) getNew(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "plugin-new", "plugins.new_title", formData{IsNew: true})
}

func (s *Service) postNew(w http.ResponseWriter, r *http.Request) {
	if !web.ParseForm(w, r) {
		return
	}

	account, _ := web.CurrentAccount(r.Context())
	form := readForm(r)

	id, err := s.create(r.Context(), account.ID, form.Name, form.SourceURL, form.Folder, form.License)
	if err != nil {
		s.registrationFailed(w, r, account.ID, form, err)

		return
	}

	http.Redirect(w, r, "/plugins/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

// ownPlugin reads the plugin of the path for the signed-in account. A missing id and another account's id answer
// alike: not found.
func (s *Service) ownPlugin(w http.ResponseWriter, r *http.Request, accountID int64) (Plugin, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		web.Error(w, r, http.StatusNotFound)

		return Plugin{}, false
	}

	plugin, err := s.get(r.Context(), accountID, id)
	if errors.Is(err, ErrNotFound) {
		web.Error(w, r, http.StatusNotFound)

		return Plugin{}, false
	}

	if err != nil {
		s.fail(w, r, accountID, "read plugin registration", err)

		return Plugin{}, false
	}

	return plugin, true
}

func pluginForm(plugin Plugin) formData {
	return formData{
		ID:        plugin.ID,
		SourceURL: plugin.SourceURL,
		Folder:    plugin.Folder,
		License:   plugin.License,
		Plugin:    plugin,
	}
}

func (s *Service) getPlugin(w http.ResponseWriter, r *http.Request) {
	account, _ := web.CurrentAccount(r.Context())

	plugin, ok := s.ownPlugin(w, r, account.ID)

	if !ok {
		return
	}

	s.render(w, r, http.StatusOK, "plugin", "plugins.plugin_title", pluginForm(plugin))
}

func (s *Service) postPlugin(w http.ResponseWriter, r *http.Request) {
	if !web.ParseForm(w, r) {
		return
	}

	account, _ := web.CurrentAccount(r.Context())

	plugin, ok := s.ownPlugin(w, r, account.ID)

	if !ok {
		return
	}

	form := readForm(r)
	form.ID = plugin.ID
	form.Plugin = plugin

	if err := s.update(r.Context(), account.ID, plugin.ID, form.SourceURL, form.Folder, form.License); err != nil {
		s.registrationFailed(w, r, account.ID, form, err)

		return
	}

	http.Redirect(w, r, "/plugins/"+strconv.FormatInt(plugin.ID, 10), http.StatusSeeOther)
}

func (s *Service) postRelease(w http.ResponseWriter, r *http.Request) {
	account, _ := web.CurrentAccount(r.Context())

	plugin, ok := s.ownPlugin(w, r, account.ID)

	if !ok {
		return
	}

	err := s.release(r.Context(), account.ID, plugin.ID)

	switch {
	case errors.Is(err, ErrNotFound):
		web.Error(w, r, http.StatusNotFound)
	case errors.Is(err, ErrNameApproved):
		// Once a version is approved the name is part of the public index, and freeing it would let another account
		// publish under it.
		form := pluginForm(plugin)
		form.MessageKey = "plugins.release_approved"

		s.render(w, r, http.StatusConflict, "plugin", "plugins.plugin_title", form)
	case errors.Is(err, ErrSubmissionOpen):
		// A build is using the name; it would lose it half way.
		form := pluginForm(plugin)
		form.MessageKey = "plugins.release_open"

		s.render(w, r, http.StatusConflict, "plugin", "plugins.plugin_title", form)
	case err != nil:
		s.fail(w, r, account.ID, "release plugin registration", err)
	default:
		http.Redirect(w, r, "/plugins", http.StatusSeeOther)
	}
}

// readForm reads the typed values. Spaces around the name and the address are not part of them (a pasted value often
// carries some); the folder keeps them, because validation refuses them there.
func readForm(r *http.Request) formData {
	return formData{
		Name:      strings.TrimSpace(r.PostForm.Get("name")),
		SourceURL: strings.TrimSpace(r.PostForm.Get("source_url")),
		Folder:    r.PostForm.Get("folder"),
		License:   r.PostForm.Get("license"),
		IsNew:     r.URL.Path == "/plugins",
	}
}

// registrationFailed shows every field error at once, each at its field, with the typed values kept.
func (s *Service) registrationFailed(w http.ResponseWriter, r *http.Request, accountID int64, form formData, err error) {
	if errors.Is(err, ErrNotFound) {
		web.Error(w, r, http.StatusNotFound)

		return
	}

	if errors.Is(err, ErrRegistrationLimit) {
		form.LimitReached = true
		form.IsNew = true

		s.render(w, r, http.StatusTooManyRequests, "plugin-new", "plugins.new_title", form)

		return
	}

	for _, field := range []struct {
		key  *string
		errs map[error]string
	}{
		{&form.NameErrorKey, map[error]string{
			ErrNameInvalid:   "plugins.name_invalid",
			ErrNameTaken:     "plugins.name_taken",
			ErrNameReserved:  "plugins.name_reserved",
			ErrNameBuiltin:   "plugins.name_builtin",
			ErrNameLookalike: "plugins.name_lookalike",
		}},
		{&form.SourceErrorKey, map[error]string{ErrSourceInvalid: "plugins.source_invalid"}},
		{&form.FolderErrorKey, map[error]string{ErrFolderInvalid: "plugins.folder_invalid"}},
		{&form.LicenseErrorKey, map[error]string{ErrLicenseInvalid: "plugins.license_invalid"}},
	} {
		for target, key := range field.errs {
			if errors.Is(err, target) {
				*field.key = key
			}
		}
	}

	if form.NameErrorKey == "" && form.SourceErrorKey == "" && form.FolderErrorKey == "" && form.LicenseErrorKey == "" {
		s.fail(w, r, accountID, "save plugin registration", err)

		return
	}

	if form.IsNew {
		s.render(w, r, http.StatusBadRequest, "plugin-new", "plugins.new_title", form)

		return
	}

	s.render(w, r, http.StatusBadRequest, "plugin", "plugins.plugin_title", form)
}

func (s *Service) render(w http.ResponseWriter, r *http.Request, status int, name, title string, data formData) {
	data.Licenses = licenses
	data.MaxRegistrations = maxRegistrations

	if name == "plugin" {
		s.fillSubmissions(r, &data)
	}

	s.site.Render(w, r, status, web.View{Name: name, TitleKey: title, Data: data})
}

func (s *Service) fail(w http.ResponseWriter, r *http.Request, accountID int64, action string, err error) {
	s.log.Error(action, "account", accountID, "err", err)
	web.Error(w, r, http.StatusInternalServerError)
}
