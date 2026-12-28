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
	"sync"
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
	// resetLifetime is how long the link in a password-reset letter can be used.
	resetLifetime = time.Hour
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
	// TOTPKey encrypts authenticator seeds outside development mode.
	TOTPKey []byte
	// Dev enables the fixed authenticator seed and encryption key used only by local development.
	Dev bool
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
	management *Management
	// dummyHash is checked when a login names no usable account, so that an unknown address costs the same hash.
	dummyHash string
	site      *web.Server
	// Letters that must not delay the answer run in goroutines of this service: letterTimeout bounds each one,
	// pending counts them and Wait finishes them at shutdown; background is what Wait cancels when it gives up.
	letterTimeout time.Duration
	background    context.Context
	stopLetters   context.CancelFunc
	pending       sync.WaitGroup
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

	management, err := NewManagement(ManagementOptions{
		Store:   opts.Store,
		Clock:   opts.Clock,
		Logger:  opts.Logger,
		TOTPKey: opts.TOTPKey,
		Dev:     opts.Dev,
	})
	if err != nil {
		return nil, err
	}

	if !opts.Dev && len(opts.TOTPKey) == 0 {
		var admins int

		if err = opts.Store.DB().QueryRowContext(context.Background(), "SELECT COUNT(*) FROM accounts WHERE is_admin = 1").Scan(&admins); err != nil {
			return nil, errors.New("accounts: cannot check authenticator encryption setup")
		}

		if admins > 0 {
			return nil, errors.New("accounts: ADMIN_TOTP_KEY is required while an administrator exists")
		}
	}

	letterTimeout := opts.LetterTimeout

	if letterTimeout <= 0 {
		letterTimeout = defaultLetterTimeout
	}

	background, stopLetters := context.WithCancel(context.Background())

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
		management: management,

		letterTimeout: letterTimeout,
		background:    background,
		stopLetters:   stopLetters,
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
	site.HandleFunc("GET /reset", s.getReset)
	site.HandleFunc("POST /reset", s.postReset)
	site.HandleFunc("GET /reset/{token}", s.getResetLink)
	site.HandleFunc("POST /reset/{token}", s.postResetLink)
	site.HandleFunc("GET /totp/enroll", s.getTOTPEnroll)
	site.HandleFunc("POST /totp/enroll", s.postTOTPEnroll)
	site.HandleFunc("GET /totp", s.getTOTP)
	site.HandleFunc("POST /totp", s.postTOTP)
	site.Handle("GET /admin", web.RequireAdmin(http.HandlerFunc(s.getAdminHome)))
	site.Handle("GET /account", web.RequireAccount(http.HandlerFunc(s.getAccount)))
	site.Handle("POST /account/password", web.RequireAccount(http.HandlerFunc(s.postChangePassword)))
	site.Handle("POST /logout", web.RequireAccount(http.HandlerFunc(s.postLogout)))
}

// sendLater sends a letter after the answer went out, so that the time of the answer does not depend on whether a
// letter is sent at all. The send has its own time limit. A failure is logged with the account id and never with the
// address (a sender's error holds none). A letter with a daily budget (limited, not 0) is counted just before it is
// sent and is not sent when the budget is used up; the count comes back when the letter surely did not leave.
func (s *Service) sendLater(kind string, limited action, accountID int64, msg mail.Message) {
	s.pending.Go(func() {
		ctx, cancel := context.WithTimeout(s.background, s.letterTimeout)

		defer cancel()

		var counted []held

		if limited != 0 {
			var ok bool

			counted, ok = s.mayStartLetter(ctx, kind, limited)

			if !ok {
				return
			}
		}

		if err := s.sender.Send(ctx, msg); err != nil {
			s.log.Error("send a letter", "kind", kind, "account", accountID, "err", err)

			// A provider that is down or refuses the key must not use up the day's budget: only a letter that may
			// have left stays counted.
			if !errors.Is(err, mail.ErrMaybeTaken) {
				s.giveBack(ctx, counted, false)
			}
		}
	})
}

// SendLetter sends a letter that another part of the service wrote, after the caller has answered, with the time limit
// and the waiting at shutdown of the letters of this service. A service with no sender sends none.
func (s *Service) SendLetter(kind string, accountID int64, msg mail.Message) {
	if s.sender == nil {
		return
	}

	s.sendLater(kind, 0, accountID, msg)
}

// mayStartLetter counts a letter that the service really sends against the rules of limited (the whole service's
// daily budget) and returns what it counted. A full counter or a counter that cannot be used means no letter; the log
// names the rule (the first time in a window) and nothing is shown to the person.
func (s *Service) mayStartLetter(ctx context.Context, kind string, limited action) ([]held, bool) {
	counted, stopped, err := s.count(ctx, limited, "", "")
	if err != nil {
		s.log.Error("count a letter", "kind", kind, "err", err)

		return nil, false
	}

	return counted, stopped == nil
}

// Wait returns when every letter sent after an answer is finished, or when ctx ends: then the letters still running
// are canceled. Call it once the server has stopped taking requests.
func (s *Service) Wait(ctx context.Context) error {
	done := make(chan struct{})

	go func() {
		s.pending.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		s.stopLetters()

		<-done

		return ctx.Err()
	}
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
