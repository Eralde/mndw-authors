package accounts

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/web/webtest"
)

var adminCSRFPattern = regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)

func newAdminFixture(t *testing.T, email string) (*webtest.Env, *Service, int64, string) {
	t.Helper()

	env, service := newEnv(t, testOptions{dev: true})

	newAuthor(t, env, email, "Admin Person", "admin-person")

	id, enrollmentCode, err := service.management.GrantAdmin(t.Context(), email)
	if err != nil {
		t.Fatal(err)
	}

	return env, service, id, enrollmentCode
}

func adminLogin(t *testing.T, env *webtest.Env, email string) *http.Cookie {
	t.Helper()

	resp, body := login(t, env, email, goodPassword)

	if resp.StatusCode != http.StatusSeeOther || (resp.Header.Get("Location") != "/totp/enroll" && resp.Header.Get("Location") != "/totp") {
		t.Fatalf("admin password must open only the authenticator flow: %d %q %q", resp.StatusCode, resp.Header.Get("Location"), body)
	}

	cookie := sessionCookieOf(resp)

	if cookie == nil {
		t.Fatal("admin password sign-in did not set a session")
	}

	return cookie
}

func csrfFromPage(t *testing.T, body string) string {
	t.Helper()

	match := adminCSRFPattern.FindStringSubmatch(body)

	if match == nil {
		t.Fatalf("page has no CSRF token: %q", body)
	}

	return match[1]
}

func postWithCookie(t *testing.T, env *webtest.Env, path string, values url.Values, cookie *http.Cookie) (*http.Response, string) {
	t.Helper()

	return env.PostForm(t, path, values, "Cookie", withCookie(cookie))
}

func adminTOTPCode(env *webtest.Env) string {
	return totpCode([]byte("12345678901234567890"), storedStep(env.Clock.Now()))
}

func completeAdminEnrollment(t *testing.T, env *webtest.Env, email, enrollmentCode string) *http.Cookie {
	t.Helper()

	passwordCookie := adminLogin(t, env, email)
	resp, body := env.Do(t, http.MethodGet, "/totp/enroll", nil, "Cookie", withCookie(passwordCookie))

	if resp.StatusCode != http.StatusOK || strings.Contains(body, fixedDevTOTPSeed) {
		t.Fatalf("enrollment code must be required before the seed: %d %q", resp.StatusCode, body)
	}

	csrf := csrfFromPage(t, body)
	resp, body = postWithCookie(t, env, "/totp/enroll", url.Values{
		"csrf_token":      {csrf},
		"enrollment_code": {enrollmentCode},
	}, passwordCookie)

	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Authenticator secret") || !strings.Contains(body, "otpauth://totp/") {
		t.Fatalf("a one-use enrollment code must reveal the seed and setup line: %d %q", resp.StatusCode, body)
	}

	seedMatch := regexp.MustCompile(`<code>([A-Z2-7 ]{20,})</code>`).FindStringSubmatch(body)

	if seedMatch == nil {
		t.Fatalf("enrollment page did not show a grouped seed: %q", body)
	}

	csrf = csrfFromPage(t, body)
	resp, body = postWithCookie(t, env, "/totp/enroll", url.Values{
		"csrf_token": {csrf},
		"code":       {adminTOTPCode(env)},
	}, passwordCookie)

	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin" {
		t.Fatalf("a valid authenticator code must finish enrollment: %d %q %q", resp.StatusCode, resp.Header.Get("Location"), body)
	}

	verifiedCookie := sessionCookieOf(resp)

	if verifiedCookie == nil || verifiedCookie.Value == passwordCookie.Value {
		t.Fatal("accepting the code must replace the half-open session id")
	}

	return verifiedCookie
}

func TestAdminEnrollmentIsOutOfBandThenTOTPOpensANewSession(t *testing.T) {
	env, _, accountID, enrollmentCode := newAdminFixture(t, "admin@example.org")

	passwordCookie := adminLogin(t, env, "admin@example.org")
	resp, body := env.Do(t, http.MethodGet, "/totp/enroll", nil, "Cookie", withCookie(passwordCookie))

	if resp.StatusCode != http.StatusOK || strings.Contains(body, fixedDevTOTPSeed) {
		t.Fatalf("a password-only session must not see the seed: %d %q", resp.StatusCode, body)
	}

	csrf := csrfFromPage(t, body)
	resp, body = postWithCookie(t, env, "/totp/enroll", url.Values{
		"csrf_token":      {csrf},
		"enrollment_code": {"wrong-code"},
	}, passwordCookie)

	if resp.StatusCode != http.StatusOK || strings.Contains(body, fixedDevTOTPSeed) ||
		!strings.Contains(body, "If you did not use it yourself, tell the server operator at once.") {
		t.Fatalf("a wrong enrollment code must not reveal the seed: %d %q", resp.StatusCode, body)
	}

	resp, body = postWithCookie(t, env, "/totp/enroll", url.Values{
		"csrf_token":      {csrf},
		"enrollment_code": {enrollmentCode},
	}, passwordCookie)

	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "otpauth://totp/") || !strings.Contains(body, "GEZD GNBV") {
		t.Fatalf("the operator code must show grouped seed and setup line: %d %q", resp.StatusCode, body)
	}

	seed := regexp.MustCompile(`<code>([A-Z2-7 ]{20,})</code>`).FindStringSubmatch(body)

	if seed == nil {
		t.Fatalf("the setup secret is missing: %q", body)
	}

	firstCSRF := csrfFromPage(t, body)
	replayCookie := adminLogin(t, env, "admin@example.org")
	_, replayForm := env.Do(t, http.MethodGet, "/totp/enroll", nil, "Cookie", withCookie(replayCookie))

	if strings.Contains(replayForm, seed[1]) || strings.Contains(replayForm, "otpauth://") {
		t.Fatal("a second password-only session must not see pending authenticator data")
	}

	replayResp, replayBody := postWithCookie(t, env, "/totp/enroll", url.Values{
		"csrf_token":      {csrfFromPage(t, replayForm)},
		"enrollment_code": {enrollmentCode},
	}, replayCookie)

	if replayResp.StatusCode != http.StatusOK || strings.Contains(replayBody, "otpauth://") || strings.Contains(replayBody, seed[1]) {
		t.Fatalf("a one-use enrollment code cannot authorize a second session: %d %q", replayResp.StatusCode, replayBody)
	}

	resp, reloaded := env.Do(t, http.MethodGet, "/totp/enroll", nil, "Cookie", withCookie(passwordCookie))

	if resp.StatusCode != http.StatusOK || !strings.Contains(reloaded, seed[1]) {
		t.Fatalf("reload must show the same pending secret: %d %q", resp.StatusCode, reloaded)
	}

	_, secondTab := env.Do(t, http.MethodGet, "/totp/enroll", nil, "Cookie", withCookie(passwordCookie))

	if !strings.Contains(secondTab, seed[1]) {
		t.Fatalf("an open tab must show the same pending secret: %q", secondTab)
	}

	resp, _ = postWithCookie(t, env, "/totp/enroll", url.Values{
		"csrf_token": {firstCSRF},
		"code":       {adminTOTPCode(env)},
	}, passwordCookie)
	verifiedCookie := sessionCookieOf(resp)

	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin" || verifiedCookie == nil || verifiedCookie.Value == passwordCookie.Value {
		t.Fatalf("a current code must activate the secret and rotate the session: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	if _, body = env.Do(t, http.MethodGet, "/admin", nil, "Cookie", withCookie(verifiedCookie)); !strings.Contains(body, "Admin Person") || !strings.Contains(body, "Versions waiting for review") || strings.Contains(body, "otpauth://") {
		t.Errorf("the gated page must show only the account name and empty state: %q", body)
	}

	var active, pending []byte
	var lastStep int64

	if err := env.Store.DB().QueryRow("SELECT totp_secret, totp_pending_secret, totp_last_step FROM accounts WHERE id = ?", accountID).Scan(&active, &pending, &lastStep); err != nil {
		t.Fatal(err)
	}

	if len(active) == 0 || len(pending) != 0 || lastStep != storedStep(env.Clock.Now()) || bytes.Contains(active, []byte(fixedDevTOTPSeed)) {
		t.Errorf("accepted setup must activate encrypted seed and step only: active=%x pending=%x step=%d", active, pending, lastStep)
	}

	if strings.Contains(env.Logs.String(), "admin@example.org") || strings.Contains(env.Logs.String(), enrollmentCode) {
		t.Fatal("admin sign-in log must not contain address or enrollment code")
	}

	if !strings.Contains(env.Logs.String(), "authenticator enrollment started") ||
		!strings.Contains(env.Logs.String(), "account="+fmt.Sprint(accountID)) {
		t.Fatalf("accepted enrollment must log its account number: %s", env.Logs.String())
	}
}

