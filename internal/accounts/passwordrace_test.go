package accounts

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/web/webtest"
)

// loginWhileTheHashChanges starts a login over HTTP and holds it at the password check (every hash slot is taken),
// runs change while it waits, and then lets it go. It returns the answer of the login.
func loginWhileTheHashChanges(t *testing.T, env *webtest.Env, service *Service, change func()) (*http.Response, string) {
	t.Helper()

	type answer struct {
		resp *http.Response
		body string
	}

	fillSlots(service)

	answered := make(chan answer, 1)

	go func() {
		resp, body := loginFrom(t, env, "ann@example.org", goodPassword, ipN(1))

		answered <- answer{resp, body}
	}()

	// The login has counted itself when its row is there; it then reads the account and waits for a slot.
	for range 500 {
		if count(t, env, "SELECT COUNT(*) FROM request_limits WHERE rule = 'login-pair'") > 0 {
			break
		}

		time.Sleep(10 * time.Millisecond)
	}

	time.Sleep(150 * time.Millisecond)
	change()
	freeSlots(service)

	select {
	case a := <-answered:
		return a.resp, a.body
	case <-time.After(10 * time.Second):
		t.Fatal("the login did not answer")

		return nil, ""
	}
}

func slowEnv(t *testing.T) (*webtest.Env, *Service) {
	t.Helper()

	opts := cheapPasswords()
	opts.WaitTimeout = 10 * time.Second

	env, service := newEnv(t, testOptions{password: opts})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	return env, service
}

func TestALoginThatCheckedTheOldPasswordOpensNoSessionAfterAChange(t *testing.T) {
	env, service := slowEnv(t)

	// The stored hash is outdated, so the login also tries to renew it: the renewal and the session both meet the
	// changed password.
	older, err := newPasswordHasher(PasswordConfig{MemoryKiB: 16, Iterations: 1, Parallelism: 1})
	if err != nil {
		t.Fatal(err)
	}

	oldHash, err := older.hash(t.Context(), goodPassword)
	if err != nil {
		t.Fatal(err)
	}

	mustExec(t, env, "UPDATE accounts SET password_hash = ?", oldHash)

	replaced, err := service.passwords.hash(t.Context(), newPassword)
	if err != nil {
		t.Fatal(err)
	}

	resp, body := loginWhileTheHashChanges(t, env, service, func() {
		mustExec(t, env, "UPDATE accounts SET password_hash = ?", replaced)
	})

	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Sign-in failed") || sessionCount(t, env) != 0 {
		t.Errorf("a login that checked a password that was replaced meanwhile must fail: %d, %d sessions", resp.StatusCode, sessionCount(t, env))
	}
}

func TestARightPasswordIsNotRefusedWhenAnotherLoginRenewedTheHashFirst(t *testing.T) {
	env, service := slowEnv(t)

	older, err := newPasswordHasher(PasswordConfig{MemoryKiB: 16, Iterations: 1, Parallelism: 1})
	if err != nil {
		t.Fatal(err)
	}

	oldHash, err := older.hash(t.Context(), goodPassword)
	if err != nil {
		t.Fatal(err)
	}

	mustExec(t, env, "UPDATE accounts SET password_hash = ?", oldHash)

	// The other login of the same person has renewed the hash while this one waited: same password, new parameters.
	renewed, err := service.passwords.hash(t.Context(), goodPassword)
	if err != nil {
		t.Fatal(err)
	}

	resp, body := loginWhileTheHashChanges(t, env, service, func() {
		mustExec(t, env, "UPDATE accounts SET password_hash = ?", renewed)
	})

	if resp.StatusCode != http.StatusSeeOther || sessionCount(t, env) != 1 {
		t.Errorf("a right password must open a session: %d, %d sessions\n%s", resp.StatusCode, sessionCount(t, env), body)
	}

	if queryString(t, env, "SELECT password_hash FROM accounts") != renewed {
		t.Error("the hash of the other login stays")
	}
}
