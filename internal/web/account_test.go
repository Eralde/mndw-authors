package web_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eralde/mndw-authors/internal/i18n"
	"github.com/eralde/mndw-authors/internal/web"
)

type okPinger struct{}

func (okPinger) Ping(context.Context) error { return nil }

func serveWith(t *testing.T, resolve func(http.ResponseWriter, *http.Request) (web.Account, bool, error)) *httptest.ResponseRecorder {
	t.Helper()

	catalog, err := i18n.Load()
	if err != nil {
		t.Fatal(err)
	}

	site, err := web.New(web.Config{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		Catalog:        catalog,
		Database:       okPinger{},
		MaxBodyBytes:   1024,
		ResolveAccount: resolve,
	})
	if err != nil {
		t.Fatal(err)
	}

	site.Handle("GET /private", web.RequireAccount(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "private")
	})))

	rec := httptest.NewRecorder()

	site.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/private", nil))

	return rec
}

func TestAFailedAccountLookupIsAnErrorNotSignedOut(t *testing.T) {
	rec := serveWith(t, func(http.ResponseWriter, *http.Request) (web.Account, bool, error) {
		return web.Account{}, false, errors.New("the database is gone")
	})

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("want 500, got %d (a redirect to the login page would hide the failure)", rec.Code)
	}

	if strings.Contains(rec.Body.String(), "database is gone") {
		t.Error("the page must not show the error")
	}
}

func TestAccountLookupMayWriteACookie(t *testing.T) {
	rec := serveWith(t, func(w http.ResponseWriter, _ *http.Request) (web.Account, bool, error) {
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "refreshed"})

		return web.Account{ID: 7}, true, nil
	})

	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Set-Cookie"), "session=refreshed") {
		t.Errorf("want 200 and the cookie, got %d %q", rec.Code, rec.Header().Get("Set-Cookie"))
	}
}
