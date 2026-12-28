package web_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/eralde/mndw-authors/internal/web"
	"github.com/eralde/mndw-authors/internal/web/webtest"
)

// plainReader hides the length of a body, so the request goes out chunked.
type plainReader struct{ io.Reader }

func newEnv(t *testing.T, opts ...webtest.Option) *webtest.Env {
	t.Helper()

	env := webtest.New(t, opts...)

	env.Web.HandleFunc("GET /boom", func(http.ResponseWriter, *http.Request) {
		panic("panic-value-that-may-hold-user-data")
	})
	env.Web.HandleFunc("GET /partial", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "part one;")

		w.(http.Flusher).Flush()

		panic("after the response started")
	})
	env.Web.HandleFunc("GET /download-fails", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", "attachment; filename=patch.txt")
		w.Header().Set("Cache-Control", "public, max-age=86400")

		web.Error(w, r, http.StatusInternalServerError)
	})
	env.Web.HandleFunc("POST /form", func(w http.ResponseWriter, r *http.Request) {
		if !web.ParseForm(w, r) {
			return
		}

		_, _ = io.WriteString(w, "got "+r.PostForm.Get("name"))
	})
	env.Web.HandleFunc("GET /create/{token}", func(http.ResponseWriter, *http.Request) {})
	env.Web.Handle("GET /private", web.RequireAccount(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "private")
	})))
	env.Web.Handle("GET /admin", web.RequireAdmin(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "admin")
	})))

	return env
}

func TestEveryResponseCarriesTheSecurityHeaders(t *testing.T) {
	env := newEnv(t, webtest.WithMaxBody(64))

	want := map[string]string{
		"Content-Security-Policy":   "default-src 'self'; form-action 'self'; frame-ancestors 'none'",
		"Strict-Transport-Security": "max-age=31536000",
		"Referrer-Policy":           "same-origin",
		"X-Content-Type-Options":    "nosniff",
	}

	big := strings.Repeat("x", 200)

	cases := []struct {
		name   string
		method string
		path   string
		body   io.Reader
		status int
	}{
		{"start page", "GET", "/", nil, 200},
		{"start page, head", "HEAD", "/", nil, 200},
		{"not found", "GET", "/nope", nil, 404},
		{"wrong method", "POST", "/", nil, 404},
		{"static file", "GET", "/static/style.css", nil, 200},
		{"static folder", "GET", "/static/", nil, 404},
		{"health", "GET", "/healthz", nil, 200},
		{"panic", "GET", "/boom", nil, 500},
		{"redirect", "GET", "/private", nil, 303},
		{"body over the cap", "POST", "/form", strings.NewReader("name=" + big), 413},
		{"body over the cap without a length", "POST", "/form", plainReader{strings.NewReader("name=" + big)}, 413},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, _ := env.Do(t, tc.method, tc.path, tc.body, "Content-Type", "application/x-www-form-urlencoded")

			if resp.StatusCode != tc.status {
				t.Errorf("want status %d, got %d", tc.status, resp.StatusCode)
			}

			for name, value := range want {
				if got := resp.Header.Get(name); got != value {
					t.Errorf("header %s: want %q, got %q", name, value, got)
				}
			}
		})
	}
}

func TestBodyWithinTheCapIsRead(t *testing.T) {
	env := newEnv(t, webtest.WithMaxBody(64))

	resp, body := env.Do(t, "POST", "/form", strings.NewReader(url.Values{"name": {"ann"}}.Encode()),
		"Content-Type", "application/x-www-form-urlencoded")

	if resp.StatusCode != 200 || body != "got ann" {
		t.Errorf("want 200 and the form value, got %d %q", resp.StatusCode, body)
	}
}

