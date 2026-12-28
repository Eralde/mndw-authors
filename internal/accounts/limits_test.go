package accounts

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/mail"
	"github.com/eralde/mndw-authors/internal/store"
	"github.com/eralde/mndw-authors/internal/web/webtest"
)

// ipN and emailN give the i-th distinct client and address, so a test can keep every key of a request different
// except the one a rule counts by.
func ipN(i int) string {
	return fmt.Sprintf("10.%d.%d.%d", i>>16&255, i>>8&255, i&255)
}

func emailN(i int) string {
	return fmt.Sprintf("person%d@example.org", i)
}

func signUpFrom(t *testing.T, env *webtest.Env, email, ip string) (*http.Response, string) {
	t.Helper()

	return env.PostForm(t, "/signup", url.Values{"email": {email}}, "X-Forwarded-For", ip)
}

func loginFrom(t *testing.T, env *webtest.Env, email, password, ip string) (*http.Response, string) {
	t.Helper()

	return env.PostForm(t, "/login", url.Values{"email": {email}, "password": {password}}, "X-Forwarded-For", ip)
}

func createFrom(t *testing.T, env *webtest.Env, token, name, id, ip string) (*http.Response, string) {
	t.Helper()

	return env.PostForm(t, "/create/"+token, createForm(name, id, goodPassword), "X-Forwarded-For", ip)
}

// fill makes a rule full for a key, as if its limit had been reached just now.
func fill(t *testing.T, env *webtest.Env, name, key string) {
	t.Helper()

	var r rule

	for _, candidate := range rules {
		if candidate.name == name {
			r = candidate
		}
	}

	_, err := env.Store.DB().Exec(
		`INSERT INTO request_limits (rule, key, count, window_ends_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (rule, key) DO UPDATE SET count = excluded.count, window_ends_at = excluded.window_ends_at`,
		name,
		key,
		r.limit,
		toStored(env.Clock.Now().Add(r.window)),
	)
	if err != nil {
		t.Fatal(err)
	}
}

// counter reads the count and the end of the window of one row.
func counter(t *testing.T, env *webtest.Env, name, key string) (int, int64) {
	t.Helper()

	var (
		n   int
		end int64
	)

	err := env.Store.DB().QueryRow("SELECT count, window_ends_at FROM request_limits WHERE rule = ? AND key = ?", name, key).Scan(&n, &end)
	if err != nil {
		t.Fatal(err)
	}

	return n, end
}

func fillSlots(service *Service) {
	for range cap(service.passwords.slots) {
		service.passwords.slots <- struct{}{}
	}
}

func freeSlots(service *Service) {
	for range cap(service.passwords.slots) {
		<-service.passwords.slots
	}
}

func TestTheRulesAreTheAgreedOnes(t *testing.T) {
	type agreed struct {
		actions action
		by      keyKind
		limit   int
		window  time.Duration
	}

	want := map[string]agreed{
		"signup-address-hour":       {actionSignup, byAddress, 3, time.Hour},
		"signup-address-day":        {actionSignup, byAddress, 6, 24 * time.Hour},
		"signup-client-hour":        {actionSignup, byClient, 10, time.Hour},
		"signup-client-day":         {actionSignup, byClient, 30, 24 * time.Hour},
		"signup-service-day":        {actionSignup, byService, 200, 24 * time.Hour},
		"reset-letters-service-day": {actionResetLetter, byService, 100, 24 * time.Hour},
		"login-pair":                {actionLogin, byPair, 10, 15 * time.Minute},
		"login-client":              {actionLogin, byClient, 50, 15 * time.Minute},
		"login-address":             {actionLogin, byAddress, 100, 24 * time.Hour},
		"create-client":             {actionCreate, byClient, 30, time.Hour},
		"reset-address-hour":        {actionReset, byAddress, 3, time.Hour},
		"reset-client-hour":         {actionReset, byClient, 10, time.Hour},
		"reset-client-day":          {actionReset, byClient, 30, 24 * time.Hour},
		"set-password-client":       {actionSetPassword, byClient, 30, time.Hour},
		"change-account":            {actionChange, byAddress, 10, 15 * time.Minute},
		"change-client":             {actionChange, byClient, 50, 15 * time.Minute},
		"totp-account-day":          {actionTOTP, byAddress, 10, 24 * time.Hour},
		"totp-client":               {actionTOTP, byClient, 50, 15 * time.Minute},
	}

	if len(rules) != len(want) {
		t.Errorf("want %d rules, have %d", len(want), len(rules))
	}

	for _, r := range rules {
		if got, ok := want[r.name]; !ok || got != (agreed{r.actions, r.by, r.limit, r.window}) {
			t.Errorf("rule %s: have %+v, agreed %+v", r.name, agreed{r.actions, r.by, r.limit, r.window}, got)
		}
	}
}

