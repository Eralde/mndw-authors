package accounts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestLoginMakesAServerSideSessionWithTheRequiredCookie(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	cookie := loginCookie(t, env, "ann@example.org")

	if cookie.Name != "__Host-session" || cookie.Path != "/" || cookie.Domain != "" || !cookie.HttpOnly || !cookie.Secure ||
		cookie.SameSite != http.SameSiteLaxMode {
		t.Errorf("the cookie must be __Host-session with Path=/, no Domain, HttpOnly, Secure and SameSite=Lax: %+v", cookie)
	}

	if want := env.Clock.Now().Add(authorAbsoluteLifetime); !cookie.Expires.Equal(want.Truncate(time.Second)) {
		t.Errorf("the cookie must not outlive the absolute lifetime: %v, want %v", cookie.Expires, want)
	}

	if sessionCount(t, env) != 1 {
		t.Fatalf("one session row must exist, have %d", sessionCount(t, env))
	}

	sum := sha256.Sum256([]byte(cookie.Value))

	if got := queryString(t, env, "SELECT hex(token_hash) FROM sessions"); got != strings.ToUpper(hex.EncodeToString(sum[:])) {
		t.Errorf("the row must be keyed by the SHA-256 of the id in the cookie, never by the id: %q", got)
	}

	second := loginCookie(t, env, "ann@example.org")

	if second.Value == cookie.Value || sessionCount(t, env) != 2 {
		t.Error("every login must get a new session id")
	}

	resp, page := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(cookie))

	if resp.StatusCode != http.StatusOK || !strings.Contains(page, "Ann Lee") || !strings.Contains(page, "ann-lee") ||
		!strings.Contains(page, "public") {
		t.Errorf("the account page must show the public identity and say it is public: %d %q", resp.StatusCode, page)
	}
}

func TestLogoutDeletesTheSessionOnTheServer(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	cookie := loginCookie(t, env, "ann@example.org")
	other := loginCookie(t, env, "ann@example.org")

	resp, _ := env.PostForm(t, "/logout", url.Values{"csrf_token": {pageToken(t, env, cookie)}}, "Cookie", withCookie(cookie))

	if resp.StatusCode != http.StatusSeeOther || sessionCount(t, env) != 1 {
		t.Fatalf("logout must delete its session row: %d, %d rows", resp.StatusCode, sessionCount(t, env))
	}

	cleared := resp.Cookies()

	if len(cleared) != 1 || cleared[0].Name != sessionCookieName || cleared[0].MaxAge != -1 || !cleared[0].Secure {
		t.Errorf("logout must clear the cookie: %+v", cleared)
	}

	if resp, _ := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(cookie)); resp.StatusCode != http.StatusSeeOther {
		t.Error("a copied cookie must stop working after logout")
	}

	if resp, _ := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(other)); resp.StatusCode != http.StatusOK {
		t.Error("logout must not end the person's other sessions")
	}
}

func TestSessionLifetimesFollowTheClock(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	status := func(c *http.Cookie) int {
		resp, _ := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(c))

		return resp.StatusCode
	}

	t.Run("idle 7 days", func(t *testing.T) {
		c := loginCookie(t, env, "ann@example.org")

		env.Clock.Advance(authorIdleLifetime - time.Second)

		if status(c) != http.StatusOK {
			t.Fatal("a session seven days minus a second idle must work")
		}

		env.Clock.Advance(authorIdleLifetime - time.Second)

		if status(c) != http.StatusOK {
			t.Fatal("a request must restart the idle time")
		}

		env.Clock.Advance(authorIdleLifetime)

		if status(c) != http.StatusSeeOther || sessionCount(t, env) != 0 {
			t.Errorf("seven days idle must end the session and delete its row: %d rows", sessionCount(t, env))
		}
	})

	t.Run("absolute 30 days", func(t *testing.T) {
		c := loginCookie(t, env, "ann@example.org")

		for range 4 {
			env.Clock.Advance(6 * 24 * time.Hour)

			if status(c) != http.StatusOK {
				t.Fatal("a session in use must live until the absolute limit")
			}
		}

		env.Clock.Advance(6*24*time.Hour + time.Second)

		if status(c) != http.StatusSeeOther || sessionCount(t, env) != 0 {
			t.Errorf("30 days after login the session must end whatever its use: %d rows", sessionCount(t, env))
		}
	})
}

func TestAdminSessionsAreShorter(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	c := loginCookie(t, env, "ann@example.org")

	if _, err := env.Store.DB().Exec("UPDATE accounts SET is_admin = 1"); err != nil {
		t.Fatal(err)
	}

	env.Clock.Advance(adminIdleLifetime)

	if resp, _ := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(c)); resp.StatusCode != http.StatusSeeOther {
		t.Error("an admin session must end after the shorter idle time")
	}
}

func TestARequestWritesTheSessionRowAtMostOncePerTouchInterval(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	c := loginCookie(t, env, "ann@example.org")
	seen := func() string { return queryString(t, env, "SELECT last_seen_at FROM sessions") }
	first := seen()

	env.Clock.Advance(sessionTouchAfter - time.Second)
	env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(c))

	if seen() != first {
		t.Error("a request inside the interval must not write the row")
	}

	env.Clock.Advance(time.Second)
	env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(c))

	if seen() == first {
		t.Error("a request after the interval must refresh the idle time")
	}
}