// changeStateRoutes registers a route for each method that changes state; each answers 204 when it is reached.
func changeStateRoutes(env *webtest.Env) []string {
	methods := []string{"POST", "PUT", "PATCH", "DELETE"}

	for _, m := range methods {
		env.Web.HandleFunc(m+" /new-route", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
	}

	return methods
}

func TestEveryRequestThatChangesStateNeedsTheSessionToken(t *testing.T) {
	env := newEnv(t, webtest.WithAccount(web.Account{ID: 1}))

	for _, method := range changeStateRoutes(env) {
		t.Run(method, func(t *testing.T) {
			resp, _ := env.Do(t, method, "/new-route", strings.NewReader("value=x"), "Content-Type", "application/x-www-form-urlencoded")

			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("a signed-in %s with no token must be refused, got %d", method, resp.StatusCode)
			}

			resp, _ = env.Do(t, method, "/new-route", strings.NewReader("csrf_token=another-session"),
				"Content-Type", "application/x-www-form-urlencoded")

			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("a signed-in %s with another session's token must be refused, got %d", method, resp.StatusCode)
			}

			resp, _ = env.Do(t, method, "/new-route", strings.NewReader("csrf_token="+webtest.CSRFToken),
				"Content-Type", "application/x-www-form-urlencoded")

			if method != "DELETE" && resp.StatusCode != http.StatusNoContent {
				t.Errorf("the session's token in the form must let a %s through, got %d", method, resp.StatusCode)
			}

			resp, _ = env.Do(t, method, "/new-route", nil, web.CSRFHeader, webtest.CSRFToken)

			if resp.StatusCode != http.StatusNoContent {
				t.Errorf("the session's token in the header must let a %s through, got %d", method, resp.StatusCode)
			}
		})
	}
}

func TestAnAccountWithoutATokenNeverMatchesAnEmptyField(t *testing.T) {
	// An account that reaches the check with no token (a bug in the session code) must not open every form.
	env := newEnv(t, webtest.WithResolver(func(*webtest.Env) web.AccountResolver {
		return func(http.ResponseWriter, *http.Request) (web.Account, bool, error) {
			return web.Account{ID: 1}, true, nil
		}
	}))

	changeStateRoutes(env)

	resp, _ := env.Do(t, "POST", "/new-route", strings.NewReader("csrf_token="), "Content-Type", "application/x-www-form-urlencoded")

	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("an empty token must not match an account that has none, got %d", resp.StatusCode)
	}
}

func TestSignedOutPostsFromAnotherSiteAreRefused(t *testing.T) {
	env := newEnv(t)

	changeStateRoutes(env)

	cases := map[string][]string{
		"cross-site Fetch metadata":   {"Sec-Fetch-Site", "cross-site"},
		"same-site Fetch metadata":    {"Sec-Fetch-Site", "same-site"},
		"another Origin":              {"Origin", "https://attacker.example"},
		"an Origin with another port": {"Origin", "http://127.0.0.1:1"},
	}

	for name, header := range cases {
		resp, _ := env.Do(t, "POST", "/new-route", strings.NewReader("value=x"),
			append([]string{"Content-Type", "application/x-www-form-urlencoded"}, header...)...)

		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: a form from another site must be refused, got %d", name, resp.StatusCode)
		}
	}

	same := [][]string{
		{"Sec-Fetch-Site", "same-origin"},
		{"Origin", env.URL},
		{},
	}

	for _, header := range same {
		resp, _ := env.Do(t, "POST", "/new-route", strings.NewReader("value=x"),
			append([]string{"Content-Type", "application/x-www-form-urlencoded"}, header...)...)

		if resp.StatusCode != http.StatusNoContent {
			t.Errorf("%v: a request from this site must pass, got %d", header, resp.StatusCode)
		}
	}
}

func TestASignedInPostFromAnotherSiteIsRefusedEvenWithTheToken(t *testing.T) {
	env := newEnv(t, webtest.WithAccount(web.Account{ID: 1}))

	changeStateRoutes(env)

	resp, _ := env.Do(t, "POST", "/new-route", strings.NewReader("csrf_token="+webtest.CSRFToken),
		"Content-Type", "application/x-www-form-urlencoded", "Sec-Fetch-Site", "cross-site")

	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("a token alone must not let a cross-site request through, got %d", resp.StatusCode)
	}
}

