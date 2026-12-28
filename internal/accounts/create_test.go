package accounts

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/web/webtest"
)

// newLink signs the address up and returns the token of the letter that sent.
func newLink(t *testing.T, env *webtest.Env, email string) string {
	t.Helper()

	before := len(env.Letters(t))

	if resp, _ := signUp(t, env, email); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("sign-up: %d", resp.StatusCode)
	}

	return linkToken(t, env, before)
}

func TestTheLinkShowsTheAddressAndTheFieldsAndChangesNothing(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	token := newLink(t, env, "Ann.Lee@Example.org")

	for range 2 {
		resp, body := env.Do(t, http.MethodGet, "/create/"+token, nil)

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}

		for _, want := range []string{"Ann.Lee@example.org", `name="display_name"`, `name="author_id"`, `name="password"`, "<button"} {
			if !strings.Contains(body, want) {
				t.Errorf("the page behind the link must show %q: %q", want, body)
			}
		}
	}

	if accountCount(t, env) != 0 || count(t, env, "SELECT COUNT(*) FROM signup_links") != 1 || sessionCount(t, env) != 0 {
		t.Error("a GET (a mail scanner) must change nothing")
	}
}

func TestAnExpiredUsedAndUnknownLinkGiveOnePage(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	expired := newLink(t, env, "old@example.org")

	env.Clock.Advance(linkLifetime)

	used := newLink(t, env, "used@example.org")

	if resp, _ := createAccount(t, env, used, "Used Person", "used-person"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create: %d", resp.StatusCode)
	}

	var want string

	for name, token := range map[string]string{
		"expired": expired,
		"used":    used,
		"unknown": strings.Repeat("A", 43),
		"short":   "abc",
	} {
		resp, body := env.Do(t, http.MethodGet, "/create/"+token, nil)

		if resp.StatusCode != http.StatusOK || !strings.Contains(body, "invalid, expired or already used") || strings.Contains(body, "<form method=\"post\" action=\"/create") {
			t.Fatalf("%s: GET must give the page for a dead link, got %d %q", name, resp.StatusCode, body)
		}

		if want == "" {
			want = body
		}

		if strings.ReplaceAll(body, token, "") != strings.ReplaceAll(want, token, "") && name != "expired" {
			t.Errorf("%s: the page for a dead link must be the same page", name)
		}

		resp, body = createAccount(t, env, token, "Another Name", "another-id")

		if resp.StatusCode != http.StatusOK || !strings.Contains(body, "invalid, expired or already used") {
			t.Errorf("%s: POST must give the same page, got %d", name, resp.StatusCode)
		}
	}

	if accountCount(t, env) != 1 {
		t.Errorf("no dead link may create an account, have %d", accountCount(t, env))
	}
}

func TestALinkLivesExactlyTwentyFourHours(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	token := newLink(t, env, "ann@example.org")

	env.Clock.Advance(linkLifetime - time.Second)

	if _, body := env.Do(t, http.MethodGet, "/create/"+token, nil); !strings.Contains(body, "<form") {
		t.Fatal("the link must work until 24 hours have passed")
	}

	env.Clock.Advance(time.Second)

	if _, body := env.Do(t, http.MethodGet, "/create/"+token, nil); strings.Contains(body, "<form method=\"post\" action=\"/create") {
		t.Fatal("at 24 hours the page behind the link must not offer the form")
	}

	if resp, _ := createAccount(t, env, token, "Ann Lee", "ann-lee"); resp.StatusCode != http.StatusOK || accountCount(t, env) != 0 {
		t.Errorf("at 24 hours the link must be dead: %d, %d accounts", resp.StatusCode, accountCount(t, env))
	}
}

