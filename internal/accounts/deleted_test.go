package accounts

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/eralde/mndw-authors/internal/web/webtest"
)

func exec(t *testing.T, env *webtest.Env, query string, args ...any) error {
	t.Helper()

	_, err := env.Store.DB().ExecContext(context.Background(), query, args...)

	return err
}

// removeAddressAndPassword is what the deletion of an account does to its row: the row stays, the address and the
// password go.
func removeAddressAndPassword(t *testing.T, env *webtest.Env, id int) {
	t.Helper()

	if err := exec(t, env, "UPDATE accounts SET email = NULL, email_key = NULL, password_hash = NULL WHERE id = ?", id); err != nil {
		t.Fatalf("the table must allow an account without address and password: %v", err)
	}
}

func TestAnAccountWithoutAddressAndPasswordIsNoAccount(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	cookie := loginCookie(t, env, "ann@example.org")
	id := count(t, env, "SELECT id FROM accounts WHERE author_id = 'ann-lee'")

	removeAddressAndPassword(t, env, id)

	if resp, _ := login(t, env, "ann@example.org", goodPassword); resp.StatusCode != http.StatusOK {
		t.Errorf("login with the old address must fail like an unknown address, got %d", resp.StatusCode)
	}

	resp, _ := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(cookie))

	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Errorf("the session of such a row must not sign anybody in, got %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// The address is free again: a link for it creates an account, with another name and ID.
	before := len(env.Letters(t))

	if resp, _ := signUp(t, env, "ann@example.org"); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("sign-up for the freed address: %d", resp.StatusCode)
	}

	token := linkToken(t, env, before)

	if len(env.Letters(t)[before].Text) == 0 || strings.Contains(env.Letters(t)[before].Subject, "already") {
		t.Errorf("the freed address must get a link letter, got %+v", env.Letters(t)[before])
	}

	if resp, _ := createAccount(t, env, token, "Ann Lee", "ann-other"); resp.StatusCode != http.StatusConflict {
		t.Errorf("the deleted account keeps its display name, got %d", resp.StatusCode)
	}

	if resp, _ := createAccount(t, env, token, "Ann Other", "ann-lee"); resp.StatusCode != http.StatusConflict {
		t.Errorf("the deleted account keeps its author ID, got %d", resp.StatusCode)
	}

	if resp, _ := createAccount(t, env, token, "Ann Other", "ann-other"); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("the freed address can create an account again, got %d", resp.StatusCode)
	}
}

func TestTheTableRefusesHalfAnAccountWithoutAddress(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	for name, query := range map[string]string{
		"no address":       "UPDATE accounts SET email = NULL",
		"no key":           "UPDATE accounts SET email_key = NULL",
		"no password":      "UPDATE accounts SET password_hash = NULL",
		"address and key":  "UPDATE accounts SET email = NULL, email_key = NULL",
		"address and hash": "UPDATE accounts SET email = NULL, password_hash = NULL",
	} {
		if err := exec(t, env, query); err == nil {
			t.Errorf("%s: the table must refuse a row with only some of address, key and password set", name)
		}
	}
}

func TestTheIDOfADeletedAccountIsNeverGivenAgain(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	first := count(t, env, "SELECT id FROM accounts")

	// The row with the highest id goes (a real deletion keeps the row; this is the case the table must also survive).
	if err := exec(t, env, "DELETE FROM accounts"); err != nil {
		t.Fatal(err)
	}

	newAuthor(t, env, "bob@example.org", "Bob Lee", "bob-lee")

	if second := count(t, env, "SELECT id FROM accounts"); second <= first {
		t.Errorf("the next account got id %d after id %d was deleted: an ID must never be given twice", second, first)
	}
}