func TestOnlyABearerRequestToThePublishAPISkipsTheCSRFCheck(t *testing.T) {
	env := newEnv(t, webtest.WithAccount(web.Account{ID: 1}))

	env.Web.HandleFunc("POST /api/publish/draft", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	env.Web.HandleFunc("POST /api/other", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	for _, path := range []string{"POST /api/other/api/publish/x", "POST /publish/draft", "POST /api/publish"} {
		env.Web.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
	}

	cases := []struct {
		name, path, auth string
		want             int
	}{
		{"a bearer token on the publish API", "/api/publish/draft", "Bearer abc", http.StatusNoContent},
		{"a session cookie only on the publish API", "/api/publish/draft", "", http.StatusForbidden},
		{"another scheme on the publish API", "/api/publish/draft", "Basic abc", http.StatusForbidden},
		{"a bearer token elsewhere", "/api/other", "Bearer abc", http.StatusForbidden},
		{"a bearer token on a path that only contains the prefix", "/api/other/api/publish/x", "Bearer abc", http.StatusForbidden},
		{"a bearer token on a path that starts without /api", "/publish/draft", "Bearer abc", http.StatusForbidden},
		{"a bearer token on the publish path without the slash", "/api/publish", "Bearer abc", http.StatusForbidden},
	}

	for _, tc := range cases {
		resp, _ := env.Do(t, "POST", tc.path, strings.NewReader("x=1"),
			"Content-Type", "application/x-www-form-urlencoded", "Authorization", tc.auth, "Sec-Fetch-Site", "cross-site")

		if resp.StatusCode != tc.want {
			t.Errorf("%s: want %d, got %d", tc.name, tc.want, resp.StatusCode)
		}
	}
}

func TestHealthzReportsTheDatabase(t *testing.T) {
	env := newEnv(t)

	resp, body := env.Do(t, "GET", "/healthz", nil)

	if resp.StatusCode != 200 || !strings.Contains(body, `"database":"ok"`) {
		t.Errorf("want 200 and database ok, got %d %q", resp.StatusCode, body)
	}

	if err := env.Store.Close(); err != nil {
		t.Fatal(err)
	}

	resp, body = env.Do(t, "GET", "/healthz", nil)

	if resp.StatusCode != 503 || !strings.Contains(body, `"database":"error"`) {
		t.Errorf("want 503 and database error, got %d %q", resp.StatusCode, body)
	}

	if strings.Contains(body, "closed") {
		t.Errorf("the answer must not carry the error text: %q", body)
	}
}

func TestPanicBecomesTheErrorPageAndTheServerLivesOn(t *testing.T) {
	env := newEnv(t)

	resp, body := env.Do(t, "GET", "/boom", nil)

	if resp.StatusCode != 500 || strings.Contains(body, "panic-value") {
		t.Errorf("want a 500 page without the panic value, got %d %q", resp.StatusCode, body)
	}

	logs := env.Logs.String()

	if !strings.Contains(logs, "panic in a handler") || strings.Contains(logs, "panic-value") {
		t.Errorf("the log must name the panic and not its value: %s", logs)
	}

	if resp, _ := env.Do(t, "GET", "/", nil); resp.StatusCode != 200 {
		t.Errorf("the server must serve after a panic, got %d", resp.StatusCode)
	}
}

func TestRequestLogHasNoQueryBodyOrPathToken(t *testing.T) {
	env := newEnv(t, webtest.WithAccount(web.Account{ID: 42}))

	env.Do(t, "GET", "/?token=query-secret", nil)
	env.Do(t, "POST", "/form?token=query-secret", strings.NewReader("name=body-secret"),
		"Content-Type", "application/x-www-form-urlencoded")
	env.Do(t, "GET", "/create/path-secret", nil)

	// Answered before the router: an early 413 and the mux's redirect of an unclean path.
	capped := newEnv(t, webtest.WithMaxBody(16))

	capped.Do(t, "POST", "/reset/early-413-secret", strings.NewReader(strings.Repeat("x", 100)))
	capped.Do(t, "GET", "//create/redirect-secret", nil)

	logs := env.Logs.String() + capped.Logs.String()

	for _, secret := range []string{"query-secret", "body-secret", "path-secret", "early-413-secret", "redirect-secret"} {
		if strings.Contains(logs, secret) {
			t.Errorf("the log shows %q: %s", secret, logs)
		}
	}

	for _, want := range []string{`route="GET /create/{token}"`, "status=200", "account=42", "status=413 bytes=", "route=-"} {
		if !strings.Contains(logs, want) {
			t.Errorf("the log lacks %q: %s", want, logs)
		}
	}
}

func TestAccountRequirements(t *testing.T) {
	cases := []struct {
		name     string
		account  *web.Account
		path     string
		status   int
		location string
	}{
		{"private page, signed out", nil, "/private", 303, "/login"},
		{"private page, signed in", &web.Account{ID: 1}, "/private", 200, ""},
		{"admin page, signed out", nil, "/admin", 303, "/login"},
		{"admin page, plain account", &web.Account{ID: 1}, "/admin", 403, ""},
		{"admin page, admin without code", &web.Account{ID: 2, Admin: true}, "/admin", 403, ""},
		{"admin page, admin", &web.Account{ID: 2, Admin: true, AdminVerified: true}, "/admin", 200, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var opts []webtest.Option

			if tc.account != nil {
				opts = append(opts, webtest.WithAccount(*tc.account))
			}

			resp, _ := newEnv(t, opts...).Do(t, "GET", tc.path, nil)

			if resp.StatusCode != tc.status || resp.Header.Get("Location") != tc.location {
				t.Errorf("want %d %q, got %d %q", tc.status, tc.location, resp.StatusCode, resp.Header.Get("Location"))
			}
		})
	}
}

func TestRequireAdminRejectsHalfOpenAdmin(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/admin", nil)
	account := web.Account{ID: 2, Admin: true}
	request = request.WithContext(web.ContextWithAccount(request.Context(), account))
	response := httptest.NewRecorder()
	handler := web.RequireAdmin(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	handler.ServeHTTP(response, request)

	if response.Code != http.StatusForbidden {
		t.Fatalf("an admin without an accepted code must be refused: got %d", response.Code)
	}
}

func TestPagesFollowAcceptLanguage(t *testing.T) {
	env := newEnv(t)

	_, english := env.Do(t, "GET", "/", nil)
	_, russian := env.Do(t, "GET", "/", nil, "Accept-Language", "ru-RU,ru;q=0.9")

	if !strings.Contains(english, `<html lang="en">`) || !strings.Contains(russian, `<html lang="ru">`) {
		t.Errorf("the lang attribute must follow the header:\n%s\n%s", english, russian)
	}

	if english == russian {
		t.Error("the texts must differ between languages")
	}
}

func TestPanicAfterTheResponseStartedCutsTheConnection(t *testing.T) {
	env := newEnv(t)

	resp, err := env.Client.Get(env.URL + "/partial")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Error("a half-sent page must end with an error for the client, not look complete")
	}

	if !strings.Contains(env.Logs.String(), "panic in a handler") {
		t.Error("the panic must be logged")
	}
}

func TestErrorPageDropsHeadersOfTheFailedResponse(t *testing.T) {
	resp, _ := newEnv(t).Do(t, "GET", "/download-fails", nil)

	if resp.Header.Get("Content-Disposition") != "" {
		t.Error("an error page must not be a download")
	}

	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("an error page must not be cached, got %q", got)
	}
}

