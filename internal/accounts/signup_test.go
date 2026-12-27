package accounts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/mail"
)

func TestSignupStoresOneLinkAndSendsOneLetter(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	resp, body := signUp(t, env, "  Ann.Lee@EXAMPLE.org ")

	if resp.StatusCode != http.StatusAccepted || !strings.Contains(body, "A letter is on its way") {
		t.Fatalf("want the 202 sign-up page, got %d %q", resp.StatusCode, body)
	}

	if accountCount(t, env) != 0 {
		t.Error("a sign-up creates no account: that happens behind the link")
	}

	if queryString(t, env, "SELECT email FROM signup_links") != "Ann.Lee@example.org" ||
		queryString(t, env, "SELECT email_key FROM signup_links") != "ann.lee@example.org" {
		t.Error("the link row must hold the address trimmed with the domain lowered, and its lower-case key")
	}

	letters := env.Letters(t)

	if len(letters) != 1 || letters[0].To != "Ann.Lee@example.org" || letters[0].Subject != "Your link to create an account" {
		t.Fatalf("want one letter with the link, got %+v", letters)
	}

	if !strings.HasPrefix(letters[0].Text, "To create your account, open this link within 24 hours: https://authors.example.org/create/") ||
		!strings.Contains(letters[0].Text, "If you did not ask for this, ignore this letter.") ||
		!strings.Contains(letters[0].Text, "mndw plugin repository") {
		t.Errorf("unexpected letter text %q", letters[0].Text)
	}

	token := linkToken(t, env, 0)
	want := sha256.Sum256([]byte(token))

	if queryString(t, env, "SELECT lower(hex(token_hash)) FROM signup_links") != hex.EncodeToString(want[:]) {
		t.Error("the database must hold the SHA-256 of the link token, not the token")
	}

	if got, want := count(t, env, "SELECT expires_at FROM signup_links"), toStored(env.Clock.Now().Add(24*time.Hour)); int64(got) != want {
		t.Errorf("the link must expire 24 hours after the sign-up: %d, want %d", got, want)
	}
}

func TestSignupDoesNoPasswordHash(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	newAuthor(t, env, "known@example.org", "Known Person", "known-person")

	for range cap(service.passwords.slots) {
		service.passwords.slots <- struct{}{}
	}

	for _, email := range []string{"new@example.org", "known@example.org", "new@example.org"} {
		if resp, _ := signUp(t, env, email); resp.StatusCode != http.StatusAccepted {
			t.Errorf("%s: with every hash slot taken a sign-up must still answer, got %d", email, resp.StatusCode)
		}
	}
}

// answer is everything of a response that a person or a script could compare.
type answer struct {
	status  int
	body    string
	headers string
	cookies int
}

func answerOf(resp *http.Response, body string) answer {
	var headers []string

	for name, values := range resp.Header {
		if name == "Date" {
			continue
		}

		headers = append(headers, name+"="+strings.Join(values, ","))
	}

	sort.Strings(headers)

	return answer{status: resp.StatusCode, body: body, headers: strings.Join(headers, "\n"), cookies: len(resp.Cookies())}
}

func TestSignupAnswersNewKnownAndRepeatedAddressesTheSame(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "known@example.org", "Known Person", "known-person")

	resp, body := signUp(t, env, "new@example.org")
	want := answerOf(resp, body)

	if want.status != http.StatusAccepted {
		t.Fatalf("control: %d", want.status)
	}

	for name, email := range map[string]string{
		"the same address again":       "new@example.org",
		"the same address, other case": "NEW@Example.org",
		"a known address":              "known@example.org",
		"a known address again":        "known@example.org",
		"a known address, other case":  " Known@EXAMPLE.org ",
	} {
		before := count(t, env, "SELECT COUNT(*) FROM signup_links")

		// Spaced so that no limit is reached: this test is about the answer, not the limits.
		env.Clock.Advance(21 * time.Minute)

		resp, body := signUp(t, env, email)

		if got := answerOf(resp, body); got != want {
			t.Errorf("%s: the answer must be the same page, status, headers and cookies:\n%+v\nwant\n%+v", name, got, want)
		}

		if count(t, env, "SELECT COUNT(*) FROM signup_links") != before+1 {
			t.Errorf("%s: every sign-up must make the same write, one link row", name)
		}
	}
}