func TestExpiredSessionsAreDeletedAtLogin(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	loginCookie(t, env, "ann@example.org")
	loginCookie(t, env, "ann@example.org")

	env.Clock.Advance(authorIdleLifetime)

	loginCookie(t, env, "ann@example.org")

	if sessionCount(t, env) != 1 {
		t.Errorf("a login must delete the expired rows and add its own, have %d", sessionCount(t, env))
	}
}

func TestACookieThatIsNotASessionIsIgnoredAndCleared(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	for name, value := range map[string]string{
		"not base64":   "%%%",
		"wrong length": "abc",
		"unknown id":   strings.Repeat("A", 43),
	} {
		resp, _ := env.Do(t, http.MethodGet, "/account", nil, "Cookie", sessionCookieName+"="+value)

		if resp.StatusCode != http.StatusSeeOther || len(resp.Cookies()) != 1 || resp.Cookies()[0].MaxAge != -1 {
			t.Errorf("%s: want signed out with the cookie cleared, got %d %v", name, resp.StatusCode, resp.Cookies())
		}
	}
}

func TestAllSessionsOfAnAccountCanBeEnded(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")
	newAuthor(t, env, "bob@example.org", "Bob Lee", "bob-lee")

	loginCookie(t, env, "ann@example.org")
	loginCookie(t, env, "ann@example.org")
	loginCookie(t, env, "bob@example.org")

	id := count(t, env, "SELECT id FROM accounts WHERE email = 'ann@example.org'")

	if err := service.DeleteSessions(context.Background(), int64(id)); err != nil {
		t.Fatal(err)
	}

	if sessionCount(t, env) != 1 {
		t.Errorf("only the sessions of that account may go, have %d left", sessionCount(t, env))
	}
}

func TestLogsNameNeitherAddressNorPassword(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	login(t, env, "ann@example.org", "a wrong password")
	loginCookie(t, env, "ann@example.org")

	cookie := loginCookie(t, env, "ann@example.org")
	csrfToken := pageToken(t, env, cookie)

	env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(cookie))
	env.PostForm(t, "/logout", url.Values{"csrf_token": {csrfToken}}, "Cookie", withCookie(cookie))

	logs := env.Logs.String()

	for _, secret := range []string{"ann@example.org", goodPassword, "a wrong password", linkToken(t, env, 0), cookie.Value, csrfToken} {
		if strings.Contains(logs, secret) {
			t.Errorf("the log must not contain %q", secret)
		}
	}
}

func TestAFailedSessionLookupIsAnErrorNeverSignedOut(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	cookie := loginCookie(t, env, "ann@example.org")

	if err := exec(t, env, "ALTER TABLE sessions RENAME TO sessions_away"); err != nil {
		t.Fatal(err)
	}

	resp, body := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(cookie))

	if resp.StatusCode != http.StatusInternalServerError || len(resp.Cookies()) != 0 || strings.Contains(body, "no such table") {
		t.Errorf("a database error must answer 500, keep the cookie and not show the cause: %d %v %q", resp.StatusCode, resp.Cookies(), body)
	}

	if !strings.Contains(env.Logs.String(), "look up a session") {
		t.Error("the failure must be in the log")
	}
}

func TestTheCSRFTokenIsNotTheSessionID(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	cookie := loginCookie(t, env, "ann@example.org")
	token := pageToken(t, env, cookie)

	if token == cookie.Value || len(token) < 40 {
		t.Errorf("the token must be its own random value of at least 32 bytes, got %q", token)
	}

	if second := pageToken(t, env, loginCookie(t, env, "ann@example.org")); second == token {
		t.Error("every session has its own token")
	}
}

func TestAnAdminSessionEndsAtTheAbsoluteLimitEvenWhenUsed(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	cookie := loginCookie(t, env, "ann@example.org")

	if err := exec(t, env, "UPDATE accounts SET is_admin = 1"); err != nil {
		t.Fatal(err)
	}

	status := func() int {
		resp, _ := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(cookie))

		return resp.StatusCode
	}

	// The session is used every hour, so the idle limit never ends it.
	for elapsed := time.Hour; elapsed < 12*time.Hour; elapsed += time.Hour {
		env.Clock.Advance(time.Hour)

		if status() != http.StatusOK {
			t.Fatalf("an admin session in use must live until the absolute limit, but it ended after %v", elapsed)
		}
	}

	env.Clock.Advance(time.Hour)

	if status() != http.StatusSeeOther || sessionCount(t, env) != 0 {
		t.Errorf("an admin session must end after 12 hours whatever its use, %d rows remain", sessionCount(t, env))
	}
}

func TestExpiredAdminSessionsAreDeletedAtLogin(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")
	newAuthor(t, env, "bob@example.org", "Bob Lee", "bob-lee")

	loginCookie(t, env, "ann@example.org")

	if err := exec(t, env, "UPDATE accounts SET is_admin = 1 WHERE author_id = 'ann-lee'"); err != nil {
		t.Fatal(err)
	}

	env.Clock.Advance(adminIdleLifetime)

	loginCookie(t, env, "bob@example.org")

	if sessionCount(t, env) != 1 {
		t.Errorf("an admin session past its idle limit must go at the next login, have %d rows", sessionCount(t, env))
	}
}