func TestDevelopmentModeAnswersOnlyTheLocalMachine(t *testing.T) {
	env := newEnv(t, webtest.WithLocalOnly())

	cases := map[string]int{
		"localhost":                200,
		"localhost:8080":           200,
		"LOCALHOST":                200,
		"127.0.0.1:5173":           200,
		"[::1]:8080":               200,
		"[::1]":                    200,
		"authors.example.org":      421,
		"authors.example.org:8080": 421,
		"127.0.0.1.example.org":    421,
		"10.0.0.5:8080":            421,
	}

	for host, status := range cases {
		resp, _ := env.Do(t, "GET", "/healthz", nil, "Host", host, "X-Forwarded-For", "203.0.113.7")

		if resp.StatusCode != status {
			t.Errorf("Host %q: want %d, got %d", host, status, resp.StatusCode)
		}

		if resp.Header.Get("Content-Security-Policy") == "" {
			t.Errorf("Host %q: the answer lacks the security headers", host)
		}
	}
}

func TestAWrongTokenSaysThePageIsOutOfDate(t *testing.T) {
	env := newEnv(t, webtest.WithAccount(web.Account{ID: 1}))

	changeStateRoutes(env)

	resp, body := env.Do(t, "POST", "/new-route", strings.NewReader("csrf_token=another-session"),
		"Content-Type", "application/x-www-form-urlencoded")

	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "out of date") || strings.Contains(body, "You may not open") {
		t.Errorf("a stale token must be told as an out-of-date page: %d %q", resp.StatusCode, body)
	}

	resp, body = env.Do(t, "POST", "/new-route", strings.NewReader("csrf_token="+webtest.CSRFToken),
		"Content-Type", "application/x-www-form-urlencoded", "Sec-Fetch-Site", "cross-site")

	if resp.StatusCode != http.StatusForbidden || strings.Contains(body, "out of date") {
		t.Errorf("a request from another site keeps the plain refusal: %d %q", resp.StatusCode, body)
	}

	resp, body = env.Do(t, "POST", "/new-route", strings.NewReader("csrf_token=another-session"),
		"Content-Type", "application/x-www-form-urlencoded", "Accept-Language", "ru")

	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "Страница устарела") {
		t.Errorf("the Russian text must be there too: %d %q", resp.StatusCode, body)
	}
}