func TestCreatingTheAccountSignsThePersonInAndDeletesTheLinks(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	token := newLink(t, env, "Ann.Lee@example.org")
	other := newLink(t, env, "ann.lee@example.org")
	elsewhere := newLink(t, env, "bob@example.org")

	resp, body := env.PostForm(t, "/create/"+token, createForm("  Ann Lee ", "ann-lee", goodPassword))

	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/account" {
		t.Fatalf("want a redirect to the account page, got %d %q %q", resp.StatusCode, resp.Header.Get("Location"), body)
	}

	var cookie *http.Cookie

	for _, c := range resp.Cookies() {
		if c.Name == sessionCookieName {
			cookie = c
		}
	}

	if cookie == nil || !cookie.Secure || !cookie.HttpOnly || sessionCount(t, env) != 1 {
		t.Fatalf("the person must get a session cookie like after a login: %+v", cookie)
	}

	if queryString(t, env, "SELECT email FROM accounts") != "Ann.Lee@example.org" ||
		queryString(t, env, "SELECT display_name FROM accounts") != "Ann Lee" ||
		queryString(t, env, "SELECT author_id FROM accounts") != "ann-lee" {
		t.Error("the account holds the address of the link and the typed name and ID")
	}

	hash := queryString(t, env, "SELECT password_hash FROM accounts")

	if ok, _, err := service.passwords.verify(t.Context(), hash, goodPassword); err != nil || !ok {
		t.Errorf("the stored hash must be the typed password's: %t %v", ok, err)
	}

	if count(t, env, "SELECT COUNT(*) FROM signup_links WHERE email_key = 'ann.lee@example.org'") != 0 ||
		count(t, env, "SELECT COUNT(*) FROM signup_links") != 1 {
		t.Error("creating the account must delete every link of its address and no other")
	}

	if resp, page := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(cookie)); resp.StatusCode != http.StatusOK ||
		!strings.Contains(page, "Ann Lee") || !strings.Contains(page, `<a href="/plugins">`) {
		t.Errorf("the session must work at once, the account page links to the plugin list, and a reload repeats nothing: %d", resp.StatusCode)
	}

	if resp, _ := createAccount(t, env, other, "Ann Again", "ann-again"); resp.StatusCode != http.StatusOK || accountCount(t, env) != 1 {
		t.Errorf("the second link of the address must be dead now: %d, %d accounts", resp.StatusCode, accountCount(t, env))
	}

	if _, body := env.Do(t, http.MethodGet, "/create/"+elsewhere, nil); !strings.Contains(body, "<form") {
		t.Error("the link of another address stays")
	}

	if resp, _ := login(t, env, "ANN.lee@example.org", goodPassword); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("the person can log in with the typed password: %d", resp.StatusCode)
	}
}

func TestCreatingTheAccountEndsTheSessionTheBrowserHad(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	old := loginCookie(t, env, "ann@example.org")
	token := newLink(t, env, "bob@example.org")

	resp, _ := env.PostForm(t, "/create/"+token, createForm("Bob Lee", "bob-lee", goodPassword),
		"Cookie", withCookie(old), "X-CSRF-Token", pageToken(t, env, old))

	if resp.StatusCode != http.StatusSeeOther || sessionCount(t, env) != 1 {
		t.Fatalf("the browser's old session must end and one new one start: %d, %d rows", resp.StatusCode, sessionCount(t, env))
	}

	if resp, _ := env.Do(t, http.MethodGet, "/account", nil, "Cookie", withCookie(old)); resp.StatusCode != http.StatusSeeOther {
		t.Error("the old cookie must stop working")
	}
}

