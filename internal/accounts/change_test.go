package accounts

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/mail"
	"github.com/eralde/mndw-authors/internal/web/webtest"
)

// resetPagePattern is the address of the page that asks for a reset, which acts on nothing, and not of a token.
var resetPagePattern = regexp.MustCompile(`https://authors\.example\.org/reset[^/A-Za-z0-9_-]`)

func changePassword(t *testing.T, env *webtest.Env, cookie *http.Cookie, csrf, current, next string, header ...string) (*http.Response, string) {
	t.Helper()

	form := url.Values{"current_password": {current}, "new_password": {next}, "csrf_token": {csrf}}

	return env.PostForm(t, "/account/password", form, append([]string{"Cookie", withCookie(cookie)}, header...)...)
}

func sessionCookieOf(resp *http.Response) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookieName {
			return c
		}
	}

	return nil
}

func TestChangingThePasswordEndsOtherSessionsRenewsThisOneAndEndsResetLinks(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	other := loginCookie(t, env, "ann@example.org")
	mine := loginCookie(t, env, "ann@example.org")
	csrf := pageToken(t, env, mine)

	requestReset(t, env, "ann@example.org")
	waitLetters(t, service)

	token := resetToken(t, env, 1)

	env.Clock.Advance(30 * time.Minute)

	resp, _ := changePassword(t, env, mine, csrf, goodPassword, newPassword)

	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/account?changed=1" {
		t.Fatalf("want a redirect to the account page, got %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	renewed := sessionCookieOf(resp)

	if renewed == nil || renewed.Value == mine.Value {
		t.Fatal("this session must go on under a new id")
	}

	// The cookie ends when the session's absolute lifetime does: a change does not restart it.
	if want := webtest.Start.Add(authorAbsoluteLifetime).Unix(); renewed.Expires.Unix() != want {
		t.Errorf("the cookie must end at %d, got %d", want, renewed.Expires.Unix())
	}

	for name, cookie := range map[string]*http.Cookie{"another session": other, "the old id": mine} {
		if resp, _ := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(cookie)); resp.StatusCode != http.StatusSeeOther {
			t.Errorf("%s must be dead: %d", name, resp.StatusCode)
		}
	}

	if resp, body := env.Do(t, http.MethodGet, "/account?changed=1", nil, "Cookie", withCookie(renewed)); resp.StatusCode != http.StatusOK || !strings.Contains(body, "Your password was changed") {
		t.Errorf("the renewed session must work and say so: %d", resp.StatusCode)
	}

	if pageToken(t, env, renewed) == csrf {
		t.Error("the new session needs a new CSRF token")
	}

	if resp, _ := changePassword(t, env, renewed, csrf, newPassword, goodPassword); resp.StatusCode != http.StatusForbidden {
		t.Errorf("the old CSRF token must not work: %d", resp.StatusCode)
	}

	if _, body := env.Do(t, http.MethodGet, "/reset/"+token, nil); strings.Contains(body, "<form") {
		t.Error("a change must end every reset link of the account")
	}

	if resp, _ := login(t, env, "ann@example.org", goodPassword); resp.StatusCode != http.StatusOK {
		t.Error("the old password must not work")
	}

	if resp, _ := login(t, env, "ann@example.org", newPassword); resp.StatusCode != http.StatusSeeOther {
		t.Error("the new password must work")
	}
}

func TestOrdinaryPasswordChangeKeepsSessionCreationTime(t *testing.T) {
	env, _ := newResetEnv(t, testOptions{})
	cookie := loginCookie(t, env, "ann@example.org")
	var before int64

	if err := env.Store.DB().QueryRow("SELECT created_at FROM sessions").Scan(&before); err != nil {
		t.Fatal(err)
	}

	csrf := pageToken(t, env, cookie)

	env.Clock.Advance(11 * time.Minute)

	resp, _ := changePassword(t, env, cookie, csrf, goodPassword, newPassword)

	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("ordinary password change must succeed: %d", resp.StatusCode)
	}

	var after int64

	if err := env.Store.DB().QueryRow("SELECT created_at FROM sessions").Scan(&after); err != nil {
		t.Fatal(err)
	}

	if after != before {
		t.Fatalf("an ordinary password change must preserve session creation time: before %d, after %d", before, after)
	}
}

