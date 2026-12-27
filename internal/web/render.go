package web

import (
	"bytes"
	"net/http"
	"strconv"

	"github.com/eralde/mndw-authors/internal/i18n"
)

// View names a page template and the key of its title.
type View struct {
	Name     string
	TitleKey string
	Data     any
}

// Page is what a template sees.
type Page struct {
	Lang    string
	Title   string
	Account *Account
	CSRF    string
	Data    any
	tr      *i18n.Translator
}

// T returns the text of a key in the page's language.
func (p *Page) T(key string, args ...any) string {
	return p.tr.T(key, args...)
}

// Notice returns the text of a message key, with the words for a time to wait filled in when waitKey is set. Pages that
// refuse a request because of a limit show it.
func (p *Page) Notice(key, waitKey string) string {
	if waitKey == "" {
		return p.tr.T(key)
	}

	return p.tr.T(key, p.tr.T(waitKey))
}

func (s *Server) translator(r *http.Request) *i18n.Translator {
	return s.cfg.Catalog.Translator(i18n.Match(r.Header.Get("Accept-Language")))
}

// Render writes a page with the given status. It renders into a buffer first, so a template error becomes a clean
// 500 and not half a page.
func (s *Server) Render(w http.ResponseWriter, r *http.Request, status int, v View) {
	t, ok := s.pages[v.Name]

	if !ok {
		s.cfg.Logger.Error("render: unknown page", "page", v.Name)
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)

		return
	}

	tr := s.translator(r)
	page := &Page{Lang: tr.Lang(), Title: tr.T(v.TitleKey), Data: v.Data, tr: tr}

	if a, ok := CurrentAccount(r.Context()); ok {
		page.Account = &a
		page.CSRF = a.CSRFToken
	}

	var buf bytes.Buffer

	if err := t.ExecuteTemplate(&buf, "layout", page); err != nil {
		s.cfg.Logger.Error("render: the template failed", "page", v.Name, "err", err)
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)

		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(status)

	_, _ = w.Write(buf.Bytes())
}

// Error writes the error page for a status. The text is fixed per status: it never repeats anything from the
// request or from the error that caused it.
func Error(w http.ResponseWriter, r *http.Request, status int) {
	errorWithKey(w, r, status, "error."+strconv.Itoa(status))
}

func errorWithKey(w http.ResponseWriter, r *http.Request, status int, key string) {
	// The handler may have set headers for the response it meant to send (a download, a cache lifetime); none of
	// them fits an error page.
	h := w.Header()

	h.Del("Content-Disposition")
	h.Del("Content-Encoding")
	h.Del("ETag")
	h.Del("Last-Modified")
	h.Set("Cache-Control", "no-store")

	st := stateOf(r.Context())

	if st == nil || st.server == nil {
		http.Error(w, http.StatusText(status), status)

		return
	}

	s := st.server
	tr := s.translator(r)

	message := tr.T(key)

	if message == key {
		message = tr.T("error.generic")
	}

	s.Render(w, r, status, View{
		Name:     "error",
		TitleKey: "error.title",
		Data:     struct{ Message string }{Message: message},
	})
}