func TestAdminTOTPCodeIsNotReusableAndEachAcceptedCodeRotatesSession(t *testing.T) {
	env, _, _, code := newAdminFixture(t, "admin@example.org")
	verified := completeAdminEnrollment(t, env, "admin@example.org", code)

	_, accountPage := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(verified))
	csrf := csrfFromPage(t, accountPage)
	_, _ = postWithCookie(t, env, "/logout", url.Values{"csrf_token": {csrf}}, verified)

	passwordCookie := adminLogin(t, env, "admin@example.org")
	resp, form := env.Do(t, http.MethodGet, "/totp", nil, "Cookie", withCookie(passwordCookie))

	if resp.StatusCode != http.StatusOK || strings.Contains(form, fixedDevTOTPSeed) {
		t.Fatalf("later sign-in shows only code form: %d %q", resp.StatusCode, form)
	}

	csrf = csrfFromPage(t, form)
	resp, body := postWithCookie(t, env, "/totp", url.Values{"csrf_token": {csrf}, "code": {adminTOTPCode(env)}}, passwordCookie)

	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "already used") {
		t.Fatalf("the enrollment code's step must not be accepted twice: %d %q", resp.StatusCode, body)
	}

	previous := adminTOTPCode(env)

	env.Clock.Advance(totpPeriod)

	current := adminTOTPCode(env)

	for current == previous {
		env.Clock.Advance(totpPeriod)

		current = adminTOTPCode(env)
	}

	_, form = env.Do(t, http.MethodGet, "/totp", nil, "Cookie", withCookie(passwordCookie))
	csrf = csrfFromPage(t, form)
	resp, _ = postWithCookie(t, env, "/totp", url.Values{"csrf_token": {csrf}, "code": {current}}, passwordCookie)
	newCookie := sessionCookieOf(resp)

	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin" || newCookie == nil || newCookie.Value == passwordCookie.Value {
		t.Fatalf("a new current step must verify and rotate the session: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	_, accountPage = env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(newCookie))

	if csrfFromPage(t, accountPage) == csrf {
		t.Fatal("accepting a code must rotate the CSRF token")
	}

	env.Clock.Advance(totpPeriod)

	olderCookie := adminLogin(t, env, "admin@example.org")
	_, form = env.Do(t, http.MethodGet, "/totp", nil, "Cookie", withCookie(olderCookie))
	resp, body = postWithCookie(t, env, "/totp", url.Values{
		"csrf_token": {csrfFromPage(t, form)},
		"code":       {current},
	}, olderCookie)

	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "already used") {
		t.Fatalf("an earlier accepted step must stay refused inside the skew window: %d %q", resp.StatusCode, body)
	}
}

func TestWrongTOTPPageCodesCountAcrossClientsAndSessions(t *testing.T) {
	env, _, _, enrollmentCode := newAdminFixture(t, "totp-limit@example.org")

	completeAdminEnrollment(t, env, "totp-limit@example.org", enrollmentCode)

	cookies := []*http.Cookie{
		adminLogin(t, env, "totp-limit@example.org"),
		adminLogin(t, env, "totp-limit@example.org"),
	}
	wrong := "000000"

	if wrong == adminTOTPCode(env) {
		wrong = "000001"
	}

	for i := 0; i < 10; i++ {
		cookie := cookies[i%len(cookies)]
		client := ipN(i + 1)
		_, page := env.Do(t, http.MethodGet, "/totp", nil, "Cookie", withCookie(cookie), "X-Forwarded-For", client)
		resp, _ := env.PostForm(t, "/totp", url.Values{
			"csrf_token": {csrfFromPage(t, page)},
			"code":       {wrong},
		}, "Cookie", withCookie(cookie), "X-Forwarded-For", client)

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("wrong code %d must be counted and shown as invalid, got %d", i+1, resp.StatusCode)
		}
	}

	cookie := cookies[1]
	_, page := env.Do(t, http.MethodGet, "/totp", nil, "Cookie", withCookie(cookie), "X-Forwarded-For", ipN(11))
	resp, _ := env.PostForm(t, "/totp", url.Values{"csrf_token": {csrfFromPage(t, page)}, "code": {wrong}},
		"Cookie", withCookie(cookie), "X-Forwarded-For", ipN(11))

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("the eleventh page-level wrong code must be refused across clients and sessions: %d", resp.StatusCode)
	}
}

func TestWrongEnrollmentPageCodesCountAcrossClientsAndSessions(t *testing.T) {
	env, _, _, _ := newAdminFixture(t, "enroll-limit@example.org")
	cookies := []*http.Cookie{
		adminLogin(t, env, "enroll-limit@example.org"),
		adminLogin(t, env, "enroll-limit@example.org"),
	}

	for i := 0; i < 10; i++ {
		cookie := cookies[i%len(cookies)]
		client := ipN(i + 1)
		_, page := env.Do(t, http.MethodGet, "/totp/enroll", nil, "Cookie", withCookie(cookie), "X-Forwarded-For", client)
		resp, body := env.PostForm(t, "/totp/enroll", url.Values{
			"csrf_token":      {csrfFromPage(t, page)},
			"enrollment_code": {"wrong-enrollment-code"},
		}, "Cookie", withCookie(cookie), "X-Forwarded-For", client)

		if resp.StatusCode != http.StatusOK || !strings.Contains(body, "enrollment code is wrong") {
			t.Fatalf("wrong enrollment code %d must be counted and shown as invalid, got %d %q", i+1, resp.StatusCode, body)
		}
	}

	cookie := cookies[1]
	_, page := env.Do(t, http.MethodGet, "/totp/enroll", nil, "Cookie", withCookie(cookie), "X-Forwarded-For", ipN(11))
	resp, _ := env.PostForm(t, "/totp/enroll", url.Values{
		"csrf_token":      {csrfFromPage(t, page)},
		"enrollment_code": {"wrong-enrollment-code"},
	}, "Cookie", withCookie(cookie), "X-Forwarded-For", ipN(11))

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("the eleventh page-level wrong enrollment code must be refused across clients and sessions: %d", resp.StatusCode)
	}
}

func TestWrongEnrollmentCompletionCodesCountAtThePage(t *testing.T) {
	env, _, _, enrollmentCode := newAdminFixture(t, "completion-limit@example.org")
	cookie := adminLogin(t, env, "completion-limit@example.org")
	_, page := env.Do(t, http.MethodGet, "/totp/enroll", nil, "Cookie", withCookie(cookie))
	resp, body := postWithCookie(t, env, "/totp/enroll", url.Values{
		"csrf_token":      {csrfFromPage(t, page)},
		"enrollment_code": {enrollmentCode},
	}, cookie)

	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Authenticator secret") {
		t.Fatalf("the valid enrollment code must authorize setup: %d %q", resp.StatusCode, body)
	}

	wrong := "000000"

	if wrong == adminTOTPCode(env) {
		wrong = "000001"
	}

	csrf := csrfFromPage(t, body)

	for i := 0; i < 10; i++ {
		client := ipN(i + 1)
		resp, _ = env.PostForm(t, "/totp/enroll", url.Values{"csrf_token": {csrf}, "code": {wrong}},
			"Cookie", withCookie(cookie), "X-Forwarded-For", client)

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("wrong setup code %d must be counted and shown as invalid, got %d", i+1, resp.StatusCode)
		}
	}

	resp, _ = env.PostForm(t, "/totp/enroll", url.Values{"csrf_token": {csrf}, "code": {wrong}},
		"Cookie", withCookie(cookie), "X-Forwarded-For", ipN(11))

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("the eleventh wrong setup code must be refused, got %d", resp.StatusCode)
	}
}

