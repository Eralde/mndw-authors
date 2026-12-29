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
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"sync"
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

// AccountResolver loads a signed-in account and may refresh or clear its cookie.
type AccountResolver func(w http.ResponseWriter, r *http.Request) (Account, bool, error)

const (
	// CSRFField is the name of the form field that carries a signed-in session's CSRF token.
	CSRFField = "csrf_token"
	// CSRFHeader carries the same token for a request without a form body (a DELETE, or a script's fetch).
	CSRFHeader = "X-CSRF-Token"
)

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
	ResolveAccount AccountResolver
}

// Server is the router with its middleware. Code that adds pages registers routes with Handle.
type Server struct {
	cfg         Config
	mux         *http.ServeMux
	pages       map[string]*template.Template
	crossOrigin *http.CrossOriginProtection
	// proxyWarning makes the warning about a missing X-Forwarded-For header appear once, not once per request.
	proxyWarning sync.Once
}

// New builds the server with the routes of the skeleton: the start page, /healthz and /static/.
func New(cfg Config) (*Server, error) {
	pages, err := parsePages()
	if err != nil {
		return nil, err
	}

	s := &Server{
		cfg:         cfg,
		mux:         http.NewServeMux(),
		pages:       pages,
		crossOrigin: http.NewCrossOriginProtection(),
	}

	s.Handle("GET /{$}", http.HandlerFunc(s.home))
	s.Handle("GET /healthz", http.HandlerFunc(s.healthz))
	s.Handle("GET /static/", staticFiles())
	s.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Error(w, r, http.StatusNotFound)
	}))

	return s, nil
}

// Handle registers a route. The request log names the route by its pattern, so a token in a path (a pattern such
// as "GET /create/{token}") never reaches the log.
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

	h = s.csrf(h)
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

// csrf is the one place that guards every request that changes state, whatever route it reaches. A route cannot
// opt out by being new: the check runs before the router.
//
//   - Every request that is not GET, HEAD or OPTIONS must pass http.CrossOriginProtection: a browser that sends
//     Sec-Fetch-Site or Origin must say "same origin" (or "none"). That is all that protects /login and /signup,
//     which have no session yet, from a form on another site. Requests without either header (curl, tests) pass.
//   - Behind a reverse proxy the proxy must pass the Host header on, or Origin can never match it.
//   - A signed-in request also needs the session's own token, in the "csrf_token" form field or the X-CSRF-Token
//     header. Go reads a form body only for POST, PUT and PATCH, so a DELETE needs the header.
//
// The one exception is the publish API under /api/publish/: it is used with a bearer token and never with a cookie,
// so a request that carries "Authorization: Bearer" there skips both checks. Without the header it is checked like
// any other. A handler under that path must use the token alone: the session cookie is still read there, so it
// must not call CurrentAccount.
func (s *Server) csrf(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isSafeMethod(r.Method) || isBearerPublish(r) {
			next.ServeHTTP(w, r)

			return
		}

		if err := s.crossOrigin.Check(r); err != nil {
			Error(w, r, http.StatusForbidden)

			return
		}

		if account, ok := CurrentAccount(r.Context()); ok {
			token := r.Header.Get(CSRFHeader)

			if token == "" {
				if !ParseForm(w, r) {
					return
				}

				token = r.PostForm.Get(CSRFField)
			}

			// An account without a token (a bug elsewhere) must never match an empty form field.
			if account.CSRFToken == "" || subtle.ConstantTimeCompare([]byte(token), []byte(account.CSRFToken)) != 1 {
				errorWithKey(w, r, http.StatusForbidden, "error.403.stale")

				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

func isSafeMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

func isBearerPublish(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, "/api/publish/") && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ")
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

// sharedParts holds blocks that more than one page shows, so that they cannot differ.
const sharedParts = "parts.html"

// parsePages builds one template set per page: the shared layout and parts plus the page's own "content" block.
func parsePages() (map[string]*template.Template, error) {
	entries, err := fs.ReadDir(templates.FS, ".")
	if err != nil {
		return nil, fmt.Errorf("read the templates: %w", err)
	}

	pages := map[string]*template.Template{}

	for _, e := range entries {
		name := e.Name()

		if name == "layout.html" || name == sharedParts || path.Ext(name) != ".html" {
			continue
		}

		t, err := template.ParseFS(templates.FS, "layout.html", sharedParts, name)
		if err != nil {
			return nil, fmt.Errorf("parse the %s template: %w", name, err)
		}

		pages[strings.TrimSuffix(name, ".html")] = t
	}

	return pages, nil
}