func TestANameOrIDThatIsTakenIsShownOnlyHereAndTheLinkSurvives(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	token := newLink(t, env, "bob@example.org")

	for name, tc := range map[string]struct{ display, id, message string }{
		"the same name":              {"Ann Lee", "bob-lee", "display name is already in use"},
		"a name that folds the same": {"ａnn\u3164 LEE", "bob-lee", "display name is already in use"},
		"the same ID":                {"Bob Lee", "ann-lee", "author ID is already in use"},
	} {
		resp, body := env.PostForm(t, "/create/"+token, createForm(tc.display, tc.id, goodPassword))

		if resp.StatusCode != http.StatusConflict || !strings.Contains(body, tc.message) {
			t.Errorf("%s: want 409 and the message, got %d", name, resp.StatusCode)
		}

		if !strings.Contains(body, `value="`+strings.TrimSpace(tc.display)+`"`) && !strings.Contains(body, "ａnn") {
			t.Errorf("%s: the name must stay in the form", name)
		}

		if !strings.Contains(body, `value="`+tc.id+`"`) {
			t.Errorf("%s: the ID must stay in the form", name)
		}

		if strings.Contains(body, goodPassword) {
			t.Errorf("%s: the password must never come back", name)
		}
	}

	if accountCount(t, env) != 1 || count(t, env, "SELECT COUNT(*) FROM signup_links") != 1 {
		t.Error("a refused form creates nothing and uses nothing up")
	}

	if resp, _ := createAccount(t, env, token, "Bob Lee", "bob-lee"); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("after a refusal the same link still works: %d", resp.StatusCode)
	}
}

func TestInvalidInputKeepsTheFormAndTheLink(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	token := newLink(t, env, "ann@example.org")

	for name, form := range map[string]url.Values{
		"no name":        createForm("", "ann-lee", goodPassword),
		"blank name":     createForm("\u3164", "ann-lee", goodPassword),
		"bad ID":         createForm("Ann Lee", "Ann Lee", goodPassword),
		"empty ID":       createForm("Ann Lee", "", goodPassword),
		"short password": createForm("Ann Lee", "ann-lee", "short"),
	} {
		resp, body := env.PostForm(t, "/create/"+token, form)

		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "<form") || strings.Contains(body, "short</") {
			t.Errorf("%s: want 400 with the form again, got %d", name, resp.StatusCode)
		}

		if !strings.Contains(body, "ann@example.org") {
			t.Errorf("%s: the page must still name the address", name)
		}
	}

	if accountCount(t, env) != 0 {
		t.Error("invalid input creates nothing")
	}

	if resp, _ := createAccount(t, env, token, "Ann Lee", "ann-lee"); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("the link survives invalid input: %d", resp.StatusCode)
	}
}

func TestAStrangerCannotPutAPasswordOnSomebodyElsesAddress(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	// The stranger types the victim's address. The letter, and so the link, goes to the victim.
	signUp(t, env, "victim@example.org")

	if count(t, env, "SELECT COUNT(*) FROM accounts") != 0 {
		t.Fatal("nothing the stranger typed may become an account or hold a password")
	}

	// The stranger has no token. Guessing one gives nothing.
	if resp, _ := createAccount(t, env, strings.Repeat("B", 43), "Stranger", "stranger"); resp.StatusCode != http.StatusOK || accountCount(t, env) != 0 {
		t.Fatalf("a guessed link must give the dead page and nothing else: %d", resp.StatusCode)
	}

	letters := env.Letters(t)

	if len(letters) != 1 || letters[0].To != "victim@example.org" {
		t.Fatalf("the only letter goes to the victim: %+v", letters)
	}

	// The victim signs up on their own and opens their own link: their password is the only one that exists.
	victims := newLink(t, env, "victim@example.org")

	if resp, _ := env.PostForm(t, "/create/"+victims, createForm("Victim", "victim", "the victim's own password")); resp.StatusCode != http.StatusSeeOther {
		t.Fatal("the victim creates the account")
	}

	if resp, _ := login(t, env, "victim@example.org", "the victim's own password"); resp.StatusCode != http.StatusSeeOther {
		t.Error("the victim signs in with their own password")
	}

	if resp, _ := login(t, env, "victim@example.org", goodPassword); resp.StatusCode == http.StatusSeeOther {
		t.Error("no other password opens the account")
	}
}

