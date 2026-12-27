package accounts

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/mail"
	"github.com/eralde/mndw-authors/internal/web/webtest"
)

const newPassword = "another long passphrase"

var resetPattern = regexp.MustCompile(`/reset/([A-Za-z0-9_-]{43})\b`)

func requestReset(t *testing.T, env *webtest.Env, email string) (*http.Response, string) {
	t.Helper()

	return env.PostForm(t, "/reset", url.Values{"email": {email}})
}

func setPassword(t *testing.T, env *webtest.Env, token, password string) (*http.Response, string) {
	t.Helper()

	return env.PostForm(t, "/reset/"+token, url.Values{"password": {password}})
}

// waitLetters waits for the letters that go out after an answer.
func waitLetters(t *testing.T, service *Service) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)

	defer cancel()

	if err := service.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

// resetToken is the token in the reset link of letter i.
func resetToken(t *testing.T, env *webtest.Env, i int) string {
	t.Helper()

	letters := env.Letters(t)

	if len(letters) <= i {
		t.Fatalf("want at least %d letters, have %d", i+1, len(letters))
	}

	match := resetPattern.FindStringSubmatch(letters[i].Text)

	if match == nil {
		t.Fatalf("letter %d has no reset link: %q", i, letters[i].Text)
	}

	return match[1]
}

// newResetEnv has an account ann@example.org and waits for its letters, so that letter 1 is the first reset letter.
func newResetEnv(t *testing.T, opts testOptions) (*webtest.Env, *Service) {
	t.Helper()

	env, service := newEnv(t, opts)

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	return env, service
}

// gate makes the sender of a test wait: letters sent while it is closed block until release, or until their own
// context ends.
type gate struct {
	closed  atomic.Bool
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
	ended   chan error
}

func newGate() *gate {
	return &gate{started: make(chan struct{}, 8), release: make(chan struct{}), ended: make(chan error, 8)}
}

// end is how the letter that was waiting ended; a letter that never ends fails the test instead of hanging it.
func (g *gate) end(t *testing.T) error {
	t.Helper()

	select {
	case err := <-g.ended:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("the letter did not end")

		return nil
	}
}

func (g *gate) wrap(real mail.Sender) mail.Sender {
	return senderFunc(func(ctx context.Context, m mail.Message) error {
		if !g.closed.Load() {
			return real.Send(ctx, m)
		}

		g.calls.Add(1)

		g.started <- struct{}{}

		select {
		case <-g.release:
			return real.Send(ctx, m)
		case <-ctx.Done():
			g.ended <- ctx.Err()

			return ctx.Err()
		}
	})
}

func TestAResetAnswersKnownAndUnknownAddressesTheSame(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	resp, body := requestReset(t, env, "ann@example.org")
	want := answerOf(resp, body)

	if want.status != http.StatusAccepted {
		t.Fatalf("control: %d", want.status)
	}

	waitLetters(t, service)

	for name, email := range map[string]string{"known again": " ANN@example.org ", "unknown": "nobody@example.org", "unknown again": "nobody@example.org"} {
		before := count(t, env, "SELECT COUNT(*) FROM reset_links")

		env.Clock.Advance(10 * time.Minute)

		resp, body := requestReset(t, env, email)

		if got := answerOf(resp, body); got != want {
			t.Errorf("%s: the answer must be the same page, status, headers and cookies:\n%+v\nwant\n%+v", name, got, want)
		}

		if count(t, env, "SELECT COUNT(*) FROM reset_links") != before+1 {
			t.Errorf("%s: every request must make the same write, one link row", name)
		}
	}

	waitLetters(t, service)

	// Letter 0 is the sign-up letter. Only the known address got a reset letter, two for its two requests.
	letters := env.Letters(t)

	if len(letters) != 3 || letters[1].To != "ann@example.org" || letters[2].To != "ann@example.org" {
		t.Errorf("want two reset letters for the known address and none for the unknown one, got %+v", letters)
	}

	if got := count(t, env, "SELECT COUNT(*) FROM reset_links WHERE account_id IS NULL"); got != 2 {
		t.Errorf("a request for an unknown address must store a row that holds nothing about the address: %d", got)
	}
}

func TestTheResetLetterGoesOutAfterTheAnswer(t *testing.T) {
	g := newGate()

	env, service := newResetEnv(t, testOptions{sender: g.wrap})
	letters := len(env.Letters(t))

	g.closed.Store(true)

	// The answer comes back while the sender is still stuck: its time cannot show whether a letter is sent.
	if resp, _ := requestReset(t, env, "ann@example.org"); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("want 202, got %d", resp.StatusCode)
	}

	select {
	case <-g.started:
	case <-time.After(time.Second):
		t.Fatal("the letter was never handed to the sender")
	}

	if len(env.Letters(t)) != letters {
		t.Error("the letter must not be out yet")
	}

	close(g.release)
	waitLetters(t, service)

	if len(env.Letters(t)) != letters+1 {
		t.Error("the letter must go out after the answer")
	}
}