func TestTheReviewProbesNoLongerTellAnything(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "victim@example.org", "Victim", "victim")

	// Probe 1: the same form twice, for a registered and for an unregistered address.
	for _, email := range []string{"victim@example.org", "stranger@example.org"} {
		first, firstBody := signUp(t, env, email)
		second, secondBody := signUp(t, env, email)

		if answerOf(first, firstBody) != answerOf(second, secondBody) || second.StatusCode != http.StatusAccepted {
			t.Errorf("%s: sending the form twice must give the same 202 page both times, got %d", email, second.StatusCode)
		}
	}

	// Probe 2: the victim's address, then an own address: nothing a sign-up shows depends on names, because it asks
	// for none. A name is shown as taken only to a person who holds a link.
	resp, body := signUp(t, env, "attacker@example.org")

	if resp.StatusCode != http.StatusAccepted || strings.Contains(body, "in use") {
		t.Errorf("a sign-up must never say that a name is taken: %d %q", resp.StatusCode, body)
	}
}

func TestAKnownAddressGetsALetterWithoutALink(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "known@example.org", "Known Person", "known-person")

	before := len(env.Letters(t))

	signUp(t, env, "known@example.org")

	letters := env.Letters(t)

	if len(letters) != before+1 || letters[before].Subject != "An account already uses this address" {
		t.Fatalf("want the letter for a known address, got %+v", letters)
	}

	if strings.Contains(letters[before].Text, "/create/") || !strings.Contains(letters[before].Text, "If you did not ask for this, ignore this letter.") {
		t.Errorf("the letter must hold no link and say what to do when it was not asked for: %q", letters[before].Text)
	}
}

func TestEarlierLinksStayValidSoAStrangerCannotCancelTheOwnersLink(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	signUp(t, env, "victim@example.org")

	owners := linkToken(t, env, 0)

	// A stranger types the victim's address, twice.
	signUp(t, env, "victim@example.org")
	signUp(t, env, "VICTIM@example.org")

	if count(t, env, "SELECT COUNT(*) FROM signup_links") != 3 {
		t.Fatal("every sign-up must add its own link and leave the earlier ones")
	}

	if resp, body := env.Do(t, http.MethodGet, "/create/"+owners, nil); resp.StatusCode != http.StatusOK || !strings.Contains(body, "<form") {
		t.Errorf("the owner's first link must still work: %d %q", resp.StatusCode, body)
	}
}

func TestALetterThatCannotBeSentGivesOneAnswerAndLeavesNothing(t *testing.T) {
	failing := false

	env, _ := newEnv(t, testOptions{sender: func(real mail.Sender) mail.Sender {
		return senderFunc(func(ctx context.Context, m mail.Message) error {
			if failing {
				return errors.New("provider unavailable")
			}

			return real.Send(ctx, m)
		})
	}})

	newAuthor(t, env, "known@example.org", "Known Person", "known-person")

	failing = true

	links := count(t, env, "SELECT COUNT(*) FROM signup_links")

	var first answer

	for i, email := range []string{"new@example.org", "known@example.org", "new@example.org"} {
		resp, body := signUp(t, env, email)
		got := answerOf(resp, body)

		if got.status != http.StatusServiceUnavailable || !strings.Contains(body, "nothing was saved") {
			t.Fatalf("%s: a letter that fails must answer 503, got %d %q", email, got.status, body)
		}

		if i == 0 {
			first = got
		} else if got != first {
			t.Errorf("%s: a failed letter must answer the same for a new and for a known address", email)
		}
	}

	if count(t, env, "SELECT COUNT(*) FROM signup_links") != links {
		t.Error("a letter that never left must leave no link behind, for a known address as for a new one")
	}

	failing = false

	if resp, _ := signUp(t, env, "new@example.org"); resp.StatusCode != http.StatusAccepted {
		t.Errorf("the person can try again: %d", resp.StatusCode)
	}
}

func TestALetterThatMayHaveLeftKeepsItsLinkAndItsCount(t *testing.T) {
	var (
		firstLink string
		failing   bool
	)

	env, _ := newEnv(t, testOptions{sender: func(real mail.Sender) mail.Sender {
		return senderFunc(func(ctx context.Context, m mail.Message) error {
			if !failing {
				return real.Send(ctx, m)
			}

			if match := linkPattern.FindStringSubmatch(m.Text); match != nil && firstLink == "" {
				firstLink = match[1]
			}

			return fmt.Errorf("the provider did not answer: %w", mail.ErrMaybeTaken)
		})
	}})

	newAuthor(t, env, "known@example.org", "Known Person", "known-person")

	failing = true

	links := count(t, env, "SELECT COUNT(*) FROM signup_links")

	newResp, newBody := signUp(t, env, "new@example.org")
	knownResp, knownBody := signUp(t, env, "known@example.org")

	if newResp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(newBody, "not clear whether the letter left") {
		t.Fatalf("a letter that may have left answers 503 with the page that says so: %d %q", newResp.StatusCode, newBody)
	}

	if answerOf(newResp, newBody) != answerOf(knownResp, knownBody) {
		t.Error("the page must be the same for a new and for a known address")
	}

	if count(t, env, "SELECT COUNT(*) FROM signup_links") != links+2 {
		t.Error("the link of a letter that may have left stays")
	}

	if resp, body := env.Do(t, http.MethodGet, "/create/"+firstLink, nil); resp.StatusCode != http.StatusOK || !strings.Contains(body, "<form") {
		t.Errorf("the link in the letter that may have arrived must work: %d %q", resp.StatusCode, body)
	}

	for range 2 {
		signUp(t, env, "new@example.org")
	}

	if resp, _ := signUp(t, env, "new@example.org"); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("the count stays, so the fourth request in the hour is refused: %d", resp.StatusCode)
	}
}

