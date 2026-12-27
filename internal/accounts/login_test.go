package accounts

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestLoginGivesOneAnswerForUnknownAndWrong(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")
	signUp(t, env, "bob@example.org")

	wrongResp, want := login(t, env, "ann@example.org", "not the password")

	// The address is compared in lower case: the same person may type it in another case.
	if resp, _ := login(t, env, " ANN@Example.ORG ", goodPassword); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("an address in another case must log in, got %d", resp.StatusCode)
	}

	attempts := map[string][2]string{
		"unknown address":                 {"nobody@example.org", goodPassword},
		"invalid address":                 {"not an address", goodPassword},
		"an address that only has a link": {"bob@example.org", goodPassword},
	}

	for name, a := range attempts {
		resp, body := login(t, env, a[0], a[1])

		if resp.StatusCode != wrongResp.StatusCode || body != want || len(resp.Cookies()) != 0 {
			t.Errorf("%s: want the page of a wrong password, got %d %q", name, resp.StatusCode, body)
		}
	}

	if wrongResp.StatusCode != http.StatusOK || !strings.Contains(want, "Sign-in failed") || strings.Contains(want, "confirm") {
		t.Errorf("the shared answer must say only that the sign-in failed: %d %q", wrongResp.StatusCode, want)
	}
}

func TestLoginOfAnUnknownAddressCostsAHash(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	for range cap(service.passwords.slots) {
		service.passwords.slots <- struct{}{}
	}

	for _, email := range []string{"nobody@example.org", "not an address"} {
		if resp, _ := login(t, env, email, goodPassword); resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
			t.Errorf("%q: an unknown address must wait for a hash slot like a known one, got %d", email, resp.StatusCode)
		}
	}
}

func TestLoginRenewsAHashMadeWithOlderParameters(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	older, err := newPasswordHasher(PasswordConfig{MemoryKiB: 16, Iterations: 1, Parallelism: 1})
	if err != nil {
		t.Fatal(err)
	}

	oldHash, err := older.hash(context.Background(), goodPassword)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = env.Store.DB().Exec("UPDATE accounts SET password_hash = ?", oldHash); err != nil {
		t.Fatal(err)
	}

	if resp, _ := login(t, env, "ann@example.org", "wrong password"); resp.StatusCode != http.StatusOK ||
		queryString(t, env, "SELECT password_hash FROM accounts") != oldHash {
		t.Fatal("a failed login must leave the hash alone")
	}

	if resp, _ := login(t, env, "ann@example.org", goodPassword); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("the old hash must still log in: %d", resp.StatusCode)
	}

	renewed := queryString(t, env, "SELECT password_hash FROM accounts")

	ok, outdated, err := service.passwords.verify(context.Background(), renewed, goodPassword)
	if err != nil || !ok || outdated || renewed == oldHash {
		t.Errorf("the hash must be renewed with the current parameters: %t %t %v", ok, outdated, err)
	}
}

func TestLoginRedirectsOnlyToThisSite(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	cases := map[string]string{
		"/account":                 "/account",
		"/account?tab=plugins":     "/account?tab=plugins",
		"":                         "/account",
		"//attacker.example":       "/account",
		"//attacker.example/path":  "/account",
		"/\\attacker.example":      "/account",
		"\\\\attacker.example":     "/account",
		"\\attacker.example":       "/account",
		"https://attacker.example": "/account",
		"http:attacker.example":    "/account",
		"javascript:alert(1)":      "/account",
		"/%2f/attacker.example":    "/account",
		"/\t/attacker.example":     "/account",
		" //attacker.example":      "/account",
		"attacker.example":         "/account",
	}

	for next, want := range cases {
		resp, body := env.PostForm(t, "/login", url.Values{
			"email":    {"ann@example.org"},
			"password": {goodPassword},
			"next":     {next},
		})

		if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != want {
			t.Errorf("next=%q: want a redirect to %q, got %d %q %q", next, want, resp.StatusCode, resp.Header.Get("Location"), body)
		}
	}
}

func TestLoginPageDoesNotCarryAnOutsideAddress(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	_, page := env.Do(t, http.MethodGet, "/login?next=//attacker.example", nil)

	if strings.Contains(page, "attacker.example") || !strings.Contains(page, `name="next" value="/account"`) {
		t.Errorf("the form must fall back to the default page: %q", page)
	}
}

func TestLoginEndsTheSessionThePersonAlreadyHad(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	old := loginCookie(t, env, "ann@example.org")

	resp, _ := env.PostForm(t, "/login", url.Values{
		"email":      {"ann@example.org"},
		"password":   {goodPassword},
		"csrf_token": {pageToken(t, env, old)},
	}, "Cookie", withCookie(old))

	if resp.StatusCode != http.StatusSeeOther || sessionCount(t, env) != 1 {
		t.Fatalf("a login that carries a session cookie must replace that session: %d, %d sessions", resp.StatusCode, sessionCount(t, env))
	}

	if resp, _ := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(old)); resp.StatusCode != http.StatusSeeOther {
		t.Error("the old session id must stop working")
	}
}