func TestAnUnknownAddressIsNeverHandedToTheSender(t *testing.T) {
	g := newGate()

	env, service := newResetEnv(t, testOptions{sender: g.wrap})

	g.closed.Store(true)

	requestReset(t, env, "nobody@example.org")
	waitLetters(t, service)

	if g.calls.Load() != 0 {
		t.Error("no letter is sent for an address that no account uses")
	}
}

func TestAResetLetterThatCannotBeSentIsSeenOnlyInTheLog(t *testing.T) {
	env, service := newResetEnv(t, testOptions{sender: func(real mail.Sender) mail.Sender {
		return senderFunc(func(ctx context.Context, m mail.Message) error {
			if strings.Contains(m.Subject, "new password") {
				return errors.New("provider unavailable")
			}

			return real.Send(ctx, m)
		})
	}})

	resp, body := requestReset(t, env, "ann@example.org")
	other, otherBody := requestReset(t, env, "nobody@example.org")

	waitLetters(t, service)

	if answerOf(resp, body) != answerOf(other, otherBody) {
		t.Error("the person must see the same page whether the letter could be sent or not")
	}

	if !strings.Contains(env.Logs.String(), "send a letter") || !strings.Contains(env.Logs.String(), "account=1") ||
		strings.Contains(env.Logs.String(), "ann@example.org") {
		t.Errorf("the log must say that the letter failed, with the account id and without the address:\n%s", env.Logs.String())
	}
}

func TestALetterAfterTheAnswerHasItsOwnTimeLimitAndShutdownFinishesIt(t *testing.T) {
	g := newGate()

	env, service := newResetEnv(t, testOptions{sender: g.wrap, letterTimeout: 20 * time.Millisecond})

	g.closed.Store(true)

	requestReset(t, env, "ann@example.org")

	if err := g.end(t); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a letter that takes too long must be canceled by its own limit: %v", err)
	}

	waitLetters(t, service)

	// Shutdown: a letter still running when the wait ends is canceled and Wait returns.
	g.closed.Store(false)

	slow, slowService := newResetEnv(t, testOptions{sender: g.wrap, letterTimeout: time.Minute})

	g.closed.Store(true)
	requestReset(t, slow, "ann@example.org")

	select {
	case <-g.started:
	case <-time.After(2 * time.Second):
		t.Fatal("the letter was never handed to the sender")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)

	defer cancel()

	if err := slowService.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Wait must give up when its time ends: %v", err)
	}

	if err := g.end(t); !errors.Is(err, context.Canceled) {
		t.Errorf("the letter still running must be canceled: %v", err)
	}
}

func TestResetNeedsAMailSender(t *testing.T) {
	env, _ := newEnv(t, testOptions{signupClosed: true, noSender: true})

	if resp, body := env.Do(t, http.MethodGet, "/reset", nil); resp.StatusCode != http.StatusOK || !strings.Contains(body, "not available yet") {
		t.Errorf("the page must say that reset is not available: %d %q", resp.StatusCode, body)
	}

	if resp, _ := requestReset(t, env, "ann@example.org"); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("a request cannot be served without a mail provider: %d", resp.StatusCode)
	}

	if count(t, env, "SELECT COUNT(*) FROM reset_links")+count(t, env, "SELECT COUNT(*) FROM request_limits") != 0 {
		t.Error("an unavailable reset stores and counts nothing")
	}
}

func TestTheResetLinkIsHashedAndWorksOnceForAnHour(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	requestReset(t, env, "ann@example.org")
	waitLetters(t, service)

	token := resetToken(t, env, 1)

	if queryString(t, env, "SELECT lower(hex(token_hash)) FROM reset_links") != hex.EncodeToString(hashToken(token)) {
		t.Error("the database must hold the SHA-256 of the token, not the token")
	}

	if got, want := int64(count(t, env, "SELECT expires_at FROM reset_links")), toStored(env.Clock.Now().Add(time.Hour)); got != want {
		t.Errorf("the link must expire an hour after the request: %d, want %d", got, want)
	}

	env.Clock.Advance(time.Hour - time.Second)

	if _, body := env.Do(t, http.MethodGet, "/reset/"+token, nil); !strings.Contains(body, "<form") {
		t.Error("the link works until the hour is over")
	}

	env.Clock.Advance(time.Second)

	if _, body := env.Do(t, http.MethodGet, "/reset/"+token, nil); strings.Contains(body, "<form") {
		t.Error("the link is dead after an hour")
	}

	if resp, _ := setPassword(t, env, token, newPassword); resp.StatusCode != http.StatusOK {
		t.Errorf("a dead link must not set a password: %d", resp.StatusCode)
	}
}