func TestTwoConcurrentAdminCodesAcceptAtMostOneSession(t *testing.T) {
	env, _, _, code := newAdminFixture(t, "admin@example.org")

	completeAdminEnrollment(t, env, "admin@example.org", code)

	env.Clock.Advance(totpPeriod)

	cookies := []*http.Cookie{adminLogin(t, env, "admin@example.org"), adminLogin(t, env, "admin@example.org")}
	csrf := make([]string, len(cookies))

	for i, cookie := range cookies {
		_, body := env.Do(t, http.MethodGet, "/totp", nil, "Cookie", withCookie(cookie))
		csrf[i] = csrfFromPage(t, body)
	}

	start := make(chan struct{})
	statuses := make(chan int, 2)
	var workers sync.WaitGroup

	for i, cookie := range cookies {
		workers.Add(1)

		go func(i int, cookie *http.Cookie) {
			defer workers.Done()

			<-start

			resp, _ := postWithCookie(t, env, "/totp", url.Values{
				"csrf_token": {csrf[i]},
				"code":       {adminTOTPCode(env)},
			}, cookie)
			statuses <- resp.StatusCode
		}(i, cookie)
	}

	close(start)
	workers.Wait()
	close(statuses)

	accepted := 0

	for status := range statuses {
		if status == http.StatusSeeOther {
			accepted++
		}
	}

	if accepted != 1 {
		t.Fatalf("parallel requests with one step must accept one session, got %d", accepted)
	}
}

func TestHalfOpenAdminSessionIsLimitedAndExpires(t *testing.T) {
	env, _, _, _ := newAdminFixture(t, "admin@example.org")
	cookie := adminLogin(t, env, "admin@example.org")

	for _, path := range []string{"/", "/login"} {
		if resp, _ := env.Do(t, http.MethodGet, path, nil, "Cookie", withCookie(cookie)); resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/totp" {
			t.Errorf("a half-open administrator who visits %s must return to the code page: %d %q", path, resp.StatusCode, resp.Header.Get("Location"))
		}
	}

	if resp, _ := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(cookie)); resp.StatusCode != http.StatusForbidden {
		t.Errorf("half-open admin session cannot use account page: %d", resp.StatusCode)
	}

	if resp, _ := env.Do(t, http.MethodGet, "/admin", nil, "Cookie", withCookie(cookie)); resp.StatusCode != http.StatusForbidden {
		t.Errorf("half-open admin session cannot open admin page: %d", resp.StatusCode)
	}

	if resp, _ := env.Do(t, http.MethodGet, "/totp/enroll", nil, "Cookie", withCookie(cookie)); resp.StatusCode != http.StatusOK {
		t.Errorf("half-open admin session can open enrollment: %d", resp.StatusCode)
	}

	env.Clock.Advance(adminHalfOpenLifetime)

	resp, _ := env.Do(t, http.MethodGet, "/totp/enroll", nil, "Cookie", withCookie(cookie))

	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" || sessionCount(t, env) != 0 {
		t.Fatalf("half-open session expires after ten minutes: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

}

func TestEnrollmentAcceptanceRejectsAnExpiredHalfOpenSession(t *testing.T) {
	env, service, accountID, enrollmentCode := newAdminFixture(t, "expired-session@example.org")
	cookie := adminLogin(t, env, "expired-session@example.org")

	if _, accepted, err := service.management.beginEnrollment(t.Context(), accountID, cookie.Value, enrollmentCode); err != nil || !accepted {
		t.Fatalf("the live half-open session must begin enrollment: accepted=%t err=%v", accepted, err)
	}

	env.Clock.Advance(adminHalfOpenLifetime)

	_, _, err := service.management.acceptTOTP(t.Context(), accountID, cookie.Value, storedStep(env.Clock.Now()), true)
	if !errors.Is(err, errSessionEnded) {
		t.Fatalf("enrollment acceptance must reject the expired session inside its transaction: %v", err)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM accounts WHERE id = ? AND totp_secret IS NOT NULL", accountID); got != 0 {
		t.Fatalf("rejected acceptance must roll back activation, got %d active rows", got)
	}
}

func TestAdminCodeLimitExpiresWithoutExtendingAndLogsAccountNumber(t *testing.T) {
	env, service, accountID, _ := newAdminFixture(t, "admin@example.org")

	for i := 0; i < 10; i++ {
		_, stopped, err := service.count(t.Context(), actionTOTP, "admin@example.org", "203.0.113.8")
		if err != nil || stopped != nil {
			t.Fatalf("attempt %d must be counted before refusal: %v %v", i+1, stopped, err)
		}
	}

	_, stopped, err := service.count(t.Context(), actionTOTP, "admin@example.org", "203.0.113.8")
	if err != nil || stopped == nil || stopped.wait != 24*time.Hour {
		t.Fatalf("attempt after the daily cap must be refused for the fixed window: %v %v", stopped, err)
	}

	logs := env.Logs.String()

	if !strings.Contains(logs, "account="+fmt.Sprint(accountID)) || !strings.Contains(logs, "totp-account-day") || strings.Contains(logs, "admin@example.org") || strings.Contains(logs, "incorrect") {
		t.Errorf("limit refusal must log account number and rule only: %s", logs)
	}

	if strings.Count(logs, "request limit reached") != 1 {
		t.Fatalf("the first limit refusal must be logged once, got %q", logs)
	}

	if _, stopped, err = service.count(t.Context(), actionTOTP, "admin@example.org", "203.0.113.8"); err != nil || stopped == nil {
		t.Fatalf("a later attempt in a full TOTP window must still be refused: %v %v", stopped, err)
	}

	if strings.Count(env.Logs.String(), "request limit reached") != 2 {
		t.Fatalf("every authenticator limit refusal must be logged: %s", env.Logs.String())
	}

	env.Clock.Advance(24 * time.Hour)

	_, stopped, err = service.count(t.Context(), actionTOTP, "admin@example.org", "203.0.113.8")
	if err != nil || stopped != nil {
		t.Errorf("the fixed window expires and is not extended by refusals: %v %v", stopped, err)
	}
}

func TestTOTPSecretNeedsEncryptionKeyOutsideDev(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "plain@example.org", "Plain Person", "plain-person")

	management, err := NewManagement(ManagementOptions{Store: env.Store, Clock: env.Clock, Logger: env.Logger})
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err = management.GrantAdmin(t.Context(), "plain@example.org"); err == nil || !strings.Contains(err.Error(), "ADMIN_TOTP_KEY") {
		t.Fatalf("production admin grant needs the external key, got %v", err)
	}
}

func TestServiceRefusesAnExistingAdminWithoutTheExternalKey(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "key-check@example.org", "Key Check", "key-check")

	if err := exec(t, env, "UPDATE accounts SET is_admin = 1 WHERE email_key = 'key-check@example.org'"); err != nil {
		t.Fatal(err)
	}

	_, err := New(Options{
		Store:   env.Store,
		Clock:   env.Clock,
		Logger:  env.Logger,
		Catalog: env.Catalog,
		BaseURL: "https://authors.example.org",
	})
	if err == nil || !strings.Contains(err.Error(), "ADMIN_TOTP_KEY") {
		t.Fatalf("service startup with an admin must require the external key, got %v", err)
	}
}