func TestAWrongCurrentPasswordChangesNothingAndCountsLikeALogin(t *testing.T) {
	env, _ := newResetEnv(t, testOptions{})

	cookie := loginCookie(t, env, "ann@example.org")
	csrf := pageToken(t, env, cookie)
	before := queryString(t, env, "SELECT password_hash FROM accounts")

	for i := range 9 {
		resp, body := changePassword(t, env, cookie, csrf, "not the password", newPassword)

		if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "current password is wrong") || strings.Contains(body, "not the password") {
			t.Fatalf("attempt %d: want 403 and the wrong-password text without the password, got %d", i+1, resp.StatusCode)
		}
	}

	if queryString(t, env, "SELECT password_hash FROM accounts") != before || sessionCount(t, env) != 1 {
		t.Error("a wrong current password must change nothing and end no session")
	}

	// A right password clears the counter, so ten more wrong ones are allowed, and the eleventh is not.
	if resp, _ := changePassword(t, env, cookie, csrf, goodPassword, goodPassword); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("the right current password must work: %d", resp.StatusCode)
	}

	cookie = loginCookie(t, env, "ann@example.org")
	csrf = pageToken(t, env, cookie)

	for i := range 10 {
		if resp, _ := changePassword(t, env, cookie, csrf, "not the password", newPassword); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("attempt %d after the right password must be allowed: %d", i+1, resp.StatusCode)
		}
	}

	if resp, _ := changePassword(t, env, cookie, csrf, "not the password", newPassword); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("the eleventh wrong password must be refused: %d", resp.StatusCode)
	}
}

func TestTheNewPasswordOfAChangeFollowsTheRulesOfToday(t *testing.T) {
	env, _ := newResetEnv(t, testOptions{})

	cookie := loginCookie(t, env, "ann@example.org")
	csrf := pageToken(t, env, cookie)

	for _, next := range []string{strings.Repeat("a", 9), strings.Repeat("a", 201)} {
		if resp, _ := changePassword(t, env, cookie, csrf, goodPassword, next); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("a new password of %d characters must be refused: %d", len(next), resp.StatusCode)
		}
	}

	if resp, _ := env.PostForm(t, "/account/password", url.Values{"current_password": {goodPassword}, "new_password": {newPassword}}, "Cookie", withCookie(cookie)); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a change without the session's token must be refused: %d", resp.StatusCode)
	}

	if resp, _ := login(t, env, "ann@example.org", goodPassword); resp.StatusCode != http.StatusSeeOther {
		t.Error("the refusals must leave the password alone")
	}
}

func TestAChangeNeverOverwritesAResetThatHappenedMeanwhile(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	cookie := loginCookie(t, env, "ann@example.org")
	checked := queryString(t, env, "SELECT password_hash FROM accounts")

	// The order is forced: the change has checked the current password and holds its hash; a reset finishes; the change
	// writes last.
	requestReset(t, env, "ann@example.org")
	waitLetters(t, service)
	setPassword(t, env, resetToken(t, env, 1), "the reset passphrase")

	reset := queryString(t, env, "SELECT password_hash FROM accounts")

	hash, err := service.passwords.hash(context.Background(), newPassword)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = service.storePasswordChange(context.Background(), 1, strings.TrimPrefix(withCookie(cookie), sessionCookieName+"="), checked, hash, false)
	if !errors.Is(err, errPasswordChanged) {
		t.Errorf("a change that checked the old password must not write over the reset: %v", err)
	}

	if queryString(t, env, "SELECT password_hash FROM accounts") != reset {
		t.Error("the reset's password must stay")
	}
}