func TestTheLinkPageChangesNothingAndNamesTheAddress(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	requestReset(t, env, "ann@example.org")
	waitLetters(t, service)

	token := resetToken(t, env, 1)
	before := queryString(t, env, "SELECT password_hash FROM accounts")
	links := count(t, env, "SELECT COUNT(*) FROM reset_links")

	for range 2 {
		if resp, body := env.Do(t, http.MethodGet, "/reset/"+token, nil); resp.StatusCode != http.StatusOK || !strings.Contains(body, "ann@example.org") {
			t.Fatalf("the page must show the address: %d %q", resp.StatusCode, body)
		}
	}

	if queryString(t, env, "SELECT password_hash FROM accounts") != before || count(t, env, "SELECT COUNT(*) FROM reset_links") != links {
		t.Error("opening the link must change nothing")
	}
}

func TestAnExpiredUsedAndUnknownResetLinkGiveOnePage(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	requestReset(t, env, "ann@example.org")
	requestReset(t, env, "ann@example.org")
	waitLetters(t, service)

	used, expired := resetToken(t, env, 1), resetToken(t, env, 2)

	if resp, _ := setPassword(t, env, used, newPassword); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("control: %d", resp.StatusCode)
	}

	env.Clock.Advance(2 * time.Hour)

	pages := map[string]answer{}

	for name, token := range map[string]string{"used": used, "expired": expired, "unknown": strings.Repeat("a", 43)} {
		get, getBody := env.Do(t, http.MethodGet, "/reset/"+token, nil)
		post, postBody := setPassword(t, env, token, newPassword)

		pages[name+" get"], pages[name+" post"] = answerOf(get, getBody), answerOf(post, postBody)
	}

	for name, page := range pages {
		if page != pages["used get"] || page.status != http.StatusOK || strings.Contains(page.body, "<form") {
			t.Errorf("%s: one page for every dead link: %+v", name, page)
		}
	}
}

func TestEarlierLinksStayValidUntilOneIsUsedThenAllEnd(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	for range 3 {
		requestReset(t, env, "ann@example.org")
	}

	waitLetters(t, service)

	first, second, third := resetToken(t, env, 1), resetToken(t, env, 2), resetToken(t, env, 3)

	if _, body := env.Do(t, http.MethodGet, "/reset/"+first, nil); !strings.Contains(body, "<form") {
		t.Fatal("a newer request must not end an older link")
	}

	if resp, _ := setPassword(t, env, second, newPassword); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("the second link must work: %d", resp.StatusCode)
	}

	for _, token := range []string{first, second, third} {
		if _, body := env.Do(t, http.MethodGet, "/reset/"+token, nil); strings.Contains(body, "<form") {
			t.Errorf("using one link must end all of them")
		}
	}
}

func TestAResetWorksWhileSignUpIsClosed(t *testing.T) {
	env, service := newEnv(t, testOptions{signupClosed: true})

	seeded := seedAccounts(t, env, service, 1)

	requestReset(t, env, seeded[0].email)
	waitLetters(t, service)

	if resp, _ := setPassword(t, env, resetToken(t, env, 0), newPassword); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("a reset must work with sign-up closed: %d", resp.StatusCode)
	}
}

func TestSettingTheNewPasswordEndsEverySessionAndSignsNobodyIn(t *testing.T) {
	for _, admin := range []bool{false, true} {
		name := "author"

		if admin {
			name = "admin"
		}

		t.Run(name, func(t *testing.T) {
			env, service := newResetEnv(t, testOptions{})

			if admin {
				mustExec(t, env, "UPDATE accounts SET is_admin = 1")
			}

			loginCookie(t, env, "ann@example.org")
			loginCookie(t, env, "ann@example.org")

			requestReset(t, env, "ann@example.org")
			waitLetters(t, service)

			resp, _ := setPassword(t, env, resetToken(t, env, 1), newPassword)

			if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login?reset=1" {
				t.Fatalf("want a redirect to the sign-in page, got %d %q", resp.StatusCode, resp.Header.Get("Location"))
			}

			if len(resp.Cookies()) != 0 || sessionCount(t, env) != 0 {
				t.Errorf("a reset must open no session and end all of them: %d cookies, %d sessions", len(resp.Cookies()), sessionCount(t, env))
			}

			if resp, _ := login(t, env, "ann@example.org", goodPassword); resp.StatusCode != http.StatusOK {
				t.Error("the old password must not work")
			}

			if resp, _ := login(t, env, "ann@example.org", newPassword); resp.StatusCode != http.StatusSeeOther {
				t.Error("the new password must work")
			}

			if _, body := env.Do(t, http.MethodGet, "/login?reset=1", nil); !strings.Contains(body, "Your password was changed") {
				t.Error("the sign-in page after a reset must say so")
			}
		})
	}
}