func TestEnrollmentCodeIsOneUseAndRequiresAnExistingUnblockedAccount(t *testing.T) {
	env, service := newEnv(t, testOptions{dev: true})

	if _, _, err := service.management.GrantAdmin(t.Context(), "missing@example.org"); err == nil {
		t.Fatal("grant must refuse an unknown account")
	}

	newAuthor(t, env, "admin@example.org", "Admin Person", "admin-person")

	if _, err := service.management.BlockAccount(t.Context(), "admin@example.org"); err != nil {
		t.Fatal(err)
	}

	if _, _, err := service.management.GrantAdmin(t.Context(), "admin@example.org"); err == nil {
		t.Fatal("grant must refuse a blocked account")
	}

	if _, err := service.management.UnblockAccount(t.Context(), "admin@example.org"); err != nil {
		t.Fatal(err)
	}

	oldCookie := loginCookie(t, env, "admin@example.org")

	accountID, enrollmentCode, err := service.management.GrantAdmin(t.Context(), "admin@example.org")
	if err != nil {
		t.Fatal(err)
	}

	if sessionCount(t, env) != 0 {
		t.Fatal("granting admin must end the account's existing sessions")
	}

	if resp, _ := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(oldCookie)); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("a pre-grant session must not survive the role change: %d", resp.StatusCode)
	}

	var codeHash []byte

	if err = env.Store.DB().QueryRow("SELECT admin_enrollment_hash FROM accounts WHERE id = ?", accountID).Scan(&codeHash); err != nil {
		t.Fatal(err)
	}

	if len(codeHash) != 32 || bytes.Contains(codeHash, []byte(enrollmentCode)) {
		t.Fatal("only a hash of the one-use code may be stored")
	}

	if _, _, err = service.management.GrantAdmin(t.Context(), "admin@example.org"); err == nil {
		t.Fatal("a repeated grant must refuse and preserve recovery through reset-totp")
	}

	if _, _, err = service.management.ResetTOTP(t.Context(), "admin@example.org"); err != nil {
		t.Fatal(err)
	}
}

func TestManagementDeleteAndExportStayAddressScoped(t *testing.T) {
	env, service := newEnv(t, testOptions{dev: true})

	newAuthor(t, env, "remove+tag@example.org", "Retained Name", "retained-author")

	id, _, err := service.management.GrantAdmin(t.Context(), "remove+tag@example.org")
	if err != nil {
		t.Fatal(err)
	}

	if _, err = service.management.BlockAccount(t.Context(), "retained-author"); err != nil {
		t.Fatal(err)
	}

	if _, _, err = service.count(t.Context(), actionTOTP, "remove+tag@example.org", "203.0.113.8"); err != nil {
		t.Fatal(err)
	}

	if _, _, err = service.count(t.Context(), actionLogin, "remove+tag@example.org", "203.0.113.8"); err != nil {
		t.Fatal(err)
	}

	if resp, _ := signUp(t, env, "remove+tag@example.org"); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("create a retained sign-up link for delete coverage: %d", resp.StatusCode)
	}

	_, data, err := service.management.ExportAccount(t.Context(), "retained-author")
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(data, []byte(`"rule": "totp-account-day"`)) ||
		!bytes.Contains(data, []byte(`"key": "203.0.113.8|remove+tag@example.org"`)) || bytes.Contains(data, []byte(`"rule": "totp-client"`)) {
		t.Fatalf("export must include address and account-pair counters but omit the shared client counter: %s", data)
	}

	for _, field := range []string{"password_hash", "totp_secret", "admin_enrollment_hash", "token_hash", "csrf_token", "rule:totp-client"} {
		if !bytes.Contains(data, []byte(field)) {
			t.Errorf("export must name omitted field %q", field)
		}
	}

	if bytes.Contains(data, []byte(goodPassword)) || bytes.Contains(data, []byte("GEZDG")) {
		t.Error("export must not contain password or authenticator secret")
	}

	if _, err = service.management.DeleteAccount(t.Context(), "remove+tag@example.org"); err != nil {
		t.Fatal(err)
	}

	var email, emailKey, hash any
	var name, authorID string

	if err = env.Store.DB().QueryRow("SELECT email, email_key, password_hash, display_name, author_id FROM accounts WHERE id = ?", id).Scan(&email, &emailKey, &hash, &name, &authorID); err != nil {
		t.Fatal(err)
	}

	if email != nil || emailKey != nil || hash != nil || name != "Retained Name" || authorID != "retained-author" {
		t.Errorf("deletion must keep public identity and remove private credentials: %v %v %v %q %q", email, emailKey, hash, name, authorID)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM sessions WHERE account_id = ?", id); got != 0 {
		t.Errorf("deletion must remove sessions, got %d", got)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM request_limits WHERE rule IN ('totp-account-day','login-address','login-pair') AND key LIKE '%remove+tag@example.org'"); got != 0 {
		t.Errorf("deletion must remove the account's address counters, got %d", got)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM signup_links WHERE email_key = ?", "remove+tag@example.org"); got != 0 {
		t.Errorf("deletion must remove sign-up links, got %d", got)
	}
}

func TestAccountExportIncludesRepositoryCheckResults(t *testing.T) {
	env, service := newEnv(t, testOptions{dev: true})

	newAuthor(t, env, "checks@example.org", "Check Owner", "check-owner")

	var accountID int64

	if err := env.Store.DB().QueryRowContext(t.Context(), "SELECT id FROM accounts WHERE author_id = ?", "check-owner").Scan(&accountID); err != nil {
		t.Fatal(err)
	}

	result, err := env.Store.DB().ExecContext(t.Context(),
		`INSERT INTO plugin_registrations (account_id, name, name_fold, source_url, folder, license, created_at, updated_at)
		VALUES (?, 'sample-widget', 'sample-widget', 'https://source.example.org/repo', 'plugins/sample', 'MIT', 100, 100)`,
		accountID,
	)
	if err != nil {
		t.Fatal(err)
	}

	registrationID, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}

	for _, row := range []struct {
		state, version, level, code, outcome string
	}{
		{state: "waiting-review", version: "1.2.3", level: "0.8"},
		{state: "check-failed", code: "check-archive-invalid", outcome: "failed"},
	} {
		job, insertErr := env.Store.DB().ExecContext(t.Context(),
			`INSERT INTO build_jobs (state, source_url, tag, folder, created_at) VALUES ('succeeded',
			'https://source.example.org/repo', 'v1.2.3', 'plugins/sample', 100)`,
		)

		if insertErr != nil {
			t.Fatal(insertErr)
		}

		jobID, idErr := job.LastInsertId()

		if idErr != nil {
			t.Fatal(idErr)
		}

		var outcome, closed any

		if row.outcome != "" {
			outcome = row.outcome
			closed = int64(200)
		}

		if _, insertErr = env.Store.DB().ExecContext(t.Context(),
			`INSERT INTO plugin_submissions (account_id, registration_id, plugin_name, source_url, folder, license, tag, lang,
			job_id, created_at, outcome, closed_at, check_state, check_code, check_version, check_level)
			VALUES (?, ?, 'sample-widget', 'https://source.example.org/repo', 'plugins/sample', 'MIT', 'v1.2.3', 'en',
			?, 100, ?, ?, ?, ?, ?, ?)`,
			accountID,
			registrationID,
			jobID,
			outcome,
			closed,
			row.state,
			row.code,
			row.version,
			row.level,
		); insertErr != nil {
			t.Fatal(insertErr)
		}
	}

	_, data, err := service.management.ExportAccount(t.Context(), "check-owner")
	if err != nil {
		t.Fatal(err)
	}

	var exported accountExport

	if err = json.Unmarshal(data, &exported); err != nil {
		t.Fatal(err)
	}

	if len(exported.PluginSubmissions) != 2 || exported.PluginSubmissions[0].CheckState != "waiting-review" ||
		exported.PluginSubmissions[0].CheckedVersion != "1.2.3" || exported.PluginSubmissions[0].CheckLevel != "0.8" ||
		exported.PluginSubmissions[1].CheckState != "check-failed" ||
		exported.PluginSubmissions[1].CheckCode != "check-archive-invalid" {
		t.Fatalf("the export keeps check state, reason, version and level: %+v", exported.PluginSubmissions)
	}
}

