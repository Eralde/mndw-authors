package plugins

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/web"
	"github.com/eralde/mndw-authors/internal/web/webtest"
	"github.com/eralde/mndw/daemon/contracts-go/repository"
)

func newPluginEnv(t *testing.T, reserved ...string) (*webtest.Env, *Service, *int64) {
	t.Helper()

	currentAccountID := int64(1)
	env := webtest.New(t, webtest.WithResolver(func(*webtest.Env) web.AccountResolver {
		return func(http.ResponseWriter, *http.Request) (web.Account, bool, error) {
			return web.Account{ID: currentAccountID, AuthorID: fmt.Sprintf("author-%d", currentAccountID), CSRFToken: webtest.CSRFToken}, true, nil
		}
	}))

	seedPluginAccount(t, env, 1)

	service, err := New(Options{
		Store:               env.Store,
		Clock:               env.Clock,
		Logger:              env.Logger,
		ReservedPluginNames: reserved,
	})
	if err != nil {
		t.Fatal(err)
	}

	service.Register(env.Web)

	return env, service, &currentAccountID
}

func seedPluginAccount(t *testing.T, env *webtest.Env, id int64) {
	t.Helper()

	if _, err := env.Store.DB().Exec(
		`INSERT INTO accounts (id, email, email_key, display_name, display_name_key, author_id, password_hash, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id,
		fmt.Sprintf("author%d@example.org", id),
		fmt.Sprintf("author%d@example.org", id),
		fmt.Sprintf("Author %d", id),
		fmt.Sprintf("author-%d", id),
		fmt.Sprintf("author-%d", id),
		"hash",
		env.Clock.Now().UnixMicro(),
	); err != nil {
		t.Fatal(err)
	}
}

func registrationValues(name, source, folder, license string) url.Values {
	return url.Values{
		"csrf_token": {webtest.CSRFToken},
		"name":       {name},
		"source_url": {source},
		"folder":     {folder},
		"license":    {license},
	}
}

func createPlugin(t *testing.T, service *Service, accountID int64, name string) (int64, error) {
	t.Helper()

	return service.create(t.Context(), accountID, name, "https://source.example.org/repo.git", "", "MIT")
}

func rowCount(t *testing.T, env *webtest.Env, query string, args ...any) int {
	t.Helper()

	var count int

	if err := env.Store.DB().QueryRow(query, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}

	return count
}

func TestValidateNameUsesManifestRuleAndServiceLength(t *testing.T) {
	cases := []struct {
		name  string
		value string
		valid bool
	}{
		{name: "lowercase letters", value: "sample-widget", valid: true},
		{name: "digits after first character", value: "plugin-2", valid: true},
		{name: "maximum length", value: strings.Repeat("a", 64), valid: true},
		{name: "empty", value: "", valid: false},
		{name: "uppercase", value: "Sample-widget", valid: false},
		{name: "leading hyphen", value: "-sample", valid: false},
		{name: "underscore", value: "sample_widget", valid: false},
		{name: "over maximum length", value: strings.Repeat("a", 65), valid: false},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			err := validateName(test.value)
			if (err == nil) != test.valid {
				t.Fatalf("validateName(%q) error = %v, valid %t", test.value, err, test.valid)
			}
		})
	}
}

func TestFoldNameLookalikeRules(t *testing.T) {
	cases := []struct {
		a, b string
		same bool
	}{
		{a: "dozer", b: "d0zer", same: true},
		{a: "lumen", b: "1umen", same: true},
		{a: "lumen", b: "iumen", same: true},
		{a: "maven", b: "ravven", same: false},
		{a: "maven", b: "rnaven", same: true},
		{a: "wave", b: "vvave", same: true},
		{a: "clock", b: "CLOCK", same: true},
		{a: "double-name", b: "double---name", same: true},
		{a: "filebrowser", b: "file-browser", same: true},
		{a: "sample-widget", b: "sample-widget-", same: true},
		{a: "vw", b: "vvv", same: true},
		{a: "mw", b: "rnvv", same: true},
		{a: "lumen", b: "lumens", same: false},
		{a: "plugin-a", b: "plugin-b", same: false},
	}

	for _, test := range cases {
		t.Run(test.a+" "+test.b, func(t *testing.T) {
			if got := foldName(test.a) == foldName(test.b); got != test.same {
				t.Fatalf("foldName(%q) = %q, foldName(%q) = %q; same = %t, want %t", test.a, foldName(test.a), test.b, foldName(test.b), got, test.same)
			}
		})
	}
}

func TestRegistrationRefusesTakenReservedBuiltinAndLookalikeNames(t *testing.T) {
	env, service, _ := newPluginEnv(t, "private-name")

	if _, err := createPlugin(t, service, 1, "taken-name"); err != nil {
		t.Fatal(err)
	}

	builtin := repository.BuiltinPluginNames()[0]
	cases := []struct {
		name string
		try  string
		want error
	}{
		{name: "taken", try: "taken-name", want: ErrNameTaken},
		{name: "look-alike of a held name", try: "taken---name", want: ErrNameLookalike},
		{name: "reserved", try: "private-name", want: ErrNameReserved},
		{name: "built-in", try: builtin, want: ErrNameBuiltin},
		{name: "look-alike of a reserved name", try: "private-name-", want: ErrNameLookalike},
		{name: "built-in look-alike", try: "cl1ents-widget", want: ErrNameLookalike},
		{name: "reserved start", try: "mndw-tools", want: ErrNameReserved},
		{name: "reserved start, several hyphens", try: "mndw---tools", want: ErrNameReserved},
		{name: "reserved start alone", try: "mndw-", want: ErrNameReserved},
		{name: "the start's name itself", try: "mndw", want: ErrNameReserved},
		{name: "reserved start, look-alike letters", try: "rnndw-tools", want: ErrNameReserved},
		{name: "reserved start, vv for w", try: "mndvv-tools", want: ErrNameReserved},
		{name: "start of another word", try: "mndwx", want: nil},
		{name: "start inside the name", try: "my-mndw-tools", want: nil},
		{name: "start without a hyphen", try: "mndwtools", want: nil},
		{name: "built-in with a hyphen at the end", try: builtin + "-", want: ErrNameLookalike},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := createPlugin(t, service, 1, test.try)
			if !errors.Is(err, test.want) {
				t.Fatalf("registration error = %v, want %v", err, test.want)
			}

		})
	}

	allowed := 1

	for _, test := range cases {
		if test.want == nil {
			allowed++
		}
	}

	if count := rowCount(t, env, "SELECT COUNT(*) FROM plugin_registrations"); count != allowed {
		t.Fatalf("refused names must not create registrations, got %d, want %d", count, allowed)
	}
}

func TestNormalizeSourceAddress(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  string
	}{
		{name: "normal", value: "https://example.org/owner/repository", want: "https://example.org/owner/repository"},
		{name: "capital host and scheme", value: "HTTPS://Example.ORG/Owner/Repository", want: "https://example.org/Owner/Repository"},
		{name: "git suffix", value: "https://example.org/owner/repository.git", want: "https://example.org/owner/repository"},
		{name: "git suffix and slash", value: "https://example.org/owner/repository.git/", want: "https://example.org/owner/repository"},
		{name: "trailing slashes", value: "https://example.org/owner/repository//", want: "https://example.org/owner/repository"},
		{name: "trailing dot of the host", value: "https://example.org./owner", want: "https://example.org/owner"},
		{name: "host only", value: "https://example.org/", want: "https://example.org"},
		{name: "git folder after the repository", value: "https://example.org/repo/.git", want: "https://example.org/repo"},
		{name: "two dots inside a name", value: "https://example.org/a..b", want: "https://example.org/a..b"},
		{name: "dot dot segment", value: "https://github.com/trusted/repo/../../evil/repo"},
		{name: "encoded dot dot segment", value: "https://github.com/trusted/repo/%2e%2e/%2E%2e/evil/repo"},
		{name: "dot segment", value: "https://github.com/trusted/./repo"},
		{name: "git suffix twice", value: "https://example.org/a.git.git"},
		{name: "underscore in the host", value: "https://a_b.example.org/repo"},
		{name: "http", value: "http://example.org/repository"},
		{name: "no scheme", value: "example.org/repository"},
		{name: "user info", value: "https://person@example.org/repository"},
		{name: "password in user info", value: "https://person:secret@example.org/repository"},
		{name: "host that looks like user info", value: "https://example.org@evil.example.com/repository"},
		{name: "query", value: "https://example.org/repository?branch=main"},
		{name: "empty query", value: "https://example.org/repository?"},
		{name: "fragment", value: "https://example.org/repository#main"},
		{name: "empty fragment", value: "https://example.org/repository#"},
		{name: "default port", value: "https://example.org:443/repository"},
		{name: "other port", value: "https://example.org:8443/repository"},
		{name: "empty port", value: "https://example.org:/repository"},
		{name: "IPv4", value: "https://192.0.2.1/repository"},
		{name: "IPv4 with trailing dot", value: "https://192.0.2.1./repository"},
		{name: "IPv6", value: "https://[2001:db8::1]/repository"},
		{name: "short IPv4", value: "https://127.1/repository"},
		{name: "decimal IPv4", value: "https://2130706433/repository"},
		{name: "hex IPv4", value: "https://0x7f000001/repository"},
		{name: "octal IPv4", value: "https://0177.0.0.1/repository"},
		{name: "localhost", value: "https://localhost/repository"},
		{name: "localhost with trailing dot", value: "https://LOCALHOST./repository"},
		{name: "subdomain of localhost", value: "https://git.localhost/repository"},
		{name: "single label", value: "https://git/repository"},
		{name: "non-ASCII host", value: "https://exämple.org/repository"},
		{name: "space in the path", value: "https://example.org/my repository"},
		{name: "line feed", value: "https://example.org/repository\n"},
		{name: "backslash in the host", value: "https://example.org\\@evil.example.com/repository"},
		{name: "backslash in the path", value: "https://example.org/owner\\repository"},
		{name: "non-ASCII path", value: "https://example.org/репозиторий"},
		{name: "too long", value: "https://example.org/" + strings.Repeat("a", 2048)},
		{name: "longest", value: "https://example.org/" + strings.Repeat("a", 2048-len("https://example.org/")), want: "https://example.org/" + strings.Repeat("a", 2048-len("https://example.org/"))},
		{name: "empty address", value: ""},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got, err := normalizeSourceURL(test.value)

			if test.want == "" {
				if !errors.Is(err, ErrSourceInvalid) {
					t.Fatalf("normalizeSourceURL(%q) = %q, %v; want ErrSourceInvalid", test.value, got, err)
				}

				return
			}

			if err != nil || got != test.want {
				t.Fatalf("normalizeSourceURL(%q) = %q, %v; want %q", test.value, got, err, test.want)
			}

			if again, err := normalizeSourceURL(got); err != nil || again != got {
				t.Fatalf("a normalized address normalizes to itself: %q gives %q, %v", got, again, err)
			}
		})
	}
}

func TestValidateFolderAndLicense(t *testing.T) {
	folderCases := []struct {
		name  string
		value string
		valid bool
	}{
		{name: "empty source root", value: "", valid: true},
		{name: "relative folder", value: "plugins/widget", valid: true},
		{name: "dot path remains relative", value: "./plugins", valid: true},
		{name: "double slash remains relative", value: "plugins//widget", valid: true},
		{name: "Cyrillic letters", value: "плагины/часы", valid: true},
		{name: "space inside", value: "my plugins/clock", valid: true},
		{name: "right-to-left override", value: "\u202egnp", valid: false},
		{name: "zero-width space", value: "a\u200bb", valid: false},
		{name: "line separator", value: "a\u2028b", valid: false},
		{name: "no-break space", value: "a\u00a0b", valid: false},
		{name: "only spaces", value: " ", valid: false},
		{name: "leading space", value: " plugins", valid: false},
		{name: "trailing space", value: "plugins ", valid: false},
		{name: "leading slash", value: "/plugins", valid: false},
		{name: "parent path", value: "plugins/../outside", valid: false},
		{name: "parent segment", value: "..", valid: false},
		{name: "backslash", value: "plugins\\widget", valid: false},
		{name: "line feed", value: "plugins\nwidget", valid: false},
		{name: "delete control", value: "plugins\u007fwidget", valid: false},
		{name: "too long", value: strings.Repeat("a", 1025), valid: false},
	}

	for _, test := range folderCases {
		t.Run("folder "+test.name, func(t *testing.T) {
			err := validateFolder(test.value)
			if (err == nil) != test.valid {
				t.Fatalf("validateFolder(%q) error = %v, valid %t", test.value, err, test.valid)
			}
		})
	}

	licenseCases := []struct {
		name  string
		valid bool
	}{
		{name: "MIT", valid: true},
		{name: "Apache-2.0", valid: true},
		{name: "BSD-2-Clause", valid: true},
		{name: "BSD-3-Clause", valid: true},
		{name: "GPL-2.0-only", valid: true},
		{name: "GPL-3.0-only", valid: true},
		{name: "LGPL-3.0-only", valid: true},
		{name: "MPL-2.0", valid: true},
		{name: "ISC", valid: true},
		{name: "0BSD", valid: true},
		{name: "Unlicense", valid: true},
		{name: "CC0-1.0", valid: false},
		{name: "", valid: false},
	}

	for _, test := range licenseCases {
		t.Run("license "+test.name, func(t *testing.T) {
			err := validateLicense(test.name)
			if (err == nil) != test.valid {
				t.Fatalf("validateLicense(%q) error = %v, valid %t", test.name, err, test.valid)
			}
		})
	}
}

const thirtyDays = 30 * 24 * time.Hour

func TestRegistrationHoldEndsAfterThirtyDays(t *testing.T) {
	cases := []struct {
		name string
		// observe is what happens at the end of the hold before another account tries the name.
		observe func(t *testing.T, service *Service, id int64)
	}{
		{name: "by a write alone", observe: func(*testing.T, *Service, int64) {}},
		{name: "after reading the page and the list", observe: func(t *testing.T, service *Service, id int64) {
			if _, err := service.get(t.Context(), 1, id); !errors.Is(err, ErrNotFound) {
				t.Fatalf("reading at the end of the hold finds nothing, got %v", err)
			}

			if plugins, err := service.list(t.Context(), 1); err != nil || len(plugins) != 0 {
				t.Fatalf("the list at the end of the hold is empty, got %v %v", plugins, err)
			}
		}},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			env, service, _ := newPluginEnv(t)

			seedPluginAccount(t, env, 2)

			id, err := createPlugin(t, service, 1, "thirty-day-name")
			if err != nil {
				t.Fatal(err)
			}

			plugin, err := service.get(t.Context(), 1, id)
			if err != nil {
				t.Fatal(err)
			}

			if want := env.Clock.Now().Add(thirtyDays); !plugin.HoldExpiresAt.Equal(want) {
				t.Fatalf("hold expiry = %s, want %s", plugin.HoldExpiresAt, want)
			}

			env.Clock.Advance(thirtyDays - time.Second)

			if _, err = createPlugin(t, service, 2, "thirty-day-name"); !errors.Is(err, ErrNameTaken) {
				t.Fatalf("name is still held a second before the end, got %v", err)
			}

			if _, err = service.get(t.Context(), 1, id); err != nil {
				t.Fatalf("the registration is still there a second before the end: %v", err)
			}

			env.Clock.Advance(time.Second)
			test.observe(t, service, id)

			if _, err = createPlugin(t, service, 2, "thirty-day-name"); err != nil {
				t.Fatalf("name is free at 30 days: %v", err)
			}
		})
	}
}

func TestReadingAndChangingIgnoreExpiredRowsAndDeleteNothing(t *testing.T) {
	env, service, _ := newPluginEnv(t)
	id, err := createPlugin(t, service, 1, "late-plugin")
	if err != nil {
		t.Fatal(err)
	}

	// The clock is 40 days ahead for a while and then right again: nothing may be lost.
	env.Clock.Advance(40 * 24 * time.Hour)

	if resp, _ := env.Do(t, http.MethodGet, fmt.Sprintf("/plugins/%d", id), nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("an expired registration is not found: %d", resp.StatusCode)
	}

	if _, list := env.Do(t, http.MethodGet, "/plugins", nil); strings.Contains(list, "late-plugin") {
		t.Fatalf("the list hides an expired registration: %q", list)
	}

	if err = service.update(t.Context(), 1, id, "https://other.example.org/repo", "", "MIT"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an expired registration cannot be changed: %v", err)
	}

	if err = service.release(t.Context(), 1, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an expired registration cannot be given back: %v", err)
	}

	if err = service.MarkApproved(t.Context(), id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an expired registration cannot be approved: %v", err)
	}

	if rowCount(t, env, "SELECT COUNT(*) FROM plugin_registrations") != 1 {
		t.Fatal("only a registration removes expired rows, reading and changing must not")
	}

	env.Clock.Advance(-40 * 24 * time.Hour)

	if _, err = service.get(t.Context(), 1, id); err != nil {
		t.Fatalf("the registration is back when the clock is right again: %v", err)
	}
}

func TestConcurrentFoldedNameRegistrationsUseDatabaseUniqueness(t *testing.T) {
	cases := []struct {
		name         string
		first        string
		second       string
		wantConflict error
	}{
		{name: "same name", first: "parallel-exact", second: "parallel-exact", wantConflict: ErrNameTaken},
		{name: "look-alike", first: "parallel-name", second: "parallel---name", wantConflict: ErrNameLookalike},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			env, service, _ := newPluginEnv(t)

			seedPluginAccount(t, env, 2)

			results := make(chan error, 2)
			var wait sync.WaitGroup

			for _, item := range []struct {
				account int64
				name    string
			}{{account: 1, name: test.first}, {account: 2, name: test.second}} {
				item := item

				wait.Add(1)

				go func() {
					defer wait.Done()

					_, err := createPlugin(t, service, item.account, item.name)
					results <- err
				}()
			}

			wait.Wait()
			close(results)

			created := 0
			conflicts := 0

			for err := range results {
				if err == nil {
					created++
				} else if errors.Is(err, test.wantConflict) {
					conflicts++
				} else {
					t.Errorf("unexpected registration result: %v", err)
				}
			}

			if created != 1 || conflicts != 1 || rowCount(t, env, "SELECT COUNT(*) FROM plugin_registrations") != 1 {
				t.Fatalf("one database insert must win, got created=%d conflicts=%d", created, conflicts)
			}
		})
	}
}

func TestWrongAccountGetsSameAnswerAsAMissingRegistration(t *testing.T) {
	env, service, currentAccountID := newPluginEnv(t)

	seedPluginAccount(t, env, 2)

	id, err := createPlugin(t, service, 1, "private-plugin")
	if err != nil {
		t.Fatal(err)
	}

	*currentAccountID = 2

	routes := []struct {
		name   string
		method string
		path   string
		body   url.Values
	}{
		{name: "page", method: http.MethodGet, path: "/plugins/%d"},
		{
			name:   "change",
			method: http.MethodPost,
			path:   "/plugins/%d",
			body:   registrationValues("", "https://other.example.org/source", "", "MIT"),
		},
		{name: "give back", method: http.MethodPost, path: "/plugins/%d/release", body: registrationValues("", "", "", "")},
	}

	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			do := func(target int64) (int, string) {
				var resp *http.Response
				var body string

				if route.method == http.MethodGet {
					resp, body = env.Do(t, route.method, fmt.Sprintf(route.path, target), nil)
				} else {
					resp, body = env.PostForm(t, fmt.Sprintf(route.path, target), route.body)
				}

				return resp.StatusCode, body
			}

			otherStatus, otherBody := do(id)
			missingStatus, missingBody := do(999999)

			if otherStatus != http.StatusNotFound || missingStatus != http.StatusNotFound || otherBody != missingBody {
				t.Fatalf("another owner's registration and a missing one answer alike: %d/%d %q/%q", otherStatus, missingStatus, otherBody, missingBody)
			}
		})
	}

	if _, list := env.Do(t, http.MethodGet, "/plugins", nil); strings.Contains(list, "private-plugin") {
		t.Fatalf("the list shows only the account's own registrations: %q", list)
	}

	if err = service.update(t.Context(), 2, id, "https://other.example.org/source", "", "MIT"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another account cannot change the registration: %v", err)
	}

	if err = service.release(t.Context(), 2, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another account cannot give the name back: %v", err)
	}

	plugin, err := service.get(t.Context(), 1, id)
	if err != nil || plugin.SourceURL != "https://source.example.org/repo" {
		t.Fatalf("another account must not change or remove the registration: %+v %v", plugin, err)
	}
}

func TestRegistrationLimitIsShownOnThePage(t *testing.T) {
	env, service, currentAccountID := newPluginEnv(t)

	seedPluginAccount(t, env, 2)

	for i := 0; i < 10; i++ {
		resp, body := env.PostForm(
			t,
			"/plugins",
			registrationValues(fmt.Sprintf("plugin-%d", i), "https://source.example.org/repo", "", "MIT"),
		)

		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("registration %d failed: %d %q", i, resp.StatusCode, body)
		}
	}

	resp, body := env.PostForm(t, "/plugins", registrationValues("plugin-over-limit", "https://source.example.org/repo", "", "MIT"))

	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(body, "already hold 10 names") || !strings.Contains(body, `value="plugin-over-limit"`) {
		t.Fatalf("the page must explain the per-account limit and keep what was typed: %d %q", resp.StatusCode, body)
	}

	*currentAccountID = 2
	resp, body = env.PostForm(t, "/plugins", registrationValues("other-account-plugin", "https://source.example.org/repo", "", "MIT"))

	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("the limit is per account: %d %q", resp.StatusCode, body)
	}

	*currentAccountID = 1

	for _, id := range []int64{1, 2, 3} {
		if err := service.MarkApproved(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}

	env.Clock.Advance(thirtyDays)

	for i := 0; i < 7; i++ {
		resp, body = env.PostForm(t, "/plugins", registrationValues(fmt.Sprintf("later-%d", i), "https://source.example.org/repo", "", "MIT"))

		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("names released after 30 days no longer count, later registration %d: %d %q", i, resp.StatusCode, body)
		}
	}

	resp, _ = env.PostForm(t, "/plugins", registrationValues("later-over", "https://source.example.org/repo", "", "MIT"))

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("approved names still count: %d", resp.StatusCode)
	}
}

func TestPluginPagesKeepTypedValuesEscapeTextAndUseCheckedLinks(t *testing.T) {
	env, _, _ := newPluginEnv(t)
	resp, body := env.Do(t, http.MethodGet, "/plugins/new", nil)

	if resp.StatusCode != http.StatusOK || strings.Contains(body, "<script") || !strings.Contains(body, `name="csrf_token"`) ||
		!strings.Contains(body, `<label for="plugin-name">`) || !strings.Contains(body, `id="plugin-name"`) ||
		!strings.Contains(body, `autocapitalize="none"`) || !strings.Contains(body, `pattern="[a-z0-9][a-z0-9\-]*"`) ||
		!strings.Contains(body, `name="viewport"`) || strings.Contains(body, `tabindex=`) {
		t.Fatalf("new plugin page must be script-free and carry CSRF: %d %q", resp.StatusCode, body)
	}

	badSource := "https://author-secret.example.org/repository?token=private-value"
	resp, body = env.PostForm(t, "/plugins", registrationValues("safe-plugin", badSource, "folder/<b>source</b>", "MIT"))

	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, `value="`+badSource+`"`) || !strings.Contains(body, `id="plugin-source-error"`) {
		t.Fatalf("field error must retain typed values and be attached to its input: %d %q", resp.StatusCode, body)
	}

	if strings.Contains(body, "<b>source</b>") || strings.Contains(env.Logs.String(), "author-secret") || strings.Contains(env.Logs.String(), "private-value") {
		t.Fatalf("author text must be escaped and kept out of logs: body=%q logs=%q", body, env.Logs.String())
	}

	resp, body = env.PostForm(t, "/plugins", registrationValues(" safe-plugin ", " https://Example.org/repository.git/ ", "folder/<b>source</b>", "MIT"))

	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("a valid registration must save: %d %q", resp.StatusCode, body)
	}

	resp, body = env.Do(t, http.MethodGet, resp.Header.Get("Location"), nil)

	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `<dd>https://example.org/repository `) || strings.Contains(body, "Example.org") ||
		!strings.Contains(body, `<dd>safe-plugin</dd>`) || !strings.Contains(body, "Anyone can then register this name.") ||
		!strings.Contains(body, `rel="noopener noreferrer nofollow"`) || !strings.Contains(body, "folder/&lt;b&gt;source&lt;/b&gt;") ||
		strings.Contains(body, "<b>source</b>") {
		t.Fatalf("plugin details must show text safely and link only the checked https address: %d %q", resp.StatusCode, body)
	}

	if strings.Count(body, `name="csrf_token"`) != 2 || !strings.Contains(body, "yours until "+env.Clock.Now().Add(thirtyDays).UTC().Format("2006-01-02 15:04 UTC")) {
		t.Fatalf("both forms of the page carry CSRF and the page says when the hold ends: %q", body)
	}

	_, list := env.Do(t, http.MethodGet, "/plugins", nil)

	if !strings.Contains(list, "yours until "+env.Clock.Now().Add(thirtyDays).UTC().Format("2006-01-02 15:04 UTC")) {
		t.Fatalf("the list says when each hold ends: %q", list)
	}
}

func TestFieldErrorsStayAtTheirFieldAndKeepTypedValues(t *testing.T) {
	env, service, _ := newPluginEnv(t, "private-name")

	if _, err := createPlugin(t, service, 1, "taken-name"); err != nil {
		t.Fatal(err)
	}

	id, err := createPlugin(t, service, 1, "edited-name")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		path   string
		values url.Values
		fields []string
	}{
		{name: "new, bad name", path: "/plugins", fields: []string{"name"}, values: registrationValues("Bad_Name", "https://typed.example.org/repo", "typed/folder", "MIT")},
		{name: "new, taken name", path: "/plugins", fields: []string{"name"}, values: registrationValues("taken-name", "https://typed.example.org/repo", "typed/folder", "MIT")},
		{name: "new, look-alike name", path: "/plugins", fields: []string{"name"}, values: registrationValues("taken---name", "https://typed.example.org/repo", "typed/folder", "MIT")},
		{name: "new, reserved name", path: "/plugins", fields: []string{"name"}, values: registrationValues("private-name", "https://typed.example.org/repo", "typed/folder", "MIT")},
		{name: "new, bad address", path: "/plugins", fields: []string{"source"}, values: registrationValues("new-name", "http://typed.example.org/repo", "typed/folder", "MIT")},
		{name: "new, bad folder", path: "/plugins", fields: []string{"folder"}, values: registrationValues("new-name", "https://typed.example.org/repo", "../typed", "MIT")},
		{name: "new, bad license", path: "/plugins", fields: []string{"license"}, values: registrationValues("new-name", "https://typed.example.org/repo", "typed/folder", "WTFPL")},
		{name: "change, bad address", path: fmt.Sprintf("/plugins/%d", id), fields: []string{"source"}, values: registrationValues("", "http://typed.example.org/repo", "typed/folder", "MIT")},
		{name: "change, bad folder", path: fmt.Sprintf("/plugins/%d", id), fields: []string{"folder"}, values: registrationValues("", "https://typed.example.org/repo", "/typed", "MIT")},
		{name: "change, bad license", path: fmt.Sprintf("/plugins/%d", id), fields: []string{"license"}, values: registrationValues("", "https://typed.example.org/repo", "typed/folder", "WTFPL")},
		{
			name:   "new, every field wrong at once",
			path:   "/plugins",
			fields: []string{"name", "source", "folder", "license"},
			values: registrationValues("Bad_Name", "http://typed.example.org/repo", "../typed", "WTFPL"),
		},
		{
			name:   "change, every field wrong at once",
			path:   fmt.Sprintf("/plugins/%d", id),
			fields: []string{"source", "folder", "license"},
			values: registrationValues("", "http://typed.example.org/repo", "../typed", "WTFPL"),
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			resp, body := env.PostForm(t, test.path, test.values)

			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("a refused form answers 400, got %d", resp.StatusCode)
			}

			for _, field := range []string{"name", "source", "folder", "license"} {
				hasError := strings.Contains(body, `id="plugin-`+field+`-error"`) &&
					strings.Contains(body, `aria-describedby="plugin-`+field+`-help plugin-`+field+`-error"`)

				if hasError != slices.Contains(test.fields, field) {
					t.Fatalf("the error of the %s field is shown = %t, want %t: %q", field, hasError, !hasError, body)
				}
			}

			typed := []string{
				`value="` + test.values.Get("source_url") + `"`,
				`value="` + test.values.Get("folder") + `"`,
			}

			if test.values.Get("license") == "MIT" {
				typed = append(typed, `<option value="MIT" selected>`)
			}

			if strings.HasPrefix(test.name, "new") {
				typed = append(typed, `value="`+test.values.Get("name")+`"`)
			}

			for _, want := range typed {
				if !strings.Contains(body, want) {
					t.Fatalf("the typed value %s must stay in the form: %q", want, body)
				}
			}
		})
	}
}