func mustExec(t *testing.T, env *webtest.Env, query string, args ...any) {
	t.Helper()

	if _, err := env.Store.DB().Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestAResetThatFindsNoHashSlotTakesItsCountBack(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	requestReset(t, env, "ann@example.org")
	waitLetters(t, service)

	token := resetToken(t, env, 1)

	mustExec(t, env, "DELETE FROM request_limits")
	fillSlots(service)

	resp, _ := setPassword(t, env, token, newPassword)

	freeSlots(service)

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("want the busy page, got %d", resp.StatusCode)
	}

	if got := count(t, env, "SELECT COUNT(*) FROM request_limits"); got != 0 {
		t.Errorf("a new password that was not hashed leaves no count: %d rows", got)
	}

	if resp, _ = setPassword(t, env, token, newPassword); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("the link is still good: %d", resp.StatusCode)
	}
}

func TestTheNewPasswordFormOfASignedInPersonCarriesTheSessionToken(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	cookie := loginCookie(t, env, "ann@example.org")
	csrf := pageToken(t, env, cookie)

	requestReset(t, env, "ann@example.org")
	waitLetters(t, service)

	token := resetToken(t, env, 1)

	_, page := env.Do(t, http.MethodGet, "/reset/"+token, nil, "Cookie", withCookie(cookie))

	match := csrfPattern.FindStringSubmatch(page)

	if match == nil || match[1] != csrf {
		t.Fatalf("the form must carry the token of the session:\n%s", page)
	}

	form := url.Values{"password": {newPassword}, "csrf_token": {match[1]}}

	if resp, _ := env.PostForm(t, "/reset/"+token, form, "Cookie", withCookie(cookie)); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("a signed-in person who sends the form as it was shown must get through: %d", resp.StatusCode)
	}
}

func TestThePasswordRulesOfAResetAreThoseOfToday(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	requestReset(t, env, "ann@example.org")
	waitLetters(t, service)

	token := resetToken(t, env, 1)

	for name, password := range map[string]string{"nine characters": strings.Repeat("a", 9), "too long": strings.Repeat("a", 201)} {
		resp, body := setPassword(t, env, token, password)

		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "<form") || strings.Contains(body, password) {
			t.Errorf("%s: want 400 with the form and no password in it, got %d", name, resp.StatusCode)
		}
	}

	if resp, _ := setPassword(t, env, token, strings.Repeat("a", 10)); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("ten characters are enough, and the refusals left the link alone: %d", resp.StatusCode)
	}
}

func TestTheLinkIsCheckedBeforeTheHashAndAgainInTheTransaction(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	requestReset(t, env, "ann@example.org")
	requestReset(t, env, "ann@example.org")
	waitLetters(t, service)

	live, other := resetToken(t, env, 1), resetToken(t, env, 2)

	fillSlots(service)

	if resp, _ := setPassword(t, env, strings.Repeat("a", 43), newPassword); resp.StatusCode != http.StatusOK {
		t.Errorf("a dead link answers at once, before any hash slot: %d", resp.StatusCode)
	}

	if resp, _ := setPassword(t, env, live, newPassword); resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Errorf("a live link waits for a slot like any password: %d", resp.StatusCode)
	}

	freeSlots(service)

	hash, err := service.passwords.hash(context.Background(), newPassword)
	if err != nil {
		t.Fatal(err)
	}

	accountID := int64(count(t, env, "SELECT id FROM accounts"))
	before := queryString(t, env, "SELECT password_hash FROM accounts")

	// The link was good when the request began and is gone when the transaction starts: used by another request, then
	// expired.
	mustExec(t, env, "DELETE FROM reset_links WHERE token_hash = ?", hashToken(live))

	if err = service.setPasswordFromLink(context.Background(), live, accountID, hash); !errors.Is(err, errLinkDead) {
		t.Errorf("a link used meanwhile must not write: %v", err)
	}

	env.Clock.Advance(2 * time.Hour)

	if err = service.setPasswordFromLink(context.Background(), other, accountID, hash); !errors.Is(err, errLinkDead) {
		t.Errorf("a link that expired meanwhile must not write: %v", err)
	}

	if queryString(t, env, "SELECT password_hash FROM accounts") != before {
		t.Error("no refusal may change the hash")
	}
}