func TestARenewalNeverBringsBackAnOldPassword(t *testing.T) {
	for _, how := range []string{"reset", "change"} {
		t.Run(how, func(t *testing.T) {
			env, service := newResetEnv(t, testOptions{})

			older, err := newPasswordHasher(PasswordConfig{MemoryKiB: 16, Iterations: 1, Parallelism: 1})
			if err != nil {
				t.Fatal(err)
			}

			oldHash, err := older.hash(context.Background(), goodPassword)
			if err != nil {
				t.Fatal(err)
			}

			mustExec(t, env, "UPDATE accounts SET password_hash = ?", oldHash)

			// The login has found the account, checked the password and found the hash outdated. The order is forced:
			// the other change happens now, before the renewal and the session.
			record, found, err := service.findLogin(context.Background(), "ann@example.org")
			if err != nil || !found {
				t.Fatalf("control: %v %t", err, found)
			}

			if how == "reset" {
				requestReset(t, env, "ann@example.org")
				waitLetters(t, service)
				setPassword(t, env, resetToken(t, env, 1), newPassword)
			} else {
				mustExec(t, env, "INSERT INTO sessions (token_hash, account_id, csrf_token, created_at, last_seen_at) VALUES (?, 1, 'x', ?, ?)", hashToken("c"), toStored(env.Clock.Now()), toStored(env.Clock.Now()))

				newHash, hashErr := service.passwords.hash(context.Background(), newPassword)

				if hashErr != nil {
					t.Fatal(hashErr)
				}

				if _, _, err = service.storePasswordChange(context.Background(), 1, "c", oldHash, newHash, false); err != nil {
					t.Fatal(err)
				}
			}

			changed := queryString(t, env, "SELECT password_hash FROM accounts")

			if renewed, renewErr := service.renewHash(context.Background(), record, goodPassword); renewErr != nil || renewed != "" {
				t.Errorf("the renewal must write nothing: %q %v", renewed, renewErr)
			}

			if queryString(t, env, "SELECT password_hash FROM accounts") != changed {
				t.Error("the renewal brought back the old password")
			}

			if _, err = service.createSession(context.Background(), record.id, record.hash, false); !errors.Is(err, errPasswordChanged) {
				t.Errorf("the login that checked the old password must open no session: %v", err)
			}

			if sessionCount(t, env) > 1 {
				t.Errorf("no session may be made for the old password: %d", sessionCount(t, env))
			}
		})
	}
}

func TestAChangeThatFindsNoHashSlotTakesItsCountBack(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	cookie := loginCookie(t, env, "ann@example.org")
	csrf := pageToken(t, env, cookie)

	mustExec(t, env, "DELETE FROM request_limits")
	fillSlots(service)

	resp, _ := changePassword(t, env, cookie, csrf, goodPassword, newPassword)

	freeSlots(service)

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("want the busy page, got %d", resp.StatusCode)
	}

	if got := count(t, env, "SELECT COUNT(*) FROM request_limits"); got != 0 {
		t.Errorf("a change that checked no password leaves no count: %d rows", got)
	}
}

func TestASessionThatEndedMeanwhileChangesNothing(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	for _, id := range []string{"mine", "other"} {
		mustExec(t, env, "INSERT INTO sessions (token_hash, account_id, csrf_token, created_at, last_seen_at) VALUES (?, 1, 'x', ?, ?)", hashToken(id), toStored(env.Clock.Now()), toStored(env.Clock.Now()))
	}

	requestReset(t, env, "ann@example.org")
	waitLetters(t, service)

	oldHash := queryString(t, env, "SELECT password_hash FROM accounts")

	newHash, err := service.passwords.hash(t.Context(), newPassword)
	if err != nil {
		t.Fatal(err)
	}

	// The person logged out in another tab: the session of the request is gone when the change is written.
	if _, _, err = service.storePasswordChange(t.Context(), 1, "gone", oldHash, newHash, false); !errors.Is(err, errSessionEnded) {
		t.Fatalf("want the session to have ended, got %v", err)
	}

	if queryString(t, env, "SELECT password_hash FROM accounts") != oldHash {
		t.Error("the password must not change")
	}

	if sessionCount(t, env) != 2 || count(t, env, "SELECT COUNT(*) FROM reset_links WHERE account_id = 1") != 1 {
		t.Error("the other sessions and the reset links stay")
	}
}