func TestTwoPostsOfOneLinkAtOnceGiveOneAccount(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	token := newLink(t, env, "ann@example.org")

	statuses := postAtOnce(env, 10, func(i int) (string, url.Values) {
		return token, createForm("Ann "+string(rune('A'+i)), "ann-"+string(rune('a'+i)), goodPassword)
	})

	if statuses[http.StatusSeeOther] != 1 || statuses[http.StatusOK] != 9 || accountCount(t, env) != 1 || count(t, env, "SELECT COUNT(*) FROM signup_links") != 0 {
		t.Errorf("ten posts of one link must give one account, got %v and %d accounts", statuses, accountCount(t, env))
	}
}

func TestTwoLinksOfOneAddressGiveOneAccount(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	first := newLink(t, env, "ann@example.org")
	second := newLink(t, env, "ann@example.org")
	tokens := []string{first, second, first, second, first, second}

	statuses := postAtOnce(env, len(tokens), func(i int) (string, url.Values) {
		return tokens[i], createForm("Ann "+string(rune('A'+i)), "ann-"+string(rune('a'+i)), goodPassword)
	})

	if statuses[http.StatusSeeOther] != 1 || statuses[http.StatusOK] != len(tokens)-1 || accountCount(t, env) != 1 {
		t.Errorf("two links of one address must give one account, got %v and %d accounts", statuses, accountCount(t, env))
	}
}

// postAtOnce sends n posts at the same time and counts the statuses.
func postAtOnce(env *webtest.Env, n int, form func(i int) (string, url.Values)) map[int]int {
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		statuses = map[int]int{}
	)

	start := make(chan struct{})

	for i := range n {
		wg.Add(1)

		go func() {
			defer wg.Done()

			token, values := form(i)

			<-start

			resp, err := env.Client.PostForm(env.URL+"/create/"+token, values)
			if err != nil {
				return
			}

			_ = resp.Body.Close()

			mu.Lock()

			statuses[resp.StatusCode]++

			mu.Unlock()
		}()
	}

	close(start)
	wg.Wait()

	return statuses
}

func TestALinkOfAnAddressThatGotAnAccountIsDead(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	token := newLink(t, env, "ann@example.org")

	// The address gets an account by another way in the meantime (a second link used).
	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	if _, body := env.Do(t, http.MethodGet, "/create/"+token, nil); strings.Contains(body, "<form method=\"post\" action=\"/create") {
		t.Error("the GET must show the page for a dead link")
	}

	if resp, body := createAccount(t, env, token, "Ann Two", "ann-two"); resp.StatusCode != http.StatusOK || !strings.Contains(body, "invalid, expired or already used") ||
		accountCount(t, env) != 1 {
		t.Errorf("the POST must give the dead page and create nothing: %d", resp.StatusCode)
	}
}

func TestWhenSignupIsClosedTheLinksAlreadySentAreClosedToo(t *testing.T) {
	env, _ := newEnv(t, testOptions{signupClosed: true})

	token := "abcdefghijklmnopqrstuvwxyzabcdefghijklmnopq"

	if err := exec(t, env, "INSERT INTO signup_links (token_hash, email, email_key, expires_at) VALUES (?, 'ann@example.org', 'ann@example.org', ?)",
		hashToken(token), toStored(env.Clock.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}

	resp, body := env.Do(t, http.MethodGet, "/create/"+token, nil)

	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "not open") || strings.Contains(body, "<form") {
		t.Errorf("GET: the closed page, no form: %d %q", resp.StatusCode, body)
	}

	resp, body = createAccount(t, env, token, "Ann Lee", "ann-lee")

	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "not open") || accountCount(t, env) != 0 || sessionCount(t, env) != 0 {
		t.Errorf("POST: refused, nothing created: %d %q", resp.StatusCode, body)
	}
}

