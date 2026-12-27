// Package webtest builds a running server for the tests of every package that adds pages: a real SQLite database
// in a temporary folder, a fake clock, the development outbox and a signed-in account that needs no session code.
package webtest

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/clock"
	"github.com/eralde/mndw-authors/internal/i18n"
	"github.com/eralde/mndw-authors/internal/mail"
	"github.com/eralde/mndw-authors/internal/store"
	"github.com/eralde/mndw-authors/internal/web"
)

// Start is the time the fake clock starts at.
var Start = time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)

// Env is a running test server and what a test needs to look at.
type Env struct {
	Web     *web.Server
	Store   *store.Store
	Clock   *clock.Fake
	Outbox  *mail.Outbox
	Catalog *i18n.Catalog
	Logs    *Logs
	// Logger writes to Logs.
	Logger *slog.Logger
	// Client does not follow redirects, so a test sees them.
	Client *http.Client
	URL    string
}

type options struct {
	account   *web.Account
	resolver  func(*Env) web.AccountResolver
	maxBytes  int64
	localOnly bool
}

// Option changes how the test server is built.
type Option func(*options)

// CSRFToken is the session token of an account made by WithAccount that names none; send it in the "csrf_token"
// field of a POST.
const CSRFToken = "test-session-token"

// WithAccount makes every request arrive from this signed-in account, as if the session code had found it.
func WithAccount(a web.Account) Option {
	if a.CSRFToken == "" {
		a.CSRFToken = CSRFToken
	}

	return func(o *options) { o.account = &a }
}

// WithResolver builds a real account resolver and may register its routes on the test server.
func WithResolver(build func(*Env) web.AccountResolver) Option {
	return func(o *options) { o.resolver = build }
}

// WithMaxBody sets the request body cap.
func WithMaxBody(n int64) Option {
	return func(o *options) { o.maxBytes = n }
}

// WithLocalOnly turns on the development-mode host check: only requests addressed to the local machine are served.
func WithLocalOnly() Option {
	return func(o *options) { o.localOnly = true }
}

// Logs is a log destination that tests can read.
type Logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write implements io.Writer.
func (l *Logs) Write(p []byte) (int, error) {
	l.mu.Lock()

	defer l.mu.Unlock()

	return l.buf.Write(p)
}

// String is everything logged so far.
func (l *Logs) String() string {
	l.mu.Lock()

	defer l.mu.Unlock()

	return l.buf.String()
}

// New starts a server and stops it when the test ends. Routes added to env.Web before or after work the same.
func New(t testing.TB, opts ...Option) *Env {
	t.Helper()

	o := options{maxBytes: 1 << 20}

	for _, opt := range opts {
		opt(&o)
	}

	dir := t.TempDir()
	clk := clock.NewFake(Start)

	db, err := store.Open(context.Background(), filepath.Join(dir, "authors.db"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })

	outbox, err := mail.NewOutbox(filepath.Join(dir, "outbox"), "authors@example.org", clk)
	if err != nil {
		t.Fatal(err)
	}

	catalog, err := i18n.Load()
	if err != nil {
		t.Fatal(err)
	}

	logs := &Logs{}
	logger := slog.New(slog.NewTextHandler(logs, nil))

	cfg := web.Config{
		Logger:       logger,
		Catalog:      catalog,
		Database:     db,
		MaxBodyBytes: o.maxBytes,
		LocalOnly:    o.localOnly,
	}
	var resolver web.AccountResolver
	cfg.ResolveAccount = func(w http.ResponseWriter, r *http.Request) (web.Account, bool, error) {
		if resolver == nil {
			return web.Account{}, false, nil
		}

		return resolver(w, r)
	}

	site, err := web.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	env := &Env{Web: site, Store: db, Clock: clk, Outbox: outbox, Catalog: catalog, Logs: logs, Logger: logger}

	if o.resolver != nil {
		resolver = o.resolver(env)
	} else if o.account != nil {
		account := *o.account
		resolver = func(http.ResponseWriter, *http.Request) (web.Account, bool, error) {
			return account, true, nil
		}
	}

	srv := httptest.NewServer(site.Handler())

	t.Cleanup(srv.Close)

	env.URL = srv.URL
	env.Client = &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       5 * time.Second,
	}

	return env
}

// Do sends a request to the server and returns the response with its body read. A "Host" pair among the headers
// sets the request's host.
func (e *Env) Do(t testing.TB, method, path string, body io.Reader, header ...string) (*http.Response, string) {
	t.Helper()

	req, err := http.NewRequest(method, e.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i+1 < len(header); i += 2 {
		if header[i] == "Host" {
			req.Host = header[i+1]

			continue
		}

		req.Header.Set(header[i], header[i+1])
	}

	resp, err := e.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	text, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	return resp, string(text)
}

// PostForm sends a form with Do. Extra header pairs work as in Do.
func (e *Env) PostForm(t testing.TB, path string, values url.Values, header ...string) (*http.Response, string) {
	t.Helper()

	header = append([]string{"Content-Type", "application/x-www-form-urlencoded"}, header...)

	return e.Do(t, http.MethodPost, path, strings.NewReader(values.Encode()), header...)
}

// Letters reads the letters the server has sent to the outbox, oldest first.
func (e *Env) Letters(t testing.TB) []mail.Letter {
	t.Helper()

	letters, err := mail.ReadOutbox(e.Outbox.Dir())
	if err != nil {
		t.Fatal(err)
	}

	return letters
}