func TestBothChangesSendANoticeWithoutAnActingLink(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	requestReset(t, env, "ann@example.org")
	waitLetters(t, service)
	setPassword(t, env, resetToken(t, env, 1), goodPassword)

	cookie := loginCookie(t, env, "ann@example.org")
	csrf := pageToken(t, env, cookie)

	changePassword(t, env, cookie, csrf, goodPassword, newPassword, "Accept-Language", "ru")
	waitLetters(t, service)

	letters := env.Letters(t)

	// 0 sign-up, 1 reset link, 2 notice of the reset, 3 notice of the change.
	if len(letters) != 4 {
		t.Fatalf("want four letters, got %d", len(letters))
	}

	for i, wantLanguage := range map[int]string{2: "The password of your account was changed", 3: "Пароль вашей учётной записи изменён"} {
		letter := letters[i]

		if letter.To != "ann@example.org" || !strings.Contains(letter.Text, wantLanguage) {
			t.Errorf("letter %d: want a notice that the password was changed, got %+v", i, letter)
		}

		if resetPattern.MatchString(letter.Text) || linkPattern.MatchString(letter.Text) || !resetPagePattern.MatchString(letter.Text) {
			t.Errorf("letter %d: it may name the page that asks for a reset and no link that acts: %q", i, letter.Text)
		}
	}
}

func TestANoticeThatCannotBeSentLeavesTheChange(t *testing.T) {
	env, service := newResetEnv(t, testOptions{sender: func(real mail.Sender) mail.Sender {
		return senderFunc(func(ctx context.Context, m mail.Message) error {
			if strings.Contains(m.Subject, "was changed") {
				return errors.New("provider unavailable")
			}

			return real.Send(ctx, m)
		})
	}})

	cookie := loginCookie(t, env, "ann@example.org")

	resp, _ := changePassword(t, env, cookie, pageToken(t, env, cookie), goodPassword, newPassword)

	waitLetters(t, service)

	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("a failing notice must not undo the change: %d", resp.StatusCode)
	}

	if loginResp, _ := login(t, env, "ann@example.org", newPassword); loginResp.StatusCode != http.StatusSeeOther {
		t.Error("the new password must stay")
	}

	if !strings.Contains(env.Logs.String(), "password changed") || !strings.Contains(env.Logs.String(), "account=1") ||
		strings.Contains(env.Logs.String(), "ann@example.org") {
		t.Errorf("the log must say the notice failed, with the account id and without the address:\n%s", env.Logs.String())
	}
}

func TestMadeUpAddressesTakeNothingFromTheResetLetters(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	// Three hundred requests for addresses that no account uses, from many clients: they send nothing, so they use up
	// no letter of any budget.
	for i := range 300 {
		if resp, _ := resetFrom(t, env, emailN(i), ipN(i+1)); resp.StatusCode != http.StatusAccepted {
			t.Fatalf("request %d: %d", i+1, resp.StatusCode)
		}
	}

	waitLetters(t, service)

	if got := count(t, env, "SELECT COUNT(*) FROM request_limits WHERE rule IN ('reset-letters-service-day', 'signup-service-day') AND key = '-' AND count > 1"); got != 0 {
		t.Errorf("no budget of letters may be used by requests that send nothing: %d rows", got)
	}

	if resp, _ := resetFrom(t, env, "ann@example.org", ipN(999)); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("the owner's request: %d", resp.StatusCode)
	}

	waitLetters(t, service)

	if letters := env.Letters(t); len(letters) != 2 || letters[1].To != "ann@example.org" {
		t.Errorf("the owner must get the letter: %d letters", len(letters))
	}

	if resp, _ := signUpFrom(t, env, "x@example.org", ipN(1000)); resp.StatusCode != http.StatusAccepted {
		t.Errorf("a sign-up must pass: %d", resp.StatusCode)
	}
}