func TestStoredAddressThatFailsTheCheckIsNotALink(t *testing.T) {
	env, service, _ := newPluginEnv(t)
	id, err := createPlugin(t, service, 1, "old-row")
	if err != nil {
		t.Fatal(err)
	}

	if _, err = env.Store.DB().Exec("UPDATE plugin_registrations SET source_url = ? WHERE id = ?", "javascript:alert(1)", id); err != nil {
		t.Fatal(err)
	}

	_, body := env.Do(t, http.MethodGet, fmt.Sprintf("/plugins/%d", id), nil)

	if strings.Contains(body, `href="javascript`) || strings.Contains(body, "noopener") || !strings.Contains(body, "javascript:alert(1)") {
		t.Fatalf("an address that fails the check is shown as text only: %q", body)
	}
}

func TestPluginPagesRequireASignedInAccount(t *testing.T) {
	env := webtest.New(t)
	service, err := New(Options{Store: env.Store, Clock: env.Clock, Logger: env.Logger})
	if err != nil {
		t.Fatal(err)
	}

	service.Register(env.Web)

	resp, _ := env.Do(t, http.MethodGet, "/plugins", nil)

	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("plugin pages require a signed-in account: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestPluginCanChangeSourceDetailsAndGiveNameBack(t *testing.T) {
	env, service, _ := newPluginEnv(t)
	id, err := createPlugin(t, service, 1, "change-plugin")
	if err != nil {
		t.Fatal(err)
	}

	resp, body := env.PostForm(
		t,
		fmt.Sprintf("/plugins/%d", id),
		registrationValues("change-plugin", "https://New.example.org/source.git", "packages/plugin", "Apache-2.0"),
	)

	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("source details update failed: %d %q", resp.StatusCode, body)
	}

	plugin, err := service.get(t.Context(), 1, id)
	if err != nil || plugin.SourceURL != "https://new.example.org/source" || plugin.Folder != "packages/plugin" || plugin.License != "Apache-2.0" {
		t.Fatalf("updated source details were not stored as entered: %+v %v", plugin, err)
	}

	resp, body = env.PostForm(t, fmt.Sprintf("/plugins/%d/release", id), url.Values{"csrf_token": {webtest.CSRFToken}})

	if resp.StatusCode != http.StatusSeeOther || rowCount(t, env, "SELECT COUNT(*) FROM plugin_registrations WHERE id = ?", id) != 0 {
		t.Fatalf("giving a name back removes the registration: %d %q", resp.StatusCode, body)
	}
}