func TestSettingThePasswordClearsTheLoginCountersOfTheAddress(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	for range 10 {
		loginFrom(t, env, "ann@example.org", "wrong password", ipN(1))
	}

	if resp, _ := loginFrom(t, env, "ann@example.org", goodPassword, ipN(1)); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("control: the owner is locked out: %d", resp.StatusCode)
	}

	loginFrom(t, env, "bob@example.org", "wrong password", ipN(1))

	// Failures from many clients have filled the counter of the address as well.
	fill(t, env, "login-address", "ann@example.org")

	if resp, _ := loginFrom(t, env, "ann@example.org", goodPassword, ipN(2)); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("control: the address is locked for every client: %d", resp.StatusCode)
	}

	requestReset(t, env, "ann@example.org")
	waitLetters(t, service)
	setPassword(t, env, resetToken(t, env, 1), newPassword)

	if resp, _ := loginFrom(t, env, "ann@example.org", newPassword, ipN(1)); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("a reset must let the locked-out owner in from the client that was locked: %d", resp.StatusCode)
	}

	if resp, _ := loginFrom(t, env, "ann@example.org", newPassword, ipN(3)); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("a reset must clear the counter of the address for every client: %d", resp.StatusCode)
	}

	if got := count(t, env, "SELECT COUNT(*) FROM request_limits WHERE rule = 'login-pair' AND key = '"+ipN(1)+"|bob@example.org'"); got != 1 {
		t.Error("the counters of other addresses stay")
	}

	if got := count(t, env, "SELECT COUNT(*) FROM request_limits WHERE rule = 'login-client' AND key = '"+ipN(1)+"'"); got != 1 {
		t.Error("the counter of the client stays")
	}
}

func TestADeletedAccountHasNoReset(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	requestReset(t, env, "ann@example.org")
	waitLetters(t, service)

	token := resetToken(t, env, 1)

	mustExec(t, env, "UPDATE accounts SET email = NULL, email_key = NULL, password_hash = NULL")

	if _, body := env.Do(t, http.MethodGet, "/reset/"+token, nil); strings.Contains(body, "<form") {
		t.Error("the link of a deleted account must be dead")
	}

	if resp, _ := setPassword(t, env, token, newPassword); resp.StatusCode != http.StatusOK || queryString(t, env, "SELECT password_hash FROM accounts") != "" {
		t.Errorf("a deleted account must get no password: %d", resp.StatusCode)
	}

	before := len(env.Letters(t))

	requestReset(t, env, "ann@example.org")
	waitLetters(t, service)

	if len(env.Letters(t)) != before {
		t.Error("a deleted account's old address gets no letter")
	}
}

func TestExpiredResetLinksAreDeletedAtStartAtARequestAndAtLogin(t *testing.T) {
	env, _ := newResetEnv(t, testOptions{})

	expire := func() {
		mustExec(t, env, "INSERT INTO reset_links (token_hash, account_id, expires_at) VALUES (?, NULL, ?)", hashToken("old"+env.Clock.Now().String()), toStored(env.Clock.Now()))
	}

	expire()
	requestReset(t, env, "nobody@example.org")

	if got := count(t, env, "SELECT COUNT(*) FROM reset_links WHERE account_id IS NULL AND expires_at <= "+strconv.FormatInt(toStored(env.Clock.Now()), 10)); got != 0 {
		t.Errorf("a request must delete expired links: %d left", got)
	}

	expire()
	loginCookie(t, env, "ann@example.org")

	if got := count(t, env, "SELECT COUNT(*) FROM reset_links WHERE expires_at <= "+strconv.FormatInt(toStored(env.Clock.Now()), 10)); got != 0 {
		t.Errorf("a login must delete expired links: %d left", got)
	}

	expire()

	if _, err := New(Options{
		Store: env.Store, Clock: env.Clock, Logger: env.Logger, Catalog: env.Catalog, BaseURL: "https://authors.example.org",
		Password: cheapPasswords(),
	}); err != nil {
		t.Fatal(err)
	}

	if got := count(t, env, "SELECT COUNT(*) FROM reset_links WHERE expires_at <= "+strconv.FormatInt(toStored(env.Clock.Now()), 10)); got != 0 {
		t.Errorf("start must delete expired links: %d left", got)
	}
}