func TestAFullResetLetterBudgetSendsNothingAndShowsOnlyInTheLog(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	fill(t, env, "reset-letters-service-day", "-")

	known, knownBody := resetFrom(t, env, "ann@example.org", ipN(1))
	unknown, unknownBody := resetFrom(t, env, "nobody@example.org", ipN(1))

	waitLetters(t, service)

	if answerOf(known, strings.ReplaceAll(knownBody, "ann@example.org", "ADDRESS")) != answerOf(unknown, strings.ReplaceAll(unknownBody, "nobody@example.org", "ADDRESS")) || known.StatusCode != http.StatusAccepted {
		t.Errorf("the page must be the same, whether the budget is full or not: %d %d", known.StatusCode, unknown.StatusCode)
	}

	if len(env.Letters(t)) != 1 {
		t.Errorf("a full budget sends no reset letter: %d letters", len(env.Letters(t)))
	}

	resetFrom(t, env, "ann@example.org", ipN(2))
	waitLetters(t, service)

	if strings.Count(env.Logs.String(), "rule=reset-letters-service-day") != 1 {
		t.Errorf("the log names the rule once per window:\n%s", env.Logs.String())
	}

	if strings.Contains(env.Logs.String(), "ann@example.org") {
		t.Error("the log holds no address")
	}

	// The budget is the letters of the whole service, so a sign-up passes (its own budget) and the day ends it.
	if resp, _ := signUpFrom(t, env, "x@example.org", ipN(3)); resp.StatusCode != http.StatusAccepted {
		t.Errorf("a sign-up has a budget of its own: %d", resp.StatusCode)
	}

	env.Clock.Advance(24*time.Hour + time.Minute)
	resetFrom(t, env, "ann@example.org", ipN(4))
	waitLetters(t, service)

	if len(env.Letters(t)) != 3 {
		t.Errorf("a new day sends the letter again: %d letters", len(env.Letters(t)))
	}
}

func TestAResetLetterThatSurelyDidNotLeaveGivesItsDailyCountBack(t *testing.T) {
	var failure error

	env, service := newResetEnv(t, testOptions{sender: func(real mail.Sender) mail.Sender {
		return senderFunc(func(ctx context.Context, m mail.Message) error {
			if failure == nil {
				return real.Send(ctx, m)
			}

			return failure
		})
	}})

	for i, tc := range []struct {
		err  error
		want int
	}{
		{errors.New("the provider refused the key"), 0},
		{fmt.Errorf("the provider failed: %w", mail.ErrMaybeTaken), 1},
	} {
		failure = tc.err

		resetFrom(t, env, "ann@example.org", ipN(i+1))
		waitLetters(t, service)

		if n := count(t, env, "SELECT COALESCE(SUM(count), 0) FROM request_limits WHERE rule = 'reset-letters-service-day'"); n != tc.want {
			t.Errorf("after %q the budget must hold %d, got %d", tc.err, tc.want, n)
		}
	}
}

func TestAResetLetterIsNotSentWhenItsBudgetCannotBeCounted(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	mustExec(t, env, "CREATE TRIGGER no_counting BEFORE INSERT ON request_limits WHEN NEW.rule = 'reset-letters-service-day' BEGIN SELECT RAISE(ABORT, 'locked'); END")

	if resp, _ := resetFrom(t, env, "ann@example.org", ipN(1)); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("the page does not change: %d", resp.StatusCode)
	}

	waitLetters(t, service)

	if len(env.Letters(t)) != 1 || !strings.Contains(env.Logs.String(), "count a letter") {
		t.Errorf("no letter, and the log says why: %d letters\n%s", len(env.Letters(t)), env.Logs.String())
	}
}