func TestDeleteAndExportKeepPipeAndTaggedAddressesSeparate(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann", "ann")
	newAuthor(t, env, "x|ann@example.org", "Pipe Ann", "pipe-ann")
	newAuthor(t, env, "ann+work@example.org", "Tagged Ann", "tagged-ann")

	for _, email := range []string{"ann@example.org", "x|ann@example.org", "ann+work@example.org"} {
		if _, _, err := service.count(t.Context(), actionTOTP, email, "203.0.113.9"); err != nil {
			t.Fatal(err)
		}
	}

	_, annExport, err := service.management.ExportAccount(t.Context(), "ann@example.org")
	if err != nil {
		t.Fatal(err)
	}

	var annData accountExport

	if err = json.Unmarshal(annExport, &annData); err != nil {
		t.Fatal(err)
	}

	if !hasTOTPAccountLimit(annData, "ann@example.org") || hasTOTPAccountLimit(annData, "x|ann@example.org") {
		t.Fatalf("export for Ann must include only her exact TOTP counter: %s", annExport)
	}

	_, taggedExport, err := service.management.ExportAccount(t.Context(), "ann+work@example.org")
	if err != nil {
		t.Fatal(err)
	}

	var taggedData accountExport

	if err = json.Unmarshal(taggedExport, &taggedData); err != nil {
		t.Fatal(err)
	}

	if !hasTOTPAccountLimit(taggedData, "ann+work@example.org") || hasTOTPAccountLimit(taggedData, "ann@example.org") {
		t.Fatalf("export for the tagged address must include only its exact TOTP counter: %s", taggedExport)
	}

	if _, err = service.management.DeleteAccount(t.Context(), "ann+work@example.org"); err != nil {
		t.Fatal(err)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM request_limits WHERE rule = 'totp-account-day' AND key = ?", "ann@example.org"); got != 1 {
		t.Fatalf("deleting the tagged address must preserve Ann's counter, got %d", got)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM request_limits WHERE rule = 'totp-account-day' AND key = ?", "ann+work@example.org"); got != 0 {
		t.Fatalf("deleting the tagged account must remove its own counter, got %d", got)
	}

	if _, err = service.management.DeleteAccount(t.Context(), "ann@example.org"); err != nil {
		t.Fatal(err)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM request_limits WHERE rule = 'totp-account-day' AND key = ?", "x|ann@example.org"); got != 1 {
		t.Fatalf("deleting Ann must preserve the pipe address counter, got %d", got)
	}
}

func hasTOTPAccountLimit(export accountExport, key string) bool {
	for _, current := range export.RequestLimits {
		if current.Rule == "totp-account-day" && current.Key == key {
			return true
		}
	}

	return false
}

func TestAccountLimitScopesRejectUnclassifiedRules(t *testing.T) {
	_, err := limitScopesForAccount("owner@example.org", []rule{{name: "new-client-limit", by: byClient}})
	if err == nil || !strings.Contains(err.Error(), "no account scope or holds-none reason") {
		t.Fatalf("a new accountless rule needs an explicit reason: %v", err)
	}
}

func TestAccountExportSchemaInventoryFailsOnUnknownColumns(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	if issues := accountExportSchemaIssues(t, env); len(issues) != 0 {
		t.Fatalf("current export schema has uncovered fields: %s", strings.Join(issues, "; "))
	}

	if _, err := env.Store.DB().Exec("ALTER TABLE accounts ADD COLUMN review_unknown_field TEXT"); err != nil {
		t.Fatal(err)
	}

	issues := accountExportSchemaIssues(t, env)

	if !strings.Contains(strings.Join(issues, "; "), "accounts.review_unknown_field") {
		t.Fatalf("an unhandled database field must fail the inventory: %v", issues)
	}
}

func accountExportSchemaIssues(t *testing.T, env *webtest.Env) []string {
	t.Helper()

	known := map[string]map[string]bool{}

	for table, value := range map[string]any{
		"accounts":             exportedAccount{},
		"sessions":             exportedSession{},
		"signup_links":         exportedSignupLink{},
		"reset_links":          exportedResetLink{},
		"request_limits":       exportedRequestLimit{},
		"plugin_registrations": exportedPluginRegistration{},
		"plugin_submissions":   exportedPluginSubmission{},
		"build_jobs":           exportedBuild{},
		"build_archives":       exportedBuildArchive{},
	} {
		known[table] = structDBFields(value)
	}

	for _, omission := range baseAccountExportOmissions {
		if known[omission.Table] == nil {
			known[omission.Table] = make(map[string]bool)
		}

		known[omission.Table][omission.Field] = true
	}

	rows, err := env.Store.DB().Query("SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = rows.Close() }()

	var issues []string
	seenTables := make(map[string]bool)

	for rows.Next() {
		var table string

		if err = rows.Scan(&table); err != nil {
			t.Fatal(err)
		}

		seenTables[table] = true
		columnRows, queryErr := env.Store.DB().Query("PRAGMA table_info(" + table + ")")

		if queryErr != nil {
			t.Fatal(queryErr)
		}

		for columnRows.Next() {
			var cid, notNull, primary int
			var name, kind string
			var defaultValue any

			if queryErr = columnRows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &primary); queryErr != nil {
				_ = columnRows.Close()

				t.Fatal(queryErr)
			}

			if !known[table][name] {
				issues = append(issues, table+"."+name)
			}
		}

		if queryErr = columnRows.Err(); queryErr != nil {
			_ = columnRows.Close()

			t.Fatal(queryErr)
		}

		_ = columnRows.Close()
	}

	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}

	for table := range known {
		if !seenTables[table] {
			issues = append(issues, table+".<missing table>")
		}
	}

	return issues
}

func structDBFields(value any) map[string]bool {
	typ := reflect.TypeOf(value)
	fields := make(map[string]bool)

	for i := 0; i < typ.NumField(); i++ {
		if name := typ.Field(i).Tag.Get("db"); name != "" {
			fields[name] = true
		}
	}

	return fields
}

func TestHalfOpenExpirationDoesNotNeedToKeepEnrollmentCode(t *testing.T) {
	env, service, _, enrollmentCode := newAdminFixture(t, "admin@example.org")
	cookie := adminLogin(t, env, "admin@example.org")
	_, form := env.Do(t, http.MethodGet, "/totp/enroll", nil, "Cookie", withCookie(cookie))
	resp, _ := postWithCookie(t, env, "/totp/enroll", url.Values{
		"csrf_token":      {csrfFromPage(t, form)},
		"enrollment_code": {enrollmentCode},
	}, cookie)

	if resp.StatusCode != http.StatusOK {
		t.Fatal("enrollment setup should start before expiration")
	}

	env.Clock.Advance(adminHalfOpenLifetime)

	if resp, _ = env.Do(t, http.MethodGet, "/totp/enroll", nil, "Cookie", withCookie(cookie)); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("abandoned half-open session must expire: %d", resp.StatusCode)
	}

	if _, _, err := service.management.ResetTOTP(t.Context(), "admin@example.org"); err != nil {
		t.Fatal(err)
	}
}

func TestManagementRefusesBlockedAdminEnrollment(t *testing.T) {
	env, service := newEnv(t, testOptions{dev: true})

	newAuthor(t, env, "block-admin@example.org", "Blocked Admin", "blocked-admin")

	if _, _, err := service.management.GrantAdmin(t.Context(), "block-admin@example.org"); err != nil {
		t.Fatal(err)
	}

	if _, err := service.management.BlockAccount(t.Context(), "block-admin@example.org"); err != nil {
		t.Fatal(err)
	}

	if _, _, err := service.management.ResetTOTP(t.Context(), "block-admin@example.org"); err != nil {
		t.Fatalf("operator reset is allowed for a blocked administrator: %v", err)
	}

	if _, err := service.management.RevokeAdmin(t.Context(), "block-admin@example.org"); err != nil {
		t.Fatal(err)
	}
}