func TestTheAccountLookupDoesNotRunForStaticFiles(t *testing.T) {
	var calls int

	env := newEnv(t, webtest.WithResolver(func(*webtest.Env) web.AccountResolver {
		return func(w http.ResponseWriter, _ *http.Request) (web.Account, bool, error) {
			calls++

			http.SetCookie(w, &http.Cookie{Name: "cleared", Value: "", MaxAge: -1})

			return web.Account{}, false, nil
		}
	}))

	env.Do(t, "GET", "/static/", nil)

	if calls != 0 {
		t.Fatalf("the lookup ran %d times for a static path", calls)
	}

	resp, _ := env.Do(t, "GET", "/healthz", nil)

	if calls != 1 || len(resp.Cookies()) != 1 {
		t.Errorf("the control request must reach the lookup: %d calls, %d cookies", calls, len(resp.Cookies()))
	}
}

func TestAFailedAccountLookupIsAnErrorNeverSignedOut(t *testing.T) {
	env := newEnv(t, webtest.WithResolver(func(*webtest.Env) web.AccountResolver {
		return func(http.ResponseWriter, *http.Request) (web.Account, bool, error) {
			return web.Account{}, false, errors.New("database is locked")
		}
	}))

	resp, body := env.Do(t, "GET", "/private", nil)

	if resp.StatusCode != http.StatusInternalServerError || strings.Contains(body, "database is locked") {
		t.Errorf("a failed lookup must answer 500 without the cause, got %d %q", resp.StatusCode, body)
	}
}
