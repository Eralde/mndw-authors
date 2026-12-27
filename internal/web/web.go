// Package web is the service's HTTP layer: router, middleware, pages and the accessors that page code uses.
//
// The middleware runs in this order, outermost first (see Handler):
//
//  1. security headers: outermost, so that no layer can answer before they are set (the 421 of the host check,
//     the 413 of the body cap, redirects) and the error page after a panic inherits them;
//  2. request log: around everything below it, so it sees the final status, including the one the panic
//     recovery writes; it logs the route (never the path, the query string or the body);
//  3. host check (development mode only): a request addressed to anything but the local machine is refused
//     before any other layer or handler sees it;
//  4. panic recovery: below the log and above the code that can panic, so a panic becomes the 500 page and a
//     log line and never reaches the connection;
//  5. body cap: before anything reads the body;
//  6. account lookup: the hook that the session code fills;
//  7. the router.
package web

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/eralde/mndw-authors/internal/i18n"
	"github.com/eralde/mndw-authors/static"
	"github.com/eralde/mndw-authors/templates"
)

const healthTimeout = 2 * time.Second

// Pinger is what /healthz asks about the database.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Config is what the server needs from outside.
type Config struct {
	Logger  *slog.Logger
	Catalog *i18n.Catalog
	// Database is checked by /healthz.
	Database Pinger
	// LocalOnly answers only requests addressed to localhost, 127.0.0.1 or [::1] (any port) and refuses the
	// rest with 421. Development mode sets it: behind a reverse proxy on the same machine the peer address is
	// loopback for everyone, so the address of the request is the only thing that tells a developer's browser from
	// the public. There is no way to widen the list.
	LocalOnly bool
	// MaxBodyBytes caps a request body; a larger body gets 413.
	MaxBodyBytes int64
	// ResolveAccount finds the signed-in account of a request, for example from its session cookie. Nil means
	// nobody is ever signed in. It may write to the response (a refreshed or cleared cookie). An error is a
	// failure of the lookup, answered with 500: it never means "signed out". The session code provides the lookup
	// and the admin flag.
	ResolveAccount func(w http.ResponseWriter, r *http.Request) (Account, bool, error)
}

// Server is the router with its middleware. Code that adds pages registers routes with Handle.
type Server struct {
	cfg   Config
	mux   *http.ServeMux
	pages map[string]*template.Template
}

// New builds the server with the routes of the skeleton: the start page, /healthz and /static/.
func New(cfg Config) (*Server, error) {
	pages, err := parsePages()
	if err != nil {
		return nil, err
	}

	s := &Server{cfg: cfg, mux: http.NewServeMux(), pages: pages}

	s.Handle("GET /{$}", http.HandlerFunc(s.home))
	s.Handle("GET /healthz", http.HandlerFunc(s.healthz))
	s.Handle("GET /static/", staticFiles())
	s.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Error(w, r, http.StatusNotFound)
	}))

	return s, nil
}

// Handle registers a route. The request log names the route by its pattern, so a token in a path (a pattern such
// as "GET /confirm/{token}") never reaches the log.
func (s *Server) Handle(pattern string, h http.Handler) {
	s.mux.Handle(pattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if st := stateOf(r.Context()); st != nil {
			st.route = pattern
		}

		h.ServeHTTP(w, r)
	}))
}

// HandleFunc is Handle for a function.
func (s *Server) HandleFunc(pattern string, h http.HandlerFunc) {
	s.Handle(pattern, h)
}

// Handler returns the router wrapped in the middleware.
func (s *Server) Handler() http.Handler {
	var h http.Handler = s.mux

	h = s.authenticate(h)
	h = s.bodyLimit(h)
	h = s.recoverer(h)

	if s.cfg.LocalOnly {
		h = localOnly(h)
	}

	h = s.requestLog(h)
	h = securityHeaders(h)

	return h
}

func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	s.Render(w, r, http.StatusOK, View{Name: "home", TitleKey: "home.title"})
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), healthTimeout)

	defer cancel()

	status, body := http.StatusOK, map[string]string{"status": "ok", "database": "ok"}

	if err := s.cfg.Database.Ping(ctx); err != nil {
		s.cfg.Logger.Error("health check: the database does not answer", "err", err)

		status, body = http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "database": "error"}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	_ = json.NewEncoder(w).Encode(body)
}

// ParseForm reads the request's form. When it cannot, it writes the error page (413 for a body over the cap,
// 400 otherwise) and returns false; the handler then just returns.
func ParseForm(w http.ResponseWriter, r *http.Request) bool {
	err := r.ParseForm()
	if err == nil {
		return true
	}

	if isTooLarge(err) {
		Error(w, r, http.StatusRequestEntityTooLarge)
	} else {
		Error(w, r, http.StatusBadRequest)
	}

	return false
}

// staticFiles serves /static/ from the embedded files, one hour of caching, and no directory listing.
func staticFiles() http.Handler {
	files := http.StripPrefix("/static/", http.FileServerFS(static.FS))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") {
			Error(w, r, http.StatusNotFound)

			return
		}

		w.Header().Set("Cache-Control", "public, max-age=3600")
		files.ServeHTTP(w, r)
	})
}

// parsePages builds one template set per page: the shared layout plus the page's own "content" block.
func parsePages() (map[string]*template.Template, error) {
	entries, err := fs.ReadDir(templates.FS, ".")
	if err != nil {
		return nil, fmt.Errorf("read the templates: %w", err)
	}

	pages := map[string]*template.Template{}

	for _, e := range entries {
		name := e.Name()

		if name == "layout.html" || path.Ext(name) != ".html" {
			continue
		}

		t, err := template.ParseFS(templates.FS, "layout.html", name)
		if err != nil {
			return nil, fmt.Errorf("parse the %s template: %w", name, err)
		}

		pages[strings.TrimSuffix(name, ".html")] = t
	}

	return pages, nil
}