func TestBlockedAccountCannotUseSessionsOrResetLinksAfterUnblock(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	newAuthor(t, env, "blocked@example.org", "Blocked Person", "blocked-person")

	cookie := loginCookie(t, env, "blocked@example.org")

	requestReset(t, env, "blocked@example.org")
	waitLetters(t, service)

	reset := resetToken(t, env, 1)

	if got := queryCount(t, env, "SELECT COUNT(*) FROM reset_links WHERE account_id IS NOT NULL"); got != 1 {
		t.Fatalf("expected one live reset link before block, got %d", got)
	}

	if _, err := service.management.BlockAccount(t.Context(), "blocked@example.org"); err != nil {
		t.Fatal(err)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM sessions"); got != 0 {
		t.Errorf("blocking must end sessions, got %d", got)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM reset_links WHERE account_id IS NOT NULL"); got != 0 {
		t.Errorf("blocking must delete open reset links, got %d", got)
	}

	var accountID int64

	if err := env.Store.DB().QueryRow("SELECT id FROM accounts WHERE email_key = ?", "blocked@example.org").Scan(&accountID); err != nil {
		t.Fatal(err)
	}

	if _, err := env.Store.DB().Exec(
		"INSERT INTO reset_links (token_hash, account_id, expires_at) VALUES (?, ?, ?)",
		hashToken(reset), accountID, toStored(env.Clock.Now().Add(time.Hour)),
	); err != nil {
		t.Fatal(err)
	}

	if resp, body := env.Do(t, http.MethodGet, "/reset/"+reset, nil); resp.StatusCode != http.StatusOK || strings.Contains(body, "<form") {
		t.Fatalf("a blocked reset link must not show a usable form: %d %q", resp.StatusCode, body)
	}

	var oldHash string

	if err := env.Store.DB().QueryRow("SELECT password_hash FROM accounts WHERE id = ?", accountID).Scan(&oldHash); err != nil {
		t.Fatal(err)
	}

	if resp, body := setPassword(t, env, reset, newPassword); resp.StatusCode != http.StatusOK || !strings.Contains(body, "invalid, expired or already used") {
		t.Fatalf("a reset link still in the table must not work while blocked: %d %q", resp.StatusCode, body)
	}

	var gotHash string

	if err := env.Store.DB().QueryRow("SELECT password_hash FROM accounts WHERE id = ?", accountID).Scan(&gotHash); err != nil {
		t.Fatal(err)
	}

	if gotHash != oldHash {
		t.Fatal("a blocked reset link changed the password")
	}

	if _, err := env.Store.DB().Exec("DELETE FROM reset_links WHERE token_hash = ?", hashToken(reset)); err != nil {
		t.Fatal(err)
	}

	if resp, _ := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(cookie)); resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Errorf("a blocked session must be unusable: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	blocked, blockedBody := login(t, env, "blocked@example.org", goodPassword)
	wrong, wrongBody := login(t, env, "blocked@example.org", "wrong password")

	if blocked.StatusCode != wrong.StatusCode || blocked.StatusCode != http.StatusOK || blockedBody != wrongBody {
		t.Errorf("blocked sign-in must match a wrong password: %d/%d", blocked.StatusCode, wrong.StatusCode)
	}

	if _, body := setPassword(t, env, reset, newPassword); !strings.Contains(body, "invalid, expired or already used") {
		t.Errorf("the old reset link must be dead while blocked: %q", body)
	}

	letters := len(env.Letters(t))

	requestReset(t, env, "blocked@example.org")
	waitLetters(t, service)

	if len(env.Letters(t)) != letters {
		t.Error("a blocked account must not get a reset letter")
	}

	if _, err := service.management.UnblockAccount(t.Context(), "blocked@example.org"); err != nil {
		t.Fatal(err)
	}

	if _, body := setPassword(t, env, reset, newPassword); !strings.Contains(body, "invalid, expired or already used") {
		t.Errorf("unblocking must not revive an old reset link: %q", body)
	}

	if resp, body := login(t, env, "blocked@example.org", goodPassword); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("unblocking allows a fresh sign-in with the existing password: %d %q", resp.StatusCode, body)
	}
}

func TestExportDoesNotContainSessionCredentials(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "export@example.org", "Export Person", "export-person")

	cookie := loginCookie(t, env, "export@example.org")
	passwordHash := queryString(t, env, "SELECT password_hash FROM accounts WHERE email_key = 'export@example.org'")
	_, data, err := newManagementForTest(env).ExportAccount(t.Context(), "export@example.org")
	if err != nil {
		t.Fatal(err)
	}

	if bytes.Contains(data, []byte(passwordHash)) || bytes.Contains(data, []byte(cookie.Value)) || bytes.Contains(data, []byte(webtest.CSRFToken)) || !bytes.Contains(data, []byte("token_hash")) {
		t.Errorf("export must omit active credentials and name omissions: %s", data)
	}
}

func newManagementForTest(env *webtest.Env) *Management {
	management, _ := NewManagement(ManagementOptions{Store: env.Store, Clock: env.Clock, Logger: env.Logger, Dev: true})

	return management
}

func TestManagementRefusesPublishedDevelopmentKeyOutsideDev(t *testing.T) {
	env, _ := newEnv(t, testOptions{})
	_, err := NewManagement(ManagementOptions{
		Store:   env.Store,
		Clock:   env.Clock,
		Logger:  env.Logger,
		TOTPKey: []byte(devTOTPKey),
	})
	if err == nil || !strings.Contains(err.Error(), "ADMIN_TOTP_KEY") {
		t.Fatalf("the published development key must be refused outside --dev: %v", err)
	}
}

func TestLoginOverlappingGrantOrBlockGetsNoSession(t *testing.T) {
	env, service := newEnv(t, testOptions{dev: true})

	newAuthor(t, env, "grant-race@example.org", "Grant Race", "grant-race")

	grantRecord, found, err := service.findLogin(t.Context(), "grant-race@example.org")
	if err != nil || !found {
		t.Fatalf("read the login before grant: %v", err)
	}

	if _, _, err = service.management.GrantAdmin(t.Context(), "grant-race@example.org"); err != nil {
		t.Fatal(err)
	}

	if _, err = service.createSession(t.Context(), grantRecord.id, grantRecord.hash, grantRecord.admin); !errors.Is(err, errPasswordChanged) {
		t.Fatalf("a login that read before grant must not create an author session: %v", err)
	}

	newAuthor(t, env, "block-race@example.org", "Block Race", "block-race")

	blockRecord, found, err := service.findLogin(t.Context(), "block-race@example.org")
	if err != nil || !found {
		t.Fatalf("read the login before block: %v", err)
	}

	if _, err = service.management.BlockAccount(t.Context(), "block-race@example.org"); err != nil {
		t.Fatal(err)
	}

	if _, err = service.createSession(t.Context(), blockRecord.id, blockRecord.hash, blockRecord.admin); !errors.Is(err, errPasswordChanged) {
		t.Fatalf("a login that read before block must not create a session: %v", err)
	}

	if got := sessionCount(t, env); got != 0 {
		t.Fatalf("a stale login must leave no session, got %d", got)
	}
}

func TestDeleteByAuthorIDKeepsPublicAccountRow(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	newAuthor(t, env, "delete@example.org", "Delete Person", "delete-person")

	id := int64(count(t, env, "SELECT id FROM accounts WHERE author_id = 'delete-person'"))

	if _, err := service.management.DeleteAccount(t.Context(), "delete-person"); err != nil {
		t.Fatal(err)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM accounts WHERE id = ? AND email IS NULL AND display_name = 'Delete Person' AND author_id = 'delete-person'", id); got != 1 {
		t.Errorf("delete by author id must retain the public row: %d", got)
	}
}

func TestTOTPAccountCounterHasTenAttemptsPerDay(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	newAuthor(t, env, "rate@example.org", "Rate Person", "rate-person")

	for i := 0; i < 10; i++ {
		_, stopped, err := service.count(t.Context(), actionTOTP, "rate@example.org", "203.0.113.1")
		if err != nil || stopped != nil {
			t.Fatalf("attempt %d must pass: %v %v", i+1, stopped, err)
		}
	}

	_, stopped, err := service.count(t.Context(), actionTOTP, "rate@example.org", "203.0.113.1")
	if err != nil || stopped == nil || stopped.wait != 24*time.Hour {
		t.Fatalf("eleventh attempt must wait out the day: %v %v", stopped, err)
	}
}

