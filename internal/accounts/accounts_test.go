package accounts

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"regexp"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/mail"
	"github.com/eralde/mndw-authors/internal/web"
	"github.com/eralde/mndw-authors/internal/web/webtest"
)

const goodPassword = "a long passphrase"

type testOptions struct {
	signupClosed bool
	sender       func(real mail.Sender) mail.Sender
	password     PasswordConfig
	// noSender builds the service as production does while sign-up is closed and no mail provider is set up.
	noSender      bool
	letterTimeout time.Duration
	dev           bool
}

// cheapPasswords keeps the hash tests fast; the production cost is checked on the defaults, not by running it.
func cheapPasswords() PasswordConfig {
	return PasswordConfig{
		MemoryKiB:     8,
		Iterations:    1,
		Parallelism:   1,
		MaxConcurrent: 2,
		WaitTimeout:   20 * time.Millisecond,
	}
}

func newEnv(t *testing.T, opts testOptions) (*webtest.Env, *Service) {
	t.Helper()

	if opts.password.MemoryKiB == 0 {
		opts.password = cheapPasswords()
	}

	var service *Service

	env := webtest.New(t, webtest.WithResolver(func(env *webtest.Env) web.AccountResolver {
		var sender mail.Sender = env.Outbox

		if opts.sender != nil {
			sender = opts.sender(env.Outbox)
		}

		if opts.noSender {
			sender = nil
		}

		var err error

		service, err = New(Options{
			Store:      env.Store,
			Clock:      env.Clock,
			Logger:     env.Logger,
			Sender:     sender,
			Catalog:    env.Catalog,
			BaseURL:    "https://authors.example.org",
			SignupOpen: !opts.signupClosed,
			Password:   opts.password,
			Dev:        opts.dev,

			LetterTimeout: opts.letterTimeout,
		})
		if err != nil {
			t.Fatal(err)
		}

		service.Register(env.Web)

		return service.ResolveAccount
	}))

	return env, service
}

func signUp(t *testing.T, env *webtest.Env, email string) (*http.Response, string) {
	t.Helper()

	return env.PostForm(t, "/signup", url.Values{"email": {email}})
}

var linkPattern = regexp.MustCompile(`/create/([A-Za-z0-9_-]{43})\b`)

// linkToken returns the token in the link of letter i.
func linkToken(t *testing.T, env *webtest.Env, i int) string {
	t.Helper()

	letters := env.Letters(t)

	if len(letters) <= i {
		t.Fatalf("want at least %d letters, have %d", i+1, len(letters))
	}

	match := linkPattern.FindStringSubmatch(letters[i].Text)

	if match == nil {
		t.Fatalf("letter %d has no link: %q", i, letters[i].Text)
	}

	return match[1]
}

func createForm(name, id, password string) url.Values {
	return url.Values{"display_name": {name}, "author_id": {id}, "password": {password}}
}

// createAccount types name, ID and password on the page behind the link.
func createAccount(t *testing.T, env *webtest.Env, token, name, id string) (*http.Response, string) {
	t.Helper()

	return env.PostForm(t, "/create/"+token, createForm(name, id, goodPassword))
}

// newAuthor signs up and creates the account; the person can log in with goodPassword afterwards. The session the
// creation started is not kept.
func newAuthor(t *testing.T, env *webtest.Env, email, name, id string) {
	t.Helper()

	before := len(env.Letters(t))

	if resp, body := signUp(t, env, email); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("sign-up: %d %s", resp.StatusCode, body)
	}

	if resp, body := createAccount(t, env, linkToken(t, env, before), name, id); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create the account: %d %s", resp.StatusCode, body)
	}

	// The creation signed the person in; tests that count sessions start from none.
	if err := exec(t, env, "DELETE FROM sessions"); err != nil {
		t.Fatal(err)
	}
}

func login(t *testing.T, env *webtest.Env, email, password string) (*http.Response, string) {
	t.Helper()

	return env.PostForm(t, "/login", url.Values{"email": {email}, "password": {password}})
}

// loginCookie logs in and returns the session cookie.
func loginCookie(t *testing.T, env *webtest.Env, email string) *http.Cookie {
	t.Helper()

	resp, body := login(t, env, email, goodPassword)

	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login: %d %s", resp.StatusCode, body)
	}

	for _, c := range resp.Cookies() {
		if c.Name == sessionCookieName {
			return c
		}
	}

	t.Fatal("login set no session cookie")

	return nil
}

func withCookie(c *http.Cookie) string {
	return c.Name + "=" + c.Value
}

var csrfPattern = regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)

// pageToken reads the session's CSRF token from the account page.
func pageToken(t *testing.T, env *webtest.Env, c *http.Cookie) string {
	t.Helper()

	resp, page := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(c))

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("account page: %d", resp.StatusCode)
	}

	match := csrfPattern.FindStringSubmatch(page)

	if match == nil {
		t.Fatal("the account page has no CSRF token")
	}

	return match[1]
}

func count(t *testing.T, env *webtest.Env, query string) int {
	t.Helper()

	var n int

	if err := env.Store.DB().QueryRowContext(context.Background(), query).Scan(&n); err != nil {
		t.Fatal(err)
	}

	return n
}

func accountCount(t *testing.T, env *webtest.Env) int {
	t.Helper()

	return count(t, env, "SELECT COUNT(*) FROM accounts")
}

func sessionCount(t *testing.T, env *webtest.Env) int {
	t.Helper()

	return count(t, env, "SELECT COUNT(*) FROM sessions")
}

func queryString(t *testing.T, env *webtest.Env, query string) string {
	t.Helper()

	var v sql.NullString

	if err := env.Store.DB().QueryRowContext(context.Background(), query).Scan(&v); err != nil {
		t.Fatal(err)
	}

	return v.String
}

func TestTheProvidersTimeLimitEndsBeforeTheLetterLimit(t *testing.T) {
	// The sign-up request waits for the letter under defaultLetterTimeout; the client must give up first, so that its
	// own error, which says whether the letter may have left, is what the service sees.
	if mail.DefaultScalewayTimeout >= defaultLetterTimeout {
		t.Errorf("the provider's limit %s must be shorter than the letter's %s", mail.DefaultScalewayTimeout, defaultLetterTimeout)
	}
}