func TestLoginAndSignupHaveNoSessionSoAnotherSitesFormIsRefused(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	for _, header := range [][]string{
		{"Origin", "https://attacker.example"},
		{"Sec-Fetch-Site", "cross-site"},
	} {
		resp, _ := env.PostForm(t, "/login", url.Values{"email": {"ann@example.org"}, "password": {goodPassword}}, header...)

		if resp.StatusCode != http.StatusForbidden || len(resp.Cookies()) != 0 || sessionCount(t, env) != 0 {
			t.Errorf("%v: a cross-site login must be refused before it signs anyone in, got %d", header, resp.StatusCode)
		}

		resp, _ = env.PostForm(t, "/signup", url.Values{"email": {"bob@example.org"}}, header...)

		if resp.StatusCode != http.StatusForbidden || len(env.Letters(t)) != 1 {
			t.Errorf("%v: a cross-site sign-up must be refused and send nothing, got %d", header, resp.StatusCode)
		}
	}
}

func TestSignedInFormsCarryTheSessionToken(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	c := loginCookie(t, env, "ann@example.org")
	token := pageToken(t, env, c)

	for _, path := range []string{"/login", "/signup"} {
		_, page := env.Do(t, http.MethodGet, path, nil, "Cookie", withCookie(c))

		if !strings.Contains(page, `name="csrf_token" value="`+token+`"`) {
			t.Errorf("%s: a signed-in person's form must carry their token, or the post is refused", path)
		}
	}

	resp, _ := env.PostForm(t, "/login", url.Values{"email": {"ann@example.org"}, "password": {goodPassword}}, "Cookie", withCookie(c))

	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("a signed-in post to /login without the token must be refused, got %d", resp.StatusCode)
	}
}

func TestRenewingAHashNeverOverwritesANewerPassword(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	stale := loginRecord{id: int64(count(t, env, "SELECT id FROM accounts")), hash: queryString(t, env, "SELECT password_hash FROM accounts")}

	newer, err := service.passwords.hash(context.Background(), "the password chosen meanwhile")
	if err != nil {
		t.Fatal(err)
	}

	if err = exec(t, env, "UPDATE accounts SET password_hash = ?", newer); err != nil {
		t.Fatal(err)
	}

	if _, err = service.renewHash(context.Background(), stale, goodPassword); err != nil {
		t.Fatal(err)
	}

	if queryString(t, env, "SELECT password_hash FROM accounts") != newer {
		t.Error("a renewal made from an old hash must leave a newer password alone")
	}
}

func TestARightPasswordLogsInEvenWhenTheRenewalFails(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	older, _ := newPasswordHasher(PasswordConfig{MemoryKiB: 16, Iterations: 1, Parallelism: 1})

	oldHash, err := older.hash(context.Background(), goodPassword)
	if err != nil {
		t.Fatal(err)
	}

	if err = exec(t, env, "UPDATE accounts SET password_hash = ?", oldHash); err != nil {
		t.Fatal(err)
	}

	// Any failure of the renewal (no free slot, a locked database) takes the same path.
	if err = exec(t, env, "CREATE TRIGGER no_renewal BEFORE UPDATE OF password_hash ON accounts BEGIN SELECT RAISE(ABORT, 'locked'); END"); err != nil {
		t.Fatal(err)
	}

	resp, body := login(t, env, "ann@example.org", goodPassword)

	if resp.StatusCode != http.StatusSeeOther || len(resp.Cookies()) != 1 {
		t.Fatalf("the person must be let in: %d %q", resp.StatusCode, body)
	}

	if !strings.Contains(env.Logs.String(), "renew a password hash") || queryString(t, env, "SELECT password_hash FROM accounts") != oldHash {
		t.Error("the failure must be logged and the old hash kept for the next login")
	}
}

func TestAStoredHashThatCannotBeReadRefusesTheLoginAndIsLogged(t *testing.T) {
	for name, stored := range map[string]string{
		"garbage":    "not a hash",
		"no passes":  "$argon2id$v=19$m=8,t=0,p=1$c2FsdHNhbHQ$AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8",
		"too costly": "$argon2id$v=19$m=262145,t=1,p=1$c2FsdHNhbHQ$AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8",
	} {
		t.Run(name, func(t *testing.T) {
			env, _ := newEnv(t, testOptions{})

			newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

			wrong, want := login(t, env, "nobody@example.org", goodPassword)

			if err := exec(t, env, "UPDATE accounts SET password_hash = ?", stored); err != nil {
				t.Fatal(err)
			}

			resp, body := login(t, env, "ann@example.org", goodPassword)

			if resp.StatusCode != wrong.StatusCode || body != want || len(resp.Cookies()) != 0 {
				t.Errorf("a hash that cannot be read must refuse like a wrong password: %d %q", resp.StatusCode, body)
			}

			if !strings.Contains(env.Logs.String(), "stored password hash cannot be read") {
				t.Error("the damaged row must show in the log")
			}
		})
	}
}