func TestTOTPClientCounterMatchesLoginLimit(t *testing.T) {
	_, service := newEnv(t, testOptions{})

	for i := 0; i < 50; i++ {
		_, stopped, err := service.count(t.Context(), actionTOTP, fmt.Sprintf("account-%d@example.org", i), "203.0.113.5")
		if err != nil || stopped != nil {
			t.Fatalf("client attempt %d must pass: %v %v", i+1, stopped, err)
		}
	}

	_, stopped, err := service.count(t.Context(), actionTOTP, "another@example.org", "203.0.113.5")
	if err != nil || stopped == nil || stopped.wait != 15*time.Minute {
		t.Fatalf("client attempt 51 must wait out 15 minutes: %v %v", stopped, err)
	}
}

func TestResetTOTPEndsSessionsAndIssuesFreshCode(t *testing.T) {
	env, service, accountID, firstCode := newAdminFixture(t, "reset-totp@example.org")

	completeAdminEnrollment(t, env, "reset-totp@example.org", firstCode)

	if _, _, err := service.management.ResetTOTP(t.Context(), "reset-totp@example.org"); err != nil {
		t.Fatal(err)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM sessions WHERE account_id = ?", accountID); got != 0 {
		t.Errorf("TOTP reset must end sessions: %d", got)
	}

	var active, pending []byte
	var step sql.NullInt64

	if err := env.Store.DB().QueryRow("SELECT totp_secret, totp_pending_secret, totp_last_step FROM accounts WHERE id = ?", accountID).Scan(&active, &pending, &step); err != nil {
		t.Fatal(err)
	}

	if active != nil || pending != nil || step.Valid {
		t.Errorf("TOTP reset must clear active and pending secrets and step: %x %x %v", active, pending, step)
	}
}

func TestAdminSessionsUseTheAdminLifetime(t *testing.T) {
	env, _, _, code := newAdminFixture(t, "short-admin@example.org")
	cookie := completeAdminEnrollment(t, env, "short-admin@example.org", code)

	if cookie.Expires.Unix() != env.Clock.Now().Add(adminAbsoluteLifetime).Truncate(time.Second).Unix() {
		t.Errorf("admin cookie must use 12 hours: %v", cookie.Expires)
	}
}

func TestManagementRevokeEndsSessionsAndClearsSecret(t *testing.T) {
	env, service, accountID, code := newAdminFixture(t, "revoke@example.org")

	completeAdminEnrollment(t, env, "revoke@example.org", code)

	if _, err := service.management.RevokeAdmin(t.Context(), "revoke@example.org"); err != nil {
		t.Fatal(err)
	}

	if queryCount(t, env, "SELECT COUNT(*) FROM sessions WHERE account_id = ?", accountID) != 0 || queryCount(t, env, "SELECT COUNT(*) FROM accounts WHERE id = ? AND is_admin = 0 AND totp_secret IS NULL", accountID) != 1 {
		t.Fatal("revoking admin must end sessions and clear the authenticator")
	}
}

func TestAdminSignInLogCarriesOnlyAccountNumber(t *testing.T) {
	env, _, accountID, code := newAdminFixture(t, "signin-log@example.org")

	completeAdminEnrollment(t, env, "signin-log@example.org", code)

	logs := env.Logs.String()

	if strings.Contains(logs, "signin-log@example.org") || strings.Contains(logs, code) || !strings.Contains(logs, "admin sign-in accepted") || !strings.Contains(logs, "account="+fmt.Sprint(accountID)) {
		t.Errorf("accepted admin sign-in log must include account id only: %s", logs)
	}
}

func TestAdminWithoutCodeIsRefusedAtAdminGate(t *testing.T) {
	env, _, _, _ := newAdminFixture(t, "gate@example.org")
	cookie := adminLogin(t, env, "gate@example.org")
	resp, _ := env.Do(t, http.MethodGet, "/admin", nil, "Cookie", withCookie(cookie))

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("an admin without accepted code must get 403: %d", resp.StatusCode)
	}

	resp, _ = env.Do(t, http.MethodGet, "/admin", nil)

	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("visitor must get the sign-in page: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestTOTPSecretGroupLengthIsReadable(t *testing.T) {
	if got := groupedSecret(fixedDevTOTPSeed); strings.Contains(got, fixedDevTOTPSeed) || strings.Count(got, " ") < 5 {
		t.Fatalf("secret must appear in groups: %q", got)
	}
}

func TestPendingTOTPSecretIsEncryptedInSQLite(t *testing.T) {
	env, service, accountID, code := newAdminFixture(t, "encrypted@example.org")
	cookie := adminLogin(t, env, "encrypted@example.org")
	_, body := env.Do(t, http.MethodGet, "/totp/enroll", nil, "Cookie", withCookie(cookie))
	resp, _ := postWithCookie(t, env, "/totp/enroll", url.Values{"csrf_token": {csrfFromPage(t, body)}, "enrollment_code": {code}}, cookie)

	if resp.StatusCode != http.StatusOK {
		t.Fatal("enrollment code must begin setup")
	}

	var encrypted []byte

	if err := env.Store.DB().QueryRow("SELECT totp_pending_secret FROM accounts WHERE id = ?", accountID).Scan(&encrypted); err != nil {
		t.Fatal(err)
	}

	if bytes.Contains(encrypted, []byte("12345678901234567890")) || len(encrypted) < 48 {
		t.Fatal("SQLite must hold authenticated ciphertext, not the seed")
	}

	if _, err := service.management.pendingSecret(t.Context(), accountID); err != nil {
		t.Fatal(err)
	}
}

func TestSecretReadDoesNotHideDatabaseErrors(t *testing.T) {
	env, service, accountID, _ := newAdminFixture(t, "secret-read@example.org")

	if err := env.Store.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := service.management.pendingSecret(t.Context(), accountID); err == nil {
		t.Fatal("a database error must not look like missing enrollment data")
	}

	if _, err := service.management.activeSecret(t.Context(), accountID); err == nil {
		t.Fatal("a database error must not look like a missing active secret")
	}
}

func TestManagementLogsUnreadableActiveAndPendingSecretsByAccount(t *testing.T) {
	env, _, accountID, _ := newAdminFixture(t, "unreadable@example.org")
	invalid := bytes.Repeat([]byte("x"), 32)

	if _, err := env.Store.DB().Exec("UPDATE accounts SET totp_secret = ?, totp_pending_secret = ? WHERE id = ?", invalid, invalid, accountID); err != nil {
		t.Fatal(err)
	}

	if _, err := NewManagement(ManagementOptions{Store: env.Store, Clock: env.Clock, Logger: env.Logger, Dev: true}); err != nil {
		t.Fatal(err)
	}

	logs := env.Logs.String()

	for _, kind := range []string{"active", "pending"} {
		if !strings.Contains(logs, "stored authenticator secret cannot be opened") || !strings.Contains(logs, "account="+fmt.Sprint(accountID)) || !strings.Contains(logs, "secret="+kind) {
			t.Errorf("unreadable %s secret must be logged with account number: %s", kind, logs)
		}
	}
}

func TestExportHandlesDeletedPublicAccount(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	newAuthor(t, env, "gone@example.org", "Gone Person", "gone-person")

	if _, err := service.management.DeleteAccount(t.Context(), "gone@example.org"); err != nil {
		t.Fatal(err)
	}

	_, data, err := service.management.ExportAccount(t.Context(), "gone-person")
	if err != nil || !bytes.Contains(data, []byte("gone-person")) {
		t.Fatalf("public deleted row remains exportable by author id: %v %s", err, data)
	}
}