// Every rule of the table stops its action at its limit and not before. The requests vary every key except the one
// the rule counts by, and are spread over the window so that no shorter rule on the same key fills first.
func TestEveryRuleStopsItsActionAtItsLimit(t *testing.T) {
	for _, r := range rules {
		if r.actions == actionResetLetter || r.actions == actionTOTP {
			// These rules are counted at the point of a sent reset letter or authenticator form: dedicated tests cover them.
			continue
		}

		t.Run(r.name, func(t *testing.T) {
			env, service := newEnv(t, testOptions{})

			email := func(i int) string {
				switch r.by {
				case byAddress, byPair:
					return "target@example.org"
				default:
					return emailN(i)
				}
			}
			ip := func(i int) string {
				switch r.by {
				case byClient, byPair:
					return ipN(1)
				default:
					return ipN(i + 1)
				}
			}

			var (
				do      func(i int) (*http.Response, string)
				allowed int
			)

			act := r.actions

			if act&actionSignup != 0 {
				act = actionSignup
			}

			switch act {
			case actionSignup:
				allowed = http.StatusAccepted
				do = func(i int) (*http.Response, string) { return signUpFrom(t, env, email(i), ip(i)) }
			case actionLogin:
				allowed = http.StatusOK
				do = func(i int) (*http.Response, string) { return loginFrom(t, env, email(i), "wrong password", ip(i)) }
			case actionCreate:
				newAuthor(t, env, "owner@example.org", "Owner", "owner")
				signUp(t, env, "joiner@example.org")

				token := linkToken(t, env, 1)

				if _, err := env.Store.DB().Exec("DELETE FROM request_limits"); err != nil {
					t.Fatal(err)
				}

				allowed = http.StatusConflict
				do = func(i int) (*http.Response, string) { return createFrom(t, env, token, "Owner", "joiner", ip(i)) }
			case actionReset:
				allowed = http.StatusAccepted
				do = func(i int) (*http.Response, string) { return resetFrom(t, env, email(i), ip(i)) }
			case actionSetPassword:
				// Each request needs a link of its own: the first success ends every link of its account.
				seeded := seedAccounts(t, env, service, r.limit+2)
				allowed = http.StatusSeeOther
				do = func(i int) (*http.Response, string) {
					return env.PostForm(t, "/reset/"+seeded[i].token, url.Values{"password": {"a new long passphrase"}}, "X-Forwarded-For", ip(i))
				}
			case actionChange:
				// The address rule needs one account, the client rule needs one account for each request.
				seeded := seedAccounts(t, env, service, r.limit+2)
				allowed = http.StatusForbidden
				do = func(i int) (*http.Response, string) {
					who := seeded[i]

					if r.by == byAddress {
						who = seeded[0]
					}

					return changeFrom(t, env, who, "not the password", "a new long passphrase", ip(i))
				}
			}

			spacing := r.window / time.Duration(r.limit)

			for i := range r.limit {
				if i > 0 {
					env.Clock.Advance(spacing)
				}

				if resp, body := do(i); resp.StatusCode != allowed {
					t.Fatalf("request %d of %d must pass: %d %s", i+1, r.limit, resp.StatusCode, body)
				}
			}

			resp, _ := do(r.limit)

			if resp.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("request %d must be refused with 429, got %d", r.limit+1, resp.StatusCode)
			}

			if want := strconv.Itoa(int((r.window - time.Duration(r.limit-1)*spacing) / time.Second)); resp.Header.Get("Retry-After") != want {
				t.Errorf("Retry-After must be the rest of the window from its first request: %q, want %s", resp.Header.Get("Retry-After"), want)
			}

			if !strings.Contains(env.Logs.String(), "rule="+r.name) {
				t.Errorf("the log must name the rule %s:\n%s", r.name, env.Logs.String())
			}

			if act == actionSignup && len(env.Letters(t)) != r.limit {
				t.Errorf("a refused sign-up must send no letter: %d letters, want %d", len(env.Letters(t)), r.limit)
			}

			env.Clock.Advance(r.window - time.Duration(r.limit-1)*spacing)

			if resp, body := do(r.limit + 1); resp.StatusCode != allowed {
				t.Errorf("a new window starts after the old one ends: %d %s", resp.StatusCode, body)
			}
		})
	}
}

// seeded is an account written straight into the database, with a session and a reset link that outlives the tests'
// clock, so that a test can have many of them without the cost of creating them one by one.
type seeded struct {
	id     int64
	email  string
	cookie string
	csrf   string
	token  string
}