type senderFunc func(context.Context, mail.Message) error

func (f senderFunc) Send(ctx context.Context, m mail.Message) error { return f(ctx, m) }

func TestClosedSignupRefusesBothSteps(t *testing.T) {
	env, _ := newEnv(t, testOptions{signupClosed: true})

	resp, body := env.Do(t, http.MethodGet, "/signup", nil)

	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "not open") || strings.Contains(body, "<form") {
		t.Errorf("the closed page must say so and offer no form: %d %q", resp.StatusCode, body)
	}

	resp, body = signUp(t, env, "ann@example.org")

	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "not open") {
		t.Errorf("a post must be refused: %d %q", resp.StatusCode, body)
	}

	if count(t, env, "SELECT COUNT(*) FROM signup_links") != 0 || len(env.Letters(t)) != 0 {
		t.Error("a closed sign-up stores and sends nothing")
	}
}

func TestSignupRefusesAnInvalidAddress(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	for _, email := range []string{"", "not an address", "a@localhost", "ann@example.org\r\nBcc: x@y.org"} {
		resp, body := signUp(t, env, email)

		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "Enter a valid e-mail address") {
			t.Errorf("%q: want 400 and the message, got %d", email, resp.StatusCode)
		}
	}

	if count(t, env, "SELECT COUNT(*) FROM signup_links") != 0 || len(env.Letters(t)) != 0 {
		t.Error("an invalid address stores and sends nothing")
	}
}

func TestExpiredLinksAreDeletedAtSignupAtLoginAndAtStart(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	signUp(t, env, "a@example.org")
	signUp(t, env, "b@example.org")
	signUp(t, env, "c@example.org")

	env.Clock.Advance(linkLifetime - time.Second)
	signUp(t, env, "d@example.org")

	if count(t, env, "SELECT COUNT(*) FROM signup_links") != 4 {
		t.Fatal("links must stay until they expire")
	}

	env.Clock.Advance(time.Second)

	// At sign-up: the three expired links go, the new link comes.
	signUp(t, env, "e@example.org")

	if got := count(t, env, "SELECT COUNT(*) FROM signup_links"); got != 2 {
		t.Errorf("a sign-up must delete the expired links, %d rows remain", got)
	}

	// At login.
	env.Clock.Advance(linkLifetime)
	loginCookie(t, env, "ann@example.org")

	if got := count(t, env, "SELECT COUNT(*) FROM signup_links"); got != 0 {
		t.Errorf("a login must delete the expired links, %d rows remain", got)
	}

	// At start: a service made over the same database.
	signUp(t, env, "f@example.org")
	env.Clock.Advance(linkLifetime)

	if _, err := New(Options{
		Store:      env.Store,
		Clock:      env.Clock,
		Logger:     env.Logger,
		Sender:     env.Outbox,
		Catalog:    env.Catalog,
		BaseURL:    "https://authors.example.org",
		SignupOpen: true,
		Password:   cheapPasswords(),
	}); err != nil {
		t.Fatal(err)
	}

	if got := count(t, env, "SELECT COUNT(*) FROM signup_links"); got != 0 {
		t.Errorf("a start must delete the expired links, %d rows remain", got)
	}
}

func TestLetterUsesTheRequestLanguage(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	env.PostForm(t, "/signup", url.Values{"email": {"ann@example.org"}}, "Accept-Language", "ru")

	letters := env.Letters(t)

	if len(letters) != 1 || letters[0].Subject != "Ссылка для создания учётной записи" || !strings.Contains(letters[0].Text, "/create/") {
		t.Errorf("want the Russian letter with the link, got %+v", letters)
	}
}

func TestTheLinkAndTheTokensAreNotInTheLog(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	signUp(t, env, "ann@example.org")

	token := linkToken(t, env, 0)

	env.Do(t, http.MethodGet, "/create/"+token, nil)
	createAccount(t, env, token, "Ann Lee", "ann-lee")
	createAccount(t, env, token, "Ann Lee", "ann-lee")

	logs := env.Logs.String()

	for _, secret := range []string{token, "ann@example.org", goodPassword} {
		if strings.Contains(logs, secret) {
			t.Errorf("the log must not contain %q", secret)
		}
	}
}
