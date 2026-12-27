package web_test

import (
	"io"
	"net/http"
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
	env.Web.HandleFunc("GET /confirm/{token}", func(http.ResponseWriter, *http.Request) {})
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
	env.Do(t, "GET", "/confirm/path-secret", nil)

	// Answered before the router: an early 413 and the mux's redirect of an unclean path.
	capped := newEnv(t, webtest.WithMaxBody(16))

	capped.Do(t, "POST", "/reset/early-413-secret", strings.NewReader(strings.Repeat("x", 100)))
	capped.Do(t, "GET", "//confirm/redirect-secret", nil)

	logs := env.Logs.String() + capped.Logs.String()

	for _, secret := range []string{"query-secret", "body-secret", "path-secret", "early-413-secret", "redirect-secret"} {
		if strings.Contains(logs, secret) {
			t.Errorf("the log shows %q: %s", secret, logs)
		}
	}

	for _, want := range []string{`route="GET /confirm/{token}"`, "status=200", "account=42", "status=413 bytes=", "route=-"} {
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
		{"admin page, admin", &web.Account{ID: 2, Admin: true}, "/admin", 200, ""},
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