func seedAccounts(t *testing.T, env *webtest.Env, service *Service, n int) []seeded {
	t.Helper()

	hash, err := service.passwords.hash(context.Background(), goodPassword)
	if err != nil {
		t.Fatal(err)
	}

	now := toStored(env.Clock.Now())
	accounts := make([]seeded, n)

	for i := range n {
		who := seeded{email: emailN(i)}

		session, tokenErr := randomToken()

		if tokenErr != nil {
			t.Fatal(tokenErr)
		}

		who.cookie, who.csrf = sessionCookieName+"="+session, "csrf-"+strconv.Itoa(i)

		if who.token, tokenErr = randomToken(); tokenErr != nil {
			t.Fatal(tokenErr)
		}

		result, err := env.Store.DB().Exec(
			`INSERT INTO accounts (email, email_key, display_name, display_name_key, author_id, password_hash, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			who.email, who.email, "Person "+strconv.Itoa(i), "person "+strconv.Itoa(i), "person-"+strconv.Itoa(i), hash, now,
		)
		if err != nil {
			t.Fatal(err)
		}

		if who.id, err = result.LastInsertId(); err != nil {
			t.Fatal(err)
		}

		_, err = env.Store.DB().Exec(
			"INSERT INTO sessions (token_hash, account_id, csrf_token, created_at, last_seen_at) VALUES (?, ?, ?, ?, ?)",
			hashToken(session), who.id, who.csrf, now, now,
		)
		if err != nil {
			t.Fatal(err)
		}

		_, err = env.Store.DB().Exec(
			"INSERT INTO reset_links (token_hash, account_id, expires_at) VALUES (?, ?, ?)",
			hashToken(who.token), who.id, now+int64(48*time.Hour/time.Microsecond),
		)
		if err != nil {
			t.Fatal(err)
		}

		accounts[i] = who
	}

	return accounts
}

func resetFrom(t *testing.T, env *webtest.Env, email, ip string) (*http.Response, string) {
	t.Helper()

	return env.PostForm(t, "/reset", url.Values{"email": {email}}, "X-Forwarded-For", ip)
}

func changeFrom(t *testing.T, env *webtest.Env, who seeded, current, next, ip string) (*http.Response, string) {
	t.Helper()

	return env.PostForm(
		t,
		"/account/password",
		url.Values{"current_password": {current}, "new_password": {next}, "csrf_token": {who.csrf}},
		"X-Forwarded-For", ip,
		"Cookie", who.cookie,
	)
}

func TestARefusedRequestCostsNothing(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")
	signUp(t, env, "joiner@example.org")

	token := linkToken(t, env, 1)

	for range 3 {
		signUpFrom(t, env, "x@example.org", ipN(1))
	}

	before, windowEnd := counter(t, env, "signup-address-hour", "x@example.org")
	letters := len(env.Letters(t))
	links := count(t, env, "SELECT COUNT(*) FROM signup_links")

	env.Clock.Advance(10 * time.Minute)

	if resp, _ := signUpFrom(t, env, "x@example.org", ipN(2)); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("control: want 429, got %d", resp.StatusCode)
	}

	if n, end := counter(t, env, "signup-address-hour", "x@example.org"); n != before || end != windowEnd {
		t.Errorf("a refused sign-up must change no counter and not move the window: %d until %d, was %d until %d", n, end, before, windowEnd)
	}

	if got := count(t, env, "SELECT COUNT(*) FROM request_limits WHERE key = '"+ipN(2)+"'"); got != 0 {
		t.Errorf("a refused request must count for no other rule: %d counters of its client", got)
	}

	if len(env.Letters(t)) != letters || count(t, env, "SELECT COUNT(*) FROM signup_links") != links {
		t.Error("a refused sign-up must send no letter and store no link")
	}

	// A refusal comes before the hash: with every slot taken a request is still refused, not told to wait.
	fillSlots(service)
	fill(t, env, "login-client", ipN(3))
	fill(t, env, "create-client", ipN(3))

	if resp, _ := loginFrom(t, env, "ann@example.org", goodPassword, ipN(3)); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("a refused login must cost no hash: got %d", resp.StatusCode)
	}

	if resp, _ := createFrom(t, env, token, "Joiner", "joiner", ipN(3)); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("a refused creation must cost no hash: got %d", resp.StatusCode)
	}

	freeSlots(service)

	if accountCount(t, env) != 1 {
		t.Error("a refused creation must create nothing")
	}
}

func TestNothingIsCountedWhenAnotherRuleRefuses(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	fill(t, env, "signup-client-hour", ipN(1))

	if resp, _ := signUpFrom(t, env, "x@example.org", ipN(1)); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("control: want 429, got %d", resp.StatusCode)
	}

	// Had the refused request counted for the address, the third request here would be refused.
	for i := range 3 {
		if resp, _ := signUpFrom(t, env, "x@example.org", ipN(i+2)); resp.StatusCode != http.StatusAccepted {
			t.Errorf("request %d from another client must pass: %d", i+1, resp.StatusCode)
		}
	}
}

func TestTheRefusalIsTheSameForKnownAndUnknownAddresses(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "known@example.org", "Known", "known")

	// The same history for both, each from its own client: the sign-up address rule, and the login pair rule.
	stranger := "alien@example.org"
	pages := map[string]answer{}

	for name, email := range map[string]string{"known": "known@example.org", "unknown": stranger} {
		ip := ipN(len(name))

		for range 3 {
			signUpFrom(t, env, email, ip)
		}

		resp, body := signUpFrom(t, env, email, ip)

		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("%s: want 429, got %d", name, resp.StatusCode)
		}

		pages["signup "+name] = answerOf(resp, strings.ReplaceAll(body, email, "ADDRESS"))

		for range 10 {
			loginFrom(t, env, email, "wrong password", ip)
		}

		// The right password gets the same refusal as a wrong one.
		resp, body = loginFrom(t, env, email, goodPassword, ip)

		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("%s: a login at the limit must be refused also with the right password, got %d", name, resp.StatusCode)
		}

		pages["login "+name] = answerOf(resp, body)
	}

	if pages["signup known"] != pages["signup unknown"] || pages["login known"] != pages["login unknown"] {
		t.Errorf("a known and an unknown address must get the same page, status and headers:\n%+v\n%+v", pages["signup known"], pages["signup unknown"])
	}
}

func TestARightPasswordTakesItsCountBackAndClearsThePair(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	// The pair: nine failures, a right login, and ten failures are allowed again.
	for range 9 {
		loginFrom(t, env, "ann@example.org", "wrong password", ipN(1))
	}

	if resp, _ := loginFrom(t, env, "ann@example.org", goodPassword, ipN(1)); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("a login with the right password must work: %d", resp.StatusCode)
	}

	for i := range 10 {
		if resp, _ := loginFrom(t, env, "ann@example.org", "wrong password", ipN(1)); resp.StatusCode != http.StatusOK {
			t.Fatalf("failure %d after the right login must be allowed: %d", i+1, resp.StatusCode)
		}
	}

	if resp, _ := loginFrom(t, env, "ann@example.org", "wrong password", ipN(1)); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("the eleventh failure must be refused: %d", resp.StatusCode)
	}
}

func TestARightPasswordKeepsTheFailuresOfOthers(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	// 99 failures of other clients leave one place at the address rule.
	for i := range 99 {
		loginFrom(t, env, "ann@example.org", "wrong password", ipN(i+1))
	}

	// Right logins take their own count back, so they can go on; the others' 99 stay.
	for i := range 2 {
		if resp, _ := loginFrom(t, env, "ann@example.org", goodPassword, ipN(200+i)); resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("right login %d must work: %d", i+1, resp.StatusCode)
		}
	}

	if resp, _ := loginFrom(t, env, "ann@example.org", "wrong password", ipN(300)); resp.StatusCode != http.StatusOK {
		t.Fatalf("the hundredth failure is still allowed: %d", resp.StatusCode)
	}

	if resp, _ := loginFrom(t, env, "ann@example.org", goodPassword, ipN(301)); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("after 100 failures the address is locked, also for the right password: %d", resp.StatusCode)
	}
}

func TestAnAttemptThatCheckedNoPasswordOrSentNoLetterIsTakenBack(t *testing.T) {
	failing := true

	env, service := newEnv(t, testOptions{sender: func(real mail.Sender) mail.Sender {
		return senderFunc(func(ctx context.Context, m mail.Message) error {
			if failing {
				return fmt.Errorf("provider unavailable")
			}

			return real.Send(ctx, m)
		})
	}})

	failing = false

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")
	signUp(t, env, "joiner@example.org")

	token := linkToken(t, env, 1)

	failing = true

	// More failed letters than the address rule allows, and none is counted.
	for i := range 4 {
		if resp, _ := signUpFrom(t, env, "x@example.org", ipN(1)); resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("letter %d: want 503, got %d", i+1, resp.StatusCode)
		}
	}

	failing = false

	for i := range 3 {
		if resp, _ := signUpFrom(t, env, "x@example.org", ipN(1)); resp.StatusCode != http.StatusAccepted {
			t.Errorf("sign-up %d after the failures must pass: %d", i+1, resp.StatusCode)
		}
	}

	// Busy hash slots: no password was checked and no hash made.
	fillSlots(service)

	for i := range 31 {
		if resp, _ := loginFrom(t, env, "ann@example.org", "wrong password", ipN(2)); resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("busy login %d: want 503, got %d", i+1, resp.StatusCode)
		}

		if resp, _ := createFrom(t, env, token, "Joiner", "joiner", ipN(2)); resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("busy creation %d: want 503, got %d", i+1, resp.StatusCode)
		}
	}

	freeSlots(service)

	for i := range 10 {
		if resp, _ := loginFrom(t, env, "ann@example.org", "wrong password", ipN(2)); resp.StatusCode != http.StatusOK {
			t.Fatalf("failure %d after the busy time must be allowed: %d", i+1, resp.StatusCode)
		}
	}

	if resp, _ := createFrom(t, env, token, "Joiner", "joiner", ipN(2)); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("a creation after the busy time must pass: %d", resp.StatusCode)
	}
}

func TestAPlusTagMakesNoOtherAddressForTheSignUpRulesAlone(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	for i := range 3 {
		if resp, _ := signUpFrom(t, env, fmt.Sprintf("victim+%d@example.org", i+1), ipN(i+1)); resp.StatusCode != http.StatusAccepted {
			t.Fatalf("sign-up %d must pass: %d", i+1, resp.StatusCode)
		}
	}

	for _, email := range []string{"victim+4@example.org", "victim@example.org", "VICTIM+x@Example.org"} {
		if resp, _ := signUpFrom(t, env, email, ipN(9)); resp.StatusCode != http.StatusTooManyRequests {
			t.Errorf("%s is the mailbox of the three before: want 429, got %d", email, resp.StatusCode)
		}
	}

	if letters := env.Letters(t); letters[0].To != "victim+1@example.org" {
		t.Errorf("the letter must go to the address as typed, got %q", letters[0].To)
	}

	// At login the tag stays part of the address: cutting it would let one person lock another out. A hundred
	// failures for one address is the limit, so a hundred and one for a hundred and one tagged ones must all pass.
	for i := range 101 {
		if resp, _ := loginFrom(t, env, fmt.Sprintf("ann+%d@example.org", i), "wrong password", ipN(i+1)); resp.StatusCode != http.StatusOK {
			t.Fatalf("login %d with its own tagged address must be counted alone: %d", i+1, resp.StatusCode)
		}
	}
}

func TestAHungUpSignUpStillSendsItsLetterUnderATimeLimit(t *testing.T) {
	var (
		hangUp      context.CancelFunc
		hadDeadline bool
	)

	env, _ := newEnv(t, testOptions{sender: func(real mail.Sender) mail.Sender {
		return senderFunc(func(ctx context.Context, m mail.Message) error {
			// The visitor hangs up as the provider takes the letter.
			hangUp()

			_, hadDeadline = ctx.Deadline()

			if err := ctx.Err(); err != nil {
				return err
			}

			return real.Send(ctx, m)
		})
	}})

	ctx, cancel := context.WithCancel(context.Background())

	hangUp = cancel

	defer cancel()

	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/signup", strings.NewReader("email=x%40example.org"))

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	rec := httptest.NewRecorder()

	env.Web.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted || len(env.Letters(t)) != 1 {
		t.Errorf("a letter that the provider took was sent: %d, %d letters", rec.Code, len(env.Letters(t)))
	}

	if n, _ := counter(t, env, "signup-service-day", "-"); n != 1 {
		t.Errorf("a sent letter stays counted after the visitor hung up: %d", n)
	}

	if !hadDeadline {
		t.Error("a letter must be sent under a time limit")
	}
}

func TestACanceledRequestStillTakesItsCountBack(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	counted, _, err := service.count(context.Background(), actionSignup, "x@example.org", ipN(1))
	if err != nil {
		t.Fatal(err)
	}

	gone, cancel := context.WithCancel(context.Background())

	cancel()
	service.giveBack(gone, counted, false)

	if got := count(t, env, "SELECT COUNT(*) FROM request_limits"); got != 0 {
		t.Errorf("the count of a request that ended must still be taken back: %d rows", got)
	}
}

func TestACountTakenBackLeavesNoRowAndARightLoginLeavesNone(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")
	mustExec(t, env, "DELETE FROM request_limits")

	fillSlots(service)

	for i := range 20 {
		loginFrom(t, env, emailN(i), "wrong password", ipN(i+1))
	}

	freeSlots(service)

	if got := count(t, env, "SELECT COUNT(*) FROM request_limits"); got != 0 {
		t.Errorf("attempts that checked no password must leave no counter: %d rows", got)
	}

	if resp, _ := loginFrom(t, env, "ann@example.org", goodPassword, ipN(99)); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("control: %d", resp.StatusCode)
	}

	if got := count(t, env, "SELECT COUNT(*) FROM request_limits"); got != 0 {
		t.Errorf("a right login must leave no counter, with the address of the person in it: %d rows", got)
	}
}

func TestTakingACountBackLeavesTheNextWindowAlone(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	first, _, err := service.count(context.Background(), actionSignup, "x@example.org", ipN(1))
	if err != nil {
		t.Fatal(err)
	}

	env.Clock.Advance(2 * time.Hour)

	if _, _, err = service.count(context.Background(), actionSignup, "x@example.org", ipN(1)); err != nil {
		t.Fatal(err)
	}

	service.giveBack(context.Background(), first, false)

	if n, _ := counter(t, env, "signup-address-hour", "x@example.org"); n != 1 {
		t.Errorf("the attempt of the old window is not in the new one: count %d, want 1", n)
	}
}

func TestParallelRequestsCannotPassALimitTogether(t *testing.T) {
	opts := cheapPasswords()
	opts.WaitTimeout = 10 * time.Second

	env, _ := newEnv(t, testOptions{password: opts})

	signups := run(20, func(i int) int {
		resp, _ := signUpFrom(t, env, "x@example.org", ipN(i+1))

		return resp.StatusCode
	})

	if signups[http.StatusAccepted] != 3 || signups[http.StatusTooManyRequests] != 17 || len(env.Letters(t)) != 3 {
		t.Errorf("of 20 parallel sign-ups for one address 3 pass: %v, %d letters", signups, len(env.Letters(t)))
	}

	logins := run(30, func(int) int {
		resp, _ := loginFrom(t, env, "nobody@example.org", "wrong password", ipN(99))

		return resp.StatusCode
	})

	if logins[http.StatusOK] != 10 || logins[http.StatusTooManyRequests] != 20 {
		t.Errorf("of 30 parallel failed logins from one pair 10 are answered: %v", logins)
	}
}

// run calls f n times at once and counts the results.
func run(n int, f func(i int) int) map[int]int {
	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		results = map[int]int{}
	)

	for i := range n {
		wg.Add(1)

		go func() {
			defer wg.Done()

			status := f(i)

			mu.Lock()

			results[status]++

			mu.Unlock()
		}()
	}

	wg.Wait()

	return results
}

func TestCountersSurviveARestart(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	for range 3 {
		signUpFrom(t, env, "x@example.org", ipN(1))
	}

	path := queryString(t, env, "SELECT file FROM pragma_database_list WHERE name = 'main'")

	if err := env.Store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = reopened.Close() })

	restarted, err := New(Options{
		Store:      reopened,
		Clock:      env.Clock,
		Logger:     env.Logger,
		Sender:     env.Outbox,
		Catalog:    env.Catalog,
		BaseURL:    "https://authors.example.org",
		SignupOpen: true,
		Password:   cheapPasswords(),
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, stopped, err := restarted.count(context.Background(), actionSignup, "x@example.org", ipN(2)); err != nil || stopped == nil {
		t.Fatalf("the address is still at its limit after a restart: %v %v", stopped, err)
	}

	env.Clock.Advance(time.Hour)

	if _, stopped, err := restarted.count(context.Background(), actionSignup, "x@example.org", ipN(2)); err != nil || stopped != nil {
		t.Fatalf("the window ends at its time, restart or not: %v %v", stopped, err)
	}
}

func TestExpiredCountersAreDeletedAtStartAndAtEveryCountedRequest(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	signUpFrom(t, env, "x@example.org", ipN(1))

	if count(t, env, "SELECT COUNT(*) FROM request_limits") == 0 {
		t.Fatal("control: a sign-up leaves counters")
	}

	env.Clock.Advance(25 * time.Hour)

	loginFrom(t, env, "nobody@example.org", "wrong password", ipN(2))

	if got := count(t, env, "SELECT COUNT(*) FROM request_limits WHERE rule LIKE 'signup%'"); got != 0 {
		t.Errorf("expired counters must be deleted: %d left", got)
	}

	// The same at start.
	fill(t, env, "signup-address-hour", "old@example.org")
	env.Clock.Advance(2 * time.Hour)

	if _, err := New(Options{
		Store: env.Store, Clock: env.Clock, Logger: env.Logger, Catalog: env.Catalog, BaseURL: "https://authors.example.org",
		Password: cheapPasswords(),
	}); err != nil {
		t.Fatal(err)
	}

	if got := count(t, env, "SELECT COUNT(*) FROM request_limits WHERE key = 'old@example.org'"); got != 0 {
		t.Errorf("start must delete expired counters: %d left", got)
	}
}

func TestTheLogNamesARuleOncePerWindowAndKeyAndNothingPrivate(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	named := func() int { return strings.Count(env.Logs.String(), "rule=signup-address-hour") }

	for range 6 {
		signUpFrom(t, env, "logme@example.org", "203.0.113.77")
	}

	if named() != 1 {
		t.Errorf("one key, one window: the rule is named once, got %d", named())
	}

	for range 4 {
		signUpFrom(t, env, "other@example.org", "203.0.113.78")
	}

	if named() != 2 {
		t.Errorf("another key is named again, got %d", named())
	}

	env.Clock.Advance(time.Hour)

	for range 4 {
		signUpFrom(t, env, "logme@example.org", "203.0.113.77")
	}

	if named() != 3 {
		t.Errorf("a new window is named again, got %d", named())
	}

	loginFrom(t, env, "logme@example.org", "secret-password-xyz", "203.0.113.77")

	for _, private := range []string{"logme", "other@", "203.0.113", "secret-password-xyz"} {
		if strings.Contains(env.Logs.String(), private) {
			t.Errorf("the log must not hold %q:\n%s", private, env.Logs.String())
		}
	}
}

func TestWhenTheCountersCannotBeUsedNothingIsSentAndNobodyIsLetIn(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")
	signUp(t, env, "joiner@example.org")

	token := linkToken(t, env, 1)
	cookie := loginCookie(t, env, "ann@example.org")
	csrf := pageToken(t, env, cookie)

	requestReset(t, env, "ann@example.org")
	waitLetters(t, service)

	resetLink := resetToken(t, env, 2)
	letters := len(env.Letters(t))
	sessions := sessionCount(t, env)
	hash := queryString(t, env, "SELECT password_hash FROM accounts WHERE id = 1")
	links := count(t, env, "SELECT COUNT(*) FROM reset_links")

	if _, err := env.Store.DB().Exec("DROP TABLE request_limits"); err != nil {
		t.Fatal(err)
	}

	if resp, _ := signUpFrom(t, env, "x@example.org", ipN(1)); resp.StatusCode != http.StatusServiceUnavailable || len(env.Letters(t)) != letters {
		t.Errorf("a sign-up must answer 503 and send nothing: %d, %d letters", resp.StatusCode, len(env.Letters(t)))
	}

	if resp, _ := loginFrom(t, env, "ann@example.org", goodPassword, ipN(1)); resp.StatusCode != http.StatusInternalServerError || sessionCount(t, env) != sessions {
		t.Errorf("a login must answer 500 and open no session: %d", resp.StatusCode)
	}

	if resp, _ := createFrom(t, env, token, "Joiner", "joiner", ipN(1)); resp.StatusCode != http.StatusInternalServerError || accountCount(t, env) != 1 {
		t.Errorf("a creation must answer 500 and create nothing: %d", resp.StatusCode)
	}

	if resp, _ := requestReset(t, env, "ann@example.org"); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("a reset request must answer 503: %d", resp.StatusCode)
	}

	waitLetters(t, service)

	if len(env.Letters(t)) != letters || count(t, env, "SELECT COUNT(*) FROM reset_links") != links {
		t.Error("a reset request that could not be counted sends no letter and stores no link")
	}

	if resp, _ := setPassword(t, env, resetLink, newPassword); resp.StatusCode != http.StatusInternalServerError || queryString(t, env, "SELECT password_hash FROM accounts WHERE id = 1") != hash {
		t.Errorf("a new password behind a link must answer 500 and change nothing: %d", resp.StatusCode)
	}

	if resp, _ := changePassword(t, env, cookie, csrf, goodPassword, newPassword); resp.StatusCode != http.StatusInternalServerError || queryString(t, env, "SELECT password_hash FROM accounts WHERE id = 1") != hash {
		t.Errorf("a password change must answer 500 and change nothing: %d", resp.StatusCode)
	}
}

func TestANewPasswordBehindALinkIsNotSetWhenItsCounterCannotBeWritten(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")
	requestReset(t, env, "ann@example.org")
	waitLetters(t, service)

	token := resetToken(t, env, 1)
	hash := queryString(t, env, "SELECT password_hash FROM accounts")

	// Reading and deleting counters still work (the write of the new password clears some): only counting fails.
	mustExec(t, env, "CREATE TRIGGER no_counting BEFORE INSERT ON request_limits BEGIN SELECT RAISE(ABORT, 'locked'); END")

	if resp, _ := setPassword(t, env, token, newPassword); resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("want the error page, got %d", resp.StatusCode)
	}

	if queryString(t, env, "SELECT password_hash FROM accounts") != hash {
		t.Error("a request that could not be counted must not set the password")
	}
}

func TestWithSignupClosedNothingIsCounted(t *testing.T) {
	env, _ := newEnv(t, testOptions{signupClosed: true})

	for range 12 {
		if resp, _ := signUpFrom(t, env, "x@example.org", ipN(1)); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("want 403, got %d", resp.StatusCode)
		}

		if resp, _ := createFrom(t, env, "token", "Name", "name", ipN(1)); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("want 403, got %d", resp.StatusCode)
		}
	}

	if got := count(t, env, "SELECT COUNT(*) FROM request_limits"); got != 0 {
		t.Errorf("a closed sign-up counts nothing, %d counters", got)
	}
}

func TestAnAddressThatIsNotValidAtLoginCountsForTheClientOnly(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	for i := range 50 {
		if resp, _ := loginFrom(t, env, "not an address "+strconv.Itoa(i), "wrong password", ipN(1)); resp.StatusCode != http.StatusOK {
			t.Fatalf("attempt %d: %d", i+1, resp.StatusCode)
		}
	}

	if resp, _ := loginFrom(t, env, "not an address", "wrong password", ipN(1)); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("the client is at its limit: %d", resp.StatusCode)
	}

	if got := count(t, env, "SELECT COUNT(*) FROM request_limits WHERE rule <> 'login-client' OR key LIKE '%address%'"); got != 0 {
		t.Errorf("only the client is counted, and no typed text is kept: %d other rows", got)
	}
}

func TestTheRefusalPageSaysWhenToTryAgainInTheLanguageOfTheRequest(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	for range 3 {
		signUpFrom(t, env, "x@example.org", ipN(1))
	}

	resp, body := signUpFrom(t, env, "x@example.org", ipN(1))

	for _, want := range []string{"Letters were already requested for this address", "spam", "try again in an hour", `value="x@example.org"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the page must hold %q:\n%s", want, body)
		}
	}

	if resp.Header.Get("Retry-After") != "3600" {
		t.Errorf("Retry-After: %q", resp.Header.Get("Retry-After"))
	}

	env.Clock.Advance(45 * time.Minute)

	_, russian := env.PostForm(t, "/signup", url.Values{"email": {"x@example.org"}}, "X-Forwarded-For", ipN(1), "Accept-Language", "ru")

	if !strings.Contains(russian, "попробуйте через полчаса") {
		t.Errorf("want the Russian text with half an hour:\n%s", russian)
	}
}

