// Package accounts implements sign-up (the address first, the account behind the link), login and server-side sessions.
//
// Rules shared by the files of the package:
//
//   - An e-mail address is compared trimmed and in lower case, local part included: "Ann@" and "ann@" are one
//     account. Nearly every mail system delivers both to one mailbox, and two accounts for one mailbox would let
//     anyone start a second sign-up with a changed letter case. Letters go to the address as typed, with the domain in
//     lower case.
//   - An account exists only after its address is confirmed. Sign-up asks for the address alone and sends a link that
//     lives 24 hours; the display name, author ID and password are typed on the page behind the link, and the
//     account is created there. Until then nothing but the link row holds anything.
//   - Times are stored as microseconds since the Unix epoch, read from the injected clock.
package accounts

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/eralde/mndw-authors/internal/clock"
	"github.com/eralde/mndw-authors/internal/i18n"
	"github.com/eralde/mndw-authors/internal/mail"
	"github.com/eralde/mndw-authors/internal/store"
	"github.com/eralde/mndw-authors/internal/web"
)

const (
	// linkLifetime is how long the link in a sign-up letter can be used.
	linkLifetime = 24 * time.Hour
	// defaultLetterTimeout is how long one letter may take to send.
	defaultLetterTimeout = 30 * time.Second
)

// Options is what the service needs from outside.
type Options struct {
	Store   *store.Store
	Clock   clock.Clock
	Logger  *slog.Logger
	Catalog *i18n.Catalog
	// Sender delivers letters. It may be nil while sign-up is closed.
	Sender mail.Sender
	// BaseURL is the public address of the site, without a trailing slash; links in letters start with it.
	BaseURL    string
	SignupOpen bool
	// Password sets the password hash parameters; zero values take the production defaults. Tests pass cheap ones.
	Password PasswordConfig
	// LetterTimeout is how long one letter may take to send; zero takes 30 s.
	LetterTimeout time.Duration
}

// Service owns the account pages and their database operations.
type Service struct {
	db         *store.Store
	clock      clock.Clock
	log        *slog.Logger
	sender     mail.Sender
	catalog    *i18n.Catalog
	baseURL    string
	signupOpen bool
	passwords  *passwordHasher
	// dummyHash is checked when a login names no usable account, so that an unknown address costs the same hash.
	dummyHash string
	site      *web.Server
	// letterTimeout bounds the sending of one letter.
	letterTimeout time.Duration
}

// New builds the service.
func New(opts Options) (*Service, error) {
	if opts.Store == nil || opts.Clock == nil || opts.Logger == nil || opts.Catalog == nil || opts.BaseURL == "" {
		return nil, errors.New("accounts: a store, clock, logger, catalog and base URL are required")
	}

	if opts.SignupOpen && opts.Sender == nil {
		return nil, errors.New("accounts: open sign-up needs a mail sender")
	}

	passwords, err := newPasswordHasher(opts.Password)
	if err != nil {
		return nil, err
	}

	dummyHash, err := passwords.hash(context.Background(), "an unknown account's password")
	if err != nil {
		return nil, err
	}

	letterTimeout := opts.LetterTimeout

	if letterTimeout <= 0 {
		letterTimeout = defaultLetterTimeout
	}

	svc := &Service{
		db:         opts.Store,
		clock:      opts.Clock,
		log:        opts.Logger,
		sender:     opts.Sender,
		catalog:    opts.Catalog,
		baseURL:    strings.TrimSuffix(opts.BaseURL, "/"),
		signupOpen: opts.SignupOpen,
		passwords:  passwords,
		dummyHash:  dummyHash,

		letterTimeout: letterTimeout,
	}

	if err = svc.deleteExpiredLinks(context.Background()); err != nil {
		return nil, err
	}

	if err = svc.deleteExpiredLimits(context.Background()); err != nil {
		return nil, err
	}

	return svc, nil
}

// Register adds the account routes to the web server.
func (s *Service) Register(site *web.Server) {
	s.site = site

	site.HandleFunc("GET /signup", s.getSignup)
	site.HandleFunc("POST /signup", s.postSignup)
	site.HandleFunc("GET /login", s.getLogin)
	site.HandleFunc("POST /login", s.postLogin)
	site.HandleFunc("GET /create/{token}", s.getCreate)
	site.HandleFunc("POST /create/{token}", s.postCreate)
	site.Handle("GET /account", web.RequireAccount(http.HandlerFunc(s.getAccount)))
	site.Handle("POST /logout", web.RequireAccount(http.HandlerFunc(s.postLogout)))
}

func (s *Service) render(w http.ResponseWriter, r *http.Request, status int, page, titleKey string, data any) {
	s.site.Render(w, r, status, web.View{Name: page, TitleKey: titleKey, Data: data})
}

func toStored(t time.Time) int64 {
	return t.UTC().UnixMicro()
}

func fromStored(v int64) time.Time {
	return time.UnixMicro(v).UTC()
}