func TestTheLinkIsCheckedBeforeThePasswordIsHashed(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	live := newLink(t, env, "ann@example.org")

	for range cap(service.passwords.slots) {
		service.passwords.slots <- struct{}{}
	}

	if resp, body := createAccount(t, env, strings.Repeat("C", 43), "Ann Lee", "ann-lee"); resp.StatusCode != http.StatusOK || !strings.Contains(body, "invalid, expired or already used") {
		t.Errorf("a dead link must give its page without waiting for a hash slot: %d", resp.StatusCode)
	}

	resp, body := createAccount(t, env, live, "Ann Lee", "ann-lee")

	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" || !strings.Contains(body, `value="ann-lee"`) ||
		strings.Contains(body, goodPassword) {
		t.Errorf("with no free slot a live link answers 503 and keeps the form: %d", resp.StatusCode)
	}

	for range cap(service.passwords.slots) {
		<-service.passwords.slots
	}

	if resp, _ := createAccount(t, env, live, "Ann Lee", "ann-lee"); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("the link survives a busy answer: %d", resp.StatusCode)
	}
}

func TestSignedInFormsOfThePageBehindTheLinkCarryTheSessionToken(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "ann@example.org", "Ann Lee", "ann-lee")

	cookie := loginCookie(t, env, "ann@example.org")
	token := newLink(t, env, "bob@example.org")

	_, page := env.Do(t, http.MethodGet, "/create/"+token, nil, "Cookie", withCookie(cookie))

	if !strings.Contains(page, `name="csrf_token" value="`+pageToken(t, env, cookie)+`"`) {
		t.Error("a signed-in person's form must carry their token, or the post is refused")
	}

	resp, _ := env.PostForm(t, "/create/"+token, createForm("Bob Lee", "bob-lee", goodPassword), "Cookie", withCookie(cookie))

	if resp.StatusCode != http.StatusForbidden || accountCount(t, env) != 1 {
		t.Errorf("a post without the token of a signed-in session is refused: %d", resp.StatusCode)
	}
}

func TestAnotherSitesFormCannotCreateAnAccount(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	token := newLink(t, env, "ann@example.org")

	resp, _ := env.PostForm(t, "/create/"+token, createForm("Ann Lee", "ann-lee", goodPassword), "Sec-Fetch-Site", "cross-site")

	if resp.StatusCode != http.StatusForbidden || accountCount(t, env) != 0 {
		t.Errorf("a cross-site post must be refused: %d", resp.StatusCode)
	}
}

func TestTheTransactionChecksTheLinkAndTheAddressAgain(t *testing.T) {
	env, service := newEnv(t, testOptions{})

	hash, err := service.passwords.hash(t.Context(), goodPassword)
	if err != nil {
		t.Fatal(err)
	}

	form := createData{DisplayName: "Ann Lee", AuthorID: "ann-lee", Email: "ann@example.org"}
	used := newLink(t, env, "ann@example.org")
	expired := newLink(t, env, "old@example.org")

	env.Clock.Advance(linkLifetime)

	// The page was checked a moment before; by now the link has expired.
	if _, err = service.createAccount(t.Context(), expired, form, hash); !errors.Is(err, errLinkDead) {
		t.Errorf("an expired link: the transaction must answer that the link is dead, got %v", err)
	}

	fresh := newLink(t, env, "ann@example.org")

	if _, err = service.createAccount(t.Context(), fresh, form, hash); err != nil {
		t.Fatal(err)
	}

	// The link just used, and the row a sign-up for the now known address made: neither may create a second account.
	signUp(t, env, "ann@example.org")

	if err = exec(t, env, "UPDATE signup_links SET token_hash = ?", hashToken("a-token-the-test-knows-0123456789abcdef")); err != nil {
		t.Fatal(err)
	}

	for name, token := range map[string]string{
		"the link just used":                     fresh,
		"the older link of the address":          used,
		"the row a known address's sign-up made": "a-token-the-test-knows-0123456789abcdef",
	} {
		other := createData{DisplayName: "Ann Two", AuthorID: "ann-two", Email: "ann@example.org"}

		if _, err = service.createAccount(t.Context(), token, other, hash); !errors.Is(err, errLinkDead) {
			t.Errorf("%s: the transaction must answer that the link is dead, got %v", name, err)
		}
	}

	if accountCount(t, env) != 1 {
		t.Errorf("one account only, have %d", accountCount(t, env))
	}
}