func TestTheRefusalNamesTheLongestWaitOfTheRulesThatStop(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	fill(t, env, "signup-address-hour", "x@example.org")
	fill(t, env, "signup-address-day", "x@example.org")

	resp, body := signUpFrom(t, env, "x@example.org", ipN(1))

	if resp.Header.Get("Retry-After") != "86400" || !strings.Contains(body, "in about a day") {
		t.Errorf("the hour rule would end sooner, but the day rule still stops: %q\n%s", resp.Header.Get("Retry-After"), body)
	}
}

func TestAWaitOfAlmostThreeHoursIsNotCalledACoupleOfHours(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	mustExec(
		t,
		env,
		"INSERT INTO request_limits (rule, key, count, window_ends_at) VALUES ('login-client', ?, 50, ?)",
		ipN(1),
		toStored(env.Clock.Now().Add(2*time.Hour+45*time.Minute)),
	)

	_, body := loginFrom(t, env, "ann@example.org", "wrong password", ipN(1))

	if !strings.Contains(body, "in about three hours") {
		t.Errorf("the wait must be said in words that are not earlier than the real time:\n%s", body)
	}

	_, russian := env.PostForm(t, "/login", url.Values{"email": {"ann@example.org"}, "password": {"x"}}, "X-Forwarded-For", ipN(1), "Accept-Language", "ru")

	if !strings.Contains(russian, "примерно через три часа") {
		t.Errorf("the Russian text must say the same:\n%s", russian)
	}
}