func TestApprovedNameCannotBeGivenBack(t *testing.T) {
	env, service, _ := newPluginEnv(t)
	id, err := createPlugin(t, service, 1, "published-plugin")
	if err != nil {
		t.Fatal(err)
	}

	// The clock went back a second since the registration: the approval time must still not be before it.
	env.Clock.Advance(-time.Second)

	if err = service.MarkApproved(t.Context(), id); err != nil {
		t.Fatal(err)
	}

	resp, body := env.PostForm(t, fmt.Sprintf("/plugins/%d/release", id), url.Values{"csrf_token": {webtest.CSRFToken}})

	if resp.StatusCode != http.StatusConflict || !strings.Contains(body, "cannot give up the name") ||
		rowCount(t, env, "SELECT COUNT(*) FROM plugin_registrations WHERE id = ?", id) != 1 {
		t.Fatalf("a name with an approved version stays: %d %q", resp.StatusCode, body)
	}

	_, page := env.Do(t, http.MethodGet, fmt.Sprintf("/plugins/%d", id), nil)

	if strings.Contains(page, "/release") || strings.Count(page, `name="csrf_token"`) != 1 {
		t.Fatalf("the page must not offer to give back an approved name: %q", page)
	}

	env.Clock.Advance(2 * nameHoldLifetime)

	if _, err = service.get(t.Context(), 1, id); err != nil {
		t.Fatalf("an approved name does not expire: %v", err)
	}
}