func TestTheNoticeIsInNoBudgetOfLetters(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	cookie := loginCookie(t, env, "ann@example.org")
	csrf := pageToken(t, env, cookie)

	fill(t, env, "reset-letters-service-day", "-")
	fill(t, env, "signup-service-day", "-")

	if resp, _ := changePassword(t, env, cookie, csrf, goodPassword, newPassword); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("the change: %d", resp.StatusCode)
	}

	waitLetters(t, service)

	letters := env.Letters(t)

	if len(letters) != 2 || !strings.Contains(letters[1].Text, "The password of your account was changed") {
		t.Errorf("the notice must go out when both budgets are full: %d letters", len(letters))
	}

	if n, _ := counter(t, env, "reset-letters-service-day", "-"); n != 100 {
		t.Errorf("a notice counts nowhere: %d", n)
	}
}

func TestAStrangerCannotKeepTheOwnerOutForADay(t *testing.T) {
	env, service := newResetEnv(t, testOptions{})

	// The stranger locks the address with wrong passwords from ten clients: the owner's right password is refused.
	for client := range 10 {
		for range 10 {
			loginFrom(t, env, "ann@example.org", "wrong password", ipN(client+1))
		}
	}

	if resp, _ := loginFrom(t, env, "ann@example.org", goodPassword, ipN(50)); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("control: the address is locked: %d", resp.StatusCode)
	}

	// All the resets that the address allows in two hours, three in each.
	for range 3 {
		if resp, _ := resetFrom(t, env, "ann@example.org", ipN(60)); resp.StatusCode != http.StatusAccepted {
			t.Fatalf("a reset of the first hour: %d", resp.StatusCode)
		}
	}

	if resp, _ := resetFrom(t, env, "ann@example.org", ipN(60)); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("a fourth reset in the hour must wait: %d", resp.StatusCode)
	}

	env.Clock.Advance(time.Hour + time.Minute)

	for range 3 {
		if resp, _ := resetFrom(t, env, "ann@example.org", ipN(60)); resp.StatusCode != http.StatusAccepted {
			t.Fatalf("a reset of the second hour: %d", resp.StatusCode)
		}
	}

	// Five hours after the start every earlier link is dead and the owner may ask again.
	env.Clock.Advance(4 * time.Hour)
	waitLetters(t, service)

	before := len(env.Letters(t))

	if resp, _ := resetFrom(t, env, "ann@example.org", ipN(70)); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("the owner's reset after five hours: %d", resp.StatusCode)
	}

	waitLetters(t, service)

	letters := env.Letters(t)

	if len(letters) != before+1 || letters[before].To != "ann@example.org" {
		t.Fatalf("the owner gets a letter: %d letters, had %d", len(letters), before)
	}

	token := resetToken(t, env, before)

	if resp, _ := setPassword(t, env, token, newPassword); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("the new password: %d", resp.StatusCode)
	}

	if resp, _ := loginFrom(t, env, "ann@example.org", newPassword, ipN(70)); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("the owner signs in with the new password: %d", resp.StatusCode)
	}
}

func TestTheResetRefusalIsTheSameForKnownAndUnknownAddresses(t *testing.T) {
	env, _ := newResetEnv(t, testOptions{})

	pages := map[string]answer{}

	for name, email := range map[string]string{"known": "ann@example.org", "unknown": "ana@example.org"} {
		for range 3 {
			resetFrom(t, env, email, ipN(len(name)))
		}

		resp, body := resetFrom(t, env, email, ipN(len(name)))

		if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(body, "A reset was already requested") {
			t.Fatalf("%s: want 429 with the address text, got %d", name, resp.StatusCode)
		}

		pages[name] = answerOf(resp, strings.ReplaceAll(body, email, "ADDRESS"))
	}

	if pages["known"] != pages["unknown"] {
		t.Errorf("a known and an unknown address must get the same page, status and headers:\n%+v\n%+v", pages["known"], pages["unknown"])
	}
}