func TestTheWordsForTheWaitAreNeverEarlierThanTheWait(t *testing.T) {
	cases := map[time.Duration]string{
		time.Second:             "limit.wait.minutes",
		5 * time.Minute:         "limit.wait.minutes",
		5*time.Minute + 1:       "limit.wait.half_hour",
		30 * time.Minute:        "limit.wait.half_hour",
		31 * time.Minute:        "limit.wait.hour",
		time.Hour:               "limit.wait.hour",
		time.Hour + time.Second: "limit.wait.hours_few",
		3 * time.Hour:           "limit.wait.hours_few",
		4 * time.Hour:           "limit.wait.hours_many",
		12 * time.Hour:          "limit.wait.hours_many",
		13 * time.Hour:          "limit.wait.day",
		24 * time.Hour:          "limit.wait.day",
	}

	for wait, want := range cases {
		if got := waitKey(wait); got != want {
			t.Errorf("waitKey(%s) = %s, want %s", wait, got, want)
		}
	}
}

func TestTheRefusalPagesKeepWhatTheFormKeepsAndNeverThePassword(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	signUp(t, env, "joiner@example.org")

	token := linkToken(t, env, 0)

	fill(t, env, "create-client", ipN(1))
	fill(t, env, "login-client", ipN(1))

	_, create := createFrom(t, env, token, "Joiner Name", "joiner-id", ipN(1))
	resp, login := loginFrom(t, env, "joiner@example.org", "secret-password-xyz", ipN(1))

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("want 429, got %d", resp.StatusCode)
	}

	for _, want := range []string{`value="Joiner Name"`, `value="joiner-id"`, "Too many attempts to create an account"} {
		if !strings.Contains(create, want) {
			t.Errorf("the creation page must hold %q:\n%s", want, create)
		}
	}

	for page, body := range map[string]string{"creation": create, "login": login} {
		if strings.Contains(body, goodPassword) || strings.Contains(body, "secret-password-xyz") {
			t.Errorf("the %s page must not repeat a password", page)
		}
	}

	if strings.Contains(login, "joiner@example.org") || !strings.Contains(login, "Too many sign-in attempts") {
		t.Errorf("the login page keeps no address and names the limit:\n%s", login)
	}
}