func TestAccountDeleteReleasesUnapprovedNamesAndKeepsApprovedNames(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	newAuthor(t, env, "plugin-owner@example.org", "Plugin Owner", "plugin-owner")
	newAuthor(t, env, "other-owner@example.org", "Other Owner", "other-owner")

	accountID := int64(queryCount(t, env, "SELECT id FROM accounts WHERE author_id = ?", "plugin-owner"))
	otherID := int64(queryCount(t, env, "SELECT id FROM accounts WHERE author_id = ?", "other-owner"))
	now := env.Clock.Now().UnixMicro()

	for _, registration := range []struct {
		owner      int64
		name       string
		approvedAt any
	}{
		{owner: accountID, name: "new-widget"},
		{owner: accountID, name: "kept-widget", approvedAt: now},
		{owner: otherID, name: "other-widget"},
	} {
		if _, err := env.Store.DB().Exec(
			`INSERT INTO plugin_registrations (account_id, name, name_fold, source_url, folder, license, created_at, updated_at, approved_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			registration.owner,
			registration.name,
			registration.name,
			"https://example.org/repository.git",
			"",
			"MIT",
			now,
			now,
			registration.approvedAt,
		); err != nil {
			t.Fatal(err)
		}
	}

	if _, before, err := service.management.ExportAccount(t.Context(), "plugin-owner"); err != nil || !bytes.Contains(before, []byte("new-widget")) ||
		bytes.Contains(before, []byte("other-widget")) {
		t.Fatalf("export shows this account's registrations only: %v %s", err, before)
	}

	if _, err := service.management.DeleteAccount(t.Context(), "plugin-owner"); err != nil {
		t.Fatal(err)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM plugin_registrations WHERE account_id = ?", otherID); got != 1 {
		t.Errorf("deleting an account leaves other accounts' registrations alone, got %d rows", got)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM plugin_registrations WHERE account_id = ? AND name = ?", accountID, "new-widget"); got != 0 {
		t.Errorf("deleting an account releases its unapproved name, got %d rows", got)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM plugin_registrations WHERE account_id = ? AND name = ?", accountID, "kept-widget"); got != 1 {
		t.Errorf("an approved name stays reserved after account deletion, got %d rows", got)
	}

	_, data, err := service.management.ExportAccount(t.Context(), "plugin-owner")
	if err != nil || !bytes.Contains(data, []byte("kept-widget")) || bytes.Contains(data, []byte("new-widget")) {
		t.Fatalf("export shows retained approved registration only: %v %s", err, data)
	}
}

func TestBlockingAccountKeepsItsPluginName(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	newAuthor(t, env, "blocked-plugin@example.org", "Blocked Plugin", "blocked-plugin")

	accountID := int64(queryCount(t, env, "SELECT id FROM accounts WHERE author_id = ?", "blocked-plugin"))

	if _, err := env.Store.DB().Exec(
		`INSERT INTO plugin_registrations (account_id, name, name_fold, source_url, folder, license, created_at, updated_at)
		VALUES (?, 'blocked-widget', 'blocked-widget', 'https://example.org/repository', '', 'MIT', ?, ?)`,
		accountID,
		env.Clock.Now().UnixMicro(),
		env.Clock.Now().UnixMicro(),
	); err != nil {
		t.Fatal(err)
	}

	if _, err := service.management.BlockAccount(t.Context(), "blocked-plugin"); err != nil {
		t.Fatal(err)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM plugin_registrations WHERE account_id = ?", accountID); got != 1 {
		t.Fatalf("blocking preserves the registration for an unblocked account, got %d rows", got)
	}
}

func TestResetDoesNotEraseAdminAuthenticator(t *testing.T) {
	env, service, accountID, code := newAdminFixture(t, "reset-password@example.org")

	completeAdminEnrollment(t, env, "reset-password@example.org", code)

	before := accountTOTPSecret(t, env, accountID)

	requestReset(t, env, "reset-password@example.org")
	waitLetters(t, service)

	resp, _ := setPassword(t, env, resetToken(t, env, 1), newPassword)

	if resp.StatusCode != http.StatusSeeOther || len(resp.Cookies()) != 0 || sessionCount(t, env) != 0 {
		t.Fatalf("password reset gives no session: %d cookies=%d sessions=%d", resp.StatusCode, len(resp.Cookies()), sessionCount(t, env))
	}

	if !bytes.Equal(before, accountTOTPSecret(t, env, accountID)) {
		t.Fatal("password reset must retain the authenticator")
	}

	resp, _ = login(t, env, "reset-password@example.org", newPassword)

	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/totp" {
		t.Fatalf("admin reset password must still require TOTP: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func accountTOTPSecret(t *testing.T, env *webtest.Env, accountID int64) []byte {
	t.Helper()

	var value []byte

	if err := env.Store.DB().QueryRow("SELECT totp_secret FROM accounts WHERE id = ?", accountID).Scan(&value); err != nil {
		t.Fatal(err)
	}

	return value
}

func queryCount(t *testing.T, env *webtest.Env, query string, args ...any) int {
	t.Helper()

	var value int

	if err := env.Store.DB().QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatal(err)
	}

	return value
}

func TestAdminResetClearsAddressCodeLimit(t *testing.T) {
	env, service := newEnv(t, testOptions{dev: true})

	newAuthor(t, env, "limit-reset@example.org", "Limit Reset", "limit-reset")

	if _, _, err := service.management.GrantAdmin(t.Context(), "limit-reset@example.org"); err != nil {
		t.Fatal(err)
	}

	_, _, err := service.count(t.Context(), actionTOTP, "limit-reset@example.org", "203.0.113.44")
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err = service.management.ResetTOTP(t.Context(), "limit-reset@example.org"); err != nil {
		t.Fatal(err)
	}

	if got := count(t, env, "SELECT COUNT(*) FROM request_limits WHERE rule = 'totp-account-day'"); got != 0 {
		t.Errorf("operator recovery clears account code lock: %d", got)
	}
}

func TestTOTPEnrollmentCodeExpiresAtFixed24Hours(t *testing.T) {
	env, service, _, code := newAdminFixture(t, "expire-code@example.org")
	var expires int64

	if err := env.Store.DB().QueryRow("SELECT admin_enrollment_expires_at FROM accounts WHERE email_key = ?", "expire-code@example.org").Scan(&expires); err != nil {
		t.Fatal(err)
	}

	if expires != toStored(env.Clock.Now().Add(enrollmentLifetime)) {
		t.Fatalf("enrollment code must expire in 24 hours: %d", expires)
	}

	env.Clock.Advance(24 * time.Hour)

	cookie := adminLogin(t, env, "expire-code@example.org")
	_, body := env.Do(t, http.MethodGet, "/totp/enroll", nil, "Cookie", withCookie(cookie))
	resp, body := postWithCookie(t, env, "/totp/enroll", url.Values{
		"csrf_token":      {csrfFromPage(t, body)},
		"enrollment_code": {code},
	}, cookie)

	if resp.StatusCode != http.StatusOK || strings.Contains(body, "otpauth://") {
		t.Fatalf("expired enrollment code cannot show a seed: %d %q", resp.StatusCode, body)
	}

	if _, _, err := service.management.ResetTOTP(t.Context(), "expire-code@example.org"); err != nil {
		t.Fatal(err)
	}
}

func TestPasswordChangeAdminNeedsCodeAgainAndKeepsSecret(t *testing.T) {
	env, _, accountID, code := newAdminFixture(t, "change-admin@example.org")
	verified := completeAdminEnrollment(t, env, "change-admin@example.org", code)
	secret := accountTOTPSecret(t, env, accountID)
	resp, accountPage := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(verified))

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("verified admin can use account page: %d", resp.StatusCode)
	}

	oldCSRF := csrfFromPage(t, accountPage)

	env.Clock.Advance(11 * time.Minute)

	resp, _ = changePassword(t, env, verified, csrfFromPage(t, accountPage), goodPassword, newPassword)
	newCookie := sessionCookieOf(resp)

	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/totp?changed=1" || newCookie == nil {
		t.Fatalf("admin password change returns to code page without admin access: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	resp, _ = env.Do(t, http.MethodGet, "/admin", nil, "Cookie", withCookie(newCookie))

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("password change must leave a half-open session: %d", resp.StatusCode)
	}

	resp, codePage := env.Do(t, http.MethodGet, "/totp?changed=1", nil, "Cookie", withCookie(newCookie))

	if resp.StatusCode != http.StatusOK || !strings.Contains(codePage, "Your password was changed.") {
		t.Fatalf("password change must explain why another code is needed: %d %q", resp.StatusCode, codePage)
	}

	if csrfFromPage(t, codePage) == oldCSRF {
		t.Fatal("password change must replace the CSRF token")
	}

	if !bytes.Equal(secret, accountTOTPSecret(t, env, accountID)) {
		t.Fatal("password change must retain the authenticator")
	}
}