func TestRegistrationErrorsDoNotLogTypedInput(t *testing.T) {
	env, _, _ := newPluginEnv(t)
	secret := "hidden-source-value"

	if _, err := env.Store.DB().Exec("DROP TABLE plugin_registrations"); err != nil {
		t.Fatal(err)
	}

	resp, _ := env.PostForm(t, "/plugins", registrationValues("another-name", "https://source.example.org/repo", "folder/"+secret, "MIT"))

	if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(env.Logs.String(), "save plugin registration") ||
		strings.Contains(env.Logs.String(), secret) || strings.Contains(env.Logs.String(), "another-name") {
		t.Fatalf("a failure must be logged without typed values: %d %s", resp.StatusCode, env.Logs.String())
	}
}

func TestRegistrationNeedsAConfirmedUnblockedAccount(t *testing.T) {
	env, service, _ := newPluginEnv(t)

	if _, err := env.Store.DB().Exec(
		"UPDATE accounts SET email = NULL, email_key = NULL, password_hash = NULL WHERE id = ?",
		1,
	); err != nil {
		t.Fatal(err)
	}

	if _, err := createPlugin(t, service, 1, "unconfirmed-name"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unconfirmed account cannot register: %v", err)
	}

	if _, err := env.Store.DB().Exec(
		"UPDATE accounts SET email = ?, email_key = ?, password_hash = ? WHERE id = ?",
		"author1@example.org",
		"author1@example.org",
		"hash",
		1,
	); err != nil {
		t.Fatal(err)
	}

	if _, err := env.Store.DB().Exec("UPDATE accounts SET is_blocked = 1 WHERE id = ?", 1); err != nil {
		t.Fatal(err)
	}

	if _, err := createPlugin(t, service, 1, "blocked-name"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a blocked account cannot register: %v", err)
	}

	if _, err := env.Store.DB().Exec(
		`INSERT INTO plugin_registrations (account_id, name, name_fold, source_url, folder, license, created_at, updated_at)
		VALUES (1, 'held-name', 'held-name', 'https://source.example.org/repo', '', 'MIT', ?, ?)`,
		env.Clock.Now().UnixMicro(),
		env.Clock.Now().UnixMicro(),
	); err != nil {
		t.Fatal(err)
	}

	if err := service.update(t.Context(), 1, 1, "https://other.example.org/repo", "", "MIT"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a blocked account cannot change a registration: %v", err)
	}

	if err := service.release(t.Context(), 1, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a blocked account cannot give a name back: %v", err)
	}

	resp, _ := env.PostForm(t, "/plugins", registrationValues("blocked-name", "https://source.example.org/repo", "", "MIT"))

	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("the page answers a blocked account with not found: %d", resp.StatusCode)
	}
}
