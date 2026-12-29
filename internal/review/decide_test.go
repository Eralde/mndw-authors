package review

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/web"
	"github.com/eralde/mndw-authors/internal/web/webtest"
)

// version is a version that waits for review, with its author, registration and what a page of it carries.
type version struct {
	id, job, registration int64
	commit, archives      string
}

// waitingVersion makes the author (account 2, with an address), the registration and a version of "ping" that waits.
func (e *env) waitingVersion(t *testing.T, lang string) version {
	t.Helper()

	e.account(t, 1, "Admin")
	e.exec(t, "UPDATE accounts SET is_admin = 1, email = 'admin@example.org', email_key = 'admin@example.org', password_hash = 'x' WHERE id = 1")
	e.account(t, 2, "Alice")
	e.exec(t, "UPDATE accounts SET email = 'alice@example.org', email_key = 'alice@example.org', password_hash = 'x' WHERE id = 2")

	e.exec(
		t,
		`INSERT INTO plugin_registrations (account_id, name, name_fold, source_url, folder, license, created_at, updated_at)
		VALUES (2, 'ping', 'ping', ?, '', 'MIT', ?, ?)`,
		sourceURL,
		e.Clock.Now().UnixMicro(),
		e.Clock.Now().UnixMicro(),
	)

	v := version{registration: 1, job: e.job(t, jobSpec{Entry: entry(plainManifest), Log: "ok\n", Archives: map[string]string{"": "zip"}})}
	v.id = e.submission(t, subSpec{Job: v.job, Registration: v.registration, Lang: lang})

	// What the page carries in its forms; a test reads the page itself where it checks that.
	v.commit = commit

	var err error

	if v.archives, err = archivesHash(context.Background(), e.Store.DB(), v.job); err != nil {
		t.Fatal(err)
	}

	return v
}

// press sends a decision the way the page's form does; what is not in extra is what the page showed.
func (e *env) press(t *testing.T, v version, what string, extra url.Values) (*http.Response, string) {
	t.Helper()

	form := url.Values{"csrf_token": {webtest.CSRFToken}, "commit": {v.commit}, "archives": {v.archives}}

	for name, values := range extra {
		form[name] = values
	}

	return e.PostForm(t, fmt.Sprintf("/admin/submissions/%d/%s", v.id, what), form)
}

type stored struct {
	Outcome, CheckState, Reason string
	By                          *int64
	Closed                      *int64
}

func (e *env) stored(t *testing.T, id int64) stored {
	t.Helper()

	var s stored

	err := e.Store.DB().QueryRow(
		"SELECT COALESCE(outcome, ''), check_state, decision_reason, decided_by, closed_at FROM plugin_submissions WHERE id = ?",
		id,
	).Scan(&s.Outcome, &s.CheckState, &s.Reason, &s.By, &s.Closed)
	if err != nil {
		t.Fatal(err)
	}

	return s
}

func (e *env) count(t *testing.T, query string) int {
	t.Helper()

	var n int

	if err := e.Store.DB().QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}

	return n
}

func (e *env) mustStillWait(t *testing.T, v version) {
	t.Helper()

	if got := e.stored(t, v.id); got.Outcome != "" || got.CheckState != "waiting-review" || got.By != nil || got.Reason != "" || got.Closed != nil {
		t.Fatalf("nothing should be decided: %+v", got)
	}

	if letters := e.Letters(t); len(letters) != 0 {
		t.Fatalf("no decision, no letter: %+v", letters)
	}
}

func TestTheButtonsAreOnThePageAndTheApprovalAsksOnAPageOfItsOwn(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))
	v := e.waitingVersion(t, "en")

	// A page of the version has the two ways to decide; Approve only leads to the question, it decides nothing.
	_, page := e.get(t, fmt.Sprintf("/admin/submissions/%d", v.id))

	mustContain(t, page,
		`method="get" action="/admin/submissions/1/approve"`, "Approve",
		`method="post" action="/admin/submissions/1/reject"`, `<textarea id="reason" name="reason"`, "Reject",
		`name="csrf_token" value="`+webtest.CSRFToken+`"`)

	resp, ask := e.get(t, fmt.Sprintf("/admin/submissions/%d/approve", v.id))

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the question: %d", resp.StatusCode)
	}

	mustContain(t, ask, "Approve this version?", "ping", "1.0.0", "Alice (author-2)", commit, "No red marks.",
		"Highlighted lines in the table: 0.", `method="post" action="/admin/submissions/1/approve"`, `name="commit" value="`+commit+`"`,
		`name="archives" value="`+v.archives+`"`)
	mustNotContain(t, ask, `name="reason"`)
	e.mustStillWait(t, v)
}

func TestTheQuestionRepeatsTheRedMarksAndTheHighlightedLines(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))
	v := e.waitingVersion(t, "en")

	approved := e.approve(t, "ping", "0.9.0", 0)

	e.exec(t, "UPDATE plugin_submissions SET source_url = 'https://github.com/other/ping' WHERE job_id = ?", approved)
	e.exec(t, "UPDATE build_jobs SET previous_job_id = ? WHERE id = ?", approved, v.job)

	_, ask := e.get(t, fmt.Sprintf("/admin/submissions/%d/approve", v.id))

	mustContain(t, ask, "The repository address differs from the approved version.", "https://github.com/other/ping")
	mustNotContain(t, ask, "No red marks.")

	wide := e.job(t, jobSpec{Entry: entry(wideManifest), Previous: approved})
	other := e.submission(t, subSpec{Version: "1.1.0", Job: wide})

	_, ask = e.get(t, fmt.Sprintf("/admin/submissions/%d/approve", other))

	mustContain(t, ask, "Highlighted lines in the table: 4.")
}

func TestApprovingDecidesOnceAndWritesWhoWhenAndTheLetter(t *testing.T) {
	for name, age := range map[string]time.Duration{
		"a name held for a day":   24 * time.Hour,
		"a name held for 40 days": 40 * 24 * time.Hour,
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, webtest.WithAccount(admin))
			v := e.waitingVersion(t, "ru")

			e.exec(t, "UPDATE plugin_registrations SET created_at = ?", e.Clock.Now().Add(-age).UnixMicro())

			resp, _ := e.press(t, v, "approve", nil)

			if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != fmt.Sprintf("/admin/submissions/%d", v.id) {
				t.Fatalf("approve: %d %s", resp.StatusCode, resp.Header.Get("Location"))
			}

			got := e.stored(t, v.id)

			if got.Outcome != "approved" || got.CheckState != "approved" || got.By == nil || *got.By != 1 || got.Reason != "" ||
				got.Closed == nil || *got.Closed != e.Clock.Now().UnixMicro() {
				t.Fatalf("what was written: %+v", got)
			}

			// The name is the author's for good, even when its 30 days had passed while the version waited.
			if held := e.count(t, "SELECT COUNT(*) FROM plugin_registrations WHERE id = 1 AND approved_at IS NOT NULL"); held != 1 {
				t.Fatal("the name of an approved plugin is not marked approved")
			}

			letters := e.Letters(t)

			if len(letters) != 1 || letters[0].To != "alice@example.org" || !strings.Contains(letters[0].Subject, "одобрена") ||
				!strings.HasPrefix(letters[0].Text, "Версия 1.0.0 вашего плагина ping одобрена.") ||
				!strings.Contains(letters[0].Text, "https://authors.example.org/plugins/1/submissions/1") {
				t.Fatalf("the letter: %+v", letters)
			}

			_, page := e.get(t, fmt.Sprintf("/admin/submissions/%d", v.id))

			mustContain(t, page, "Approved by Admin (author-1), 2027-01-02 03:04 UTC.")
			mustNotContain(t, page, `name="reason"`)
		})
	}
}

func TestRejectingNeedsAReasonOfOneToTwoThousandCharacters(t *testing.T) {
	long := strings.Repeat("я", 2000)

	for _, row := range []struct {
		name, reason string
		refused      string
	}{
		{"nothing", "", "Write the reason"},
		{"only spaces", " \n\t  ", "Write the reason"},
		{"one character too many", long + "я", "Write the reason"},
		{"the right-to-left mark", "bad \u202e text", "cannot be seen"},
		{"a control character", "bad \x07 text", "cannot be seen"},
		{"invalid UTF-8", "bad \xff text", "cannot be seen"},
		{"the longest reason", long, ""},
		{"the shortest reason", "x", ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			e := newEnv(t, webtest.WithAccount(admin))
			v := e.waitingVersion(t, "en")

			resp, page := e.press(t, v, "reject", url.Values{"reason": {row.reason}})

			if row.refused == "" {
				if resp.StatusCode != http.StatusSeeOther || e.stored(t, v.id).Outcome != "rejected" {
					t.Fatalf("a reason of %d characters: %d", len(row.reason), resp.StatusCode)
				}

				return
			}

			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("a refused reason: %d", resp.StatusCode)
			}

			mustContain(t, page, row.refused, "Nothing was decided")
			e.mustStillWait(t, v)
		})
	}
}

func TestARejectionKeepsTheReasonAsPlainTextAndSendsItInTheLetter(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))
	v := e.waitingVersion(t, "ru")
	reason := "Route <b>health</b> is open & the license is wrong.\r\nSecond line.  "

	resp, _ := e.press(t, v, "reject", url.Values{"reason": {"  " + reason}})

	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("reject: %d", resp.StatusCode)
	}

	want := "Route <b>health</b> is open & the license is wrong.\nSecond line."
	got := e.stored(t, v.id)

	if got.Outcome != "rejected" || got.CheckState != "rejected" || got.Reason != want || got.By == nil || *got.By != 1 {
		t.Fatalf("what was written: %+v", got)
	}

	letters := e.Letters(t)

	if len(letters) != 1 || !strings.Contains(letters[0].Subject, "отклонена") || !strings.Contains(letters[0].Text, "Причина:\n> "+strings.ReplaceAll(want, "\n", "\n> ")+"\n") ||
		!strings.Contains(letters[0].Text, "v1.0.0") {
		t.Fatalf("the letter: %+v", letters)
	}

	_, page := e.get(t, fmt.Sprintf("/admin/submissions/%d", v.id))

	mustContain(t, page, "Rejected by Admin (author-1)", "Route &lt;b&gt;health&lt;/b&gt; is open &amp; the license is wrong.")
	mustNotContain(t, page, "<b>health</b>")
}

func TestAnApprovalDoesNotTakeAReason(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))
	v := e.waitingVersion(t, "en")

	e.press(t, v, "approve", url.Values{"reason": {"typed by hand"}})

	if got := e.stored(t, v.id); got.Outcome != "approved" || got.Reason != "" {
		t.Fatalf("an approval has no reason: %+v", got)
	}
}

func TestNothingIsDecidedWhenTheCommitOrTheArchivesAreNotTheOnesTheAdministratorSaw(t *testing.T) {
	for _, row := range []struct {
		name   string
		change func(t *testing.T, e *env, v *version)
	}{
		{"the commit is missing from the form", func(_ *testing.T, _ *env, v *version) { v.commit = "" }},
		{"the archives' hash is missing from the form", func(_ *testing.T, _ *env, v *version) { v.archives = "" }},
		{"the build now has another commit", func(t *testing.T, e *env, v *version) {
			e.exec(t, "UPDATE build_jobs SET commit_sha = ? WHERE id = ?", strings.Repeat("a", 40), v.job)
		}},
		{"an archive was replaced", func(t *testing.T, e *env, v *version) {
			e.exec(t, "UPDATE build_archives SET sha256 = ? WHERE job_id = ?", strings.Repeat("b", 64), v.job)
		}},
		{"an archive was added", func(t *testing.T, e *env, v *version) {
			e.exec(t, "INSERT INTO build_archives (job_id, target, size, sha256) VALUES (?, 'mipsel', 1, ?)", v.job, strings.Repeat("c", 64))
		}},
	} {
		for _, what := range []string{"approve", "reject"} {
			t.Run(row.name+" ("+what+")", func(t *testing.T) {
				e := newEnv(t, webtest.WithAccount(admin))
				v := e.waitingVersion(t, "en")

				row.change(t, e, &v)

				resp, page := e.press(t, v, what, url.Values{"reason": {"typed reason"}})

				if resp.StatusCode != http.StatusConflict {
					t.Fatalf("%d", resp.StatusCode)
				}

				mustContain(t, page, "The commit or the archives changed after you opened the page", "Nothing was decided")

				if what == "reject" {
					mustContain(t, page, "typed reason</textarea>")
				}

				e.mustStillWait(t, v)
			})
		}
	}
}

func TestOnlyOneOfSeveralDecisionsWinsAndTheOthersSeeWhatHappened(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))
	v := e.waitingVersion(t, "en")
	start := make(chan struct{})
	codes := make([]int, 8)

	var done sync.WaitGroup

	for i := range codes {
		done.Add(1)

		go func() {
			defer done.Done()

			<-start

			what, extra := "approve", url.Values(nil)

			if i%2 == 1 {
				what, extra = "reject", url.Values{"reason": {"no"}}
			}

			resp, _ := e.press(t, v, what, extra)
			codes[i] = resp.StatusCode
		}()
	}

	close(start)
	done.Wait()

	wins, late := 0, 0

	for _, code := range codes {
		switch code {
		case http.StatusSeeOther:
			wins++
		case http.StatusConflict:
			late++
		}
	}

	if wins != 1 || late != len(codes)-1 {
		t.Fatalf("one decision wins and the others are late: %v", codes)
	}

	if letters := e.Letters(t); len(letters) != 1 {
		t.Fatalf("one decision, one letter: %d", len(letters))
	}

	// The one who came too late is told what became of the version.
	resp, page := e.press(t, v, "approve", nil)

	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("a second press: %d", resp.StatusCode)
	}

	mustContain(t, page, "Your press changed nothing: this version is already decided or canceled", "Admin (author-1), 2027-01-02 03:04 UTC.")
}

func TestADecisionAfterTheAuthorCanceledIsLateAndSaysSo(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))
	v := e.waitingVersion(t, "en")

	e.exec(t, "UPDATE plugin_submissions SET outcome = 'canceled', closed_at = ? WHERE id = ?", e.Clock.Now().UnixMicro(), v.id)

	resp, page := e.press(t, v, "approve", nil)

	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("approve after a cancel: %d", resp.StatusCode)
	}

	mustContain(t, page, "Your press changed nothing", "The author canceled this version")

	if got := e.stored(t, v.id); got.Outcome != "canceled" || got.By != nil {
		t.Fatalf("a cancel stays a cancel: %+v", got)
	}

	if held := e.count(t, "SELECT COUNT(*) FROM plugin_registrations WHERE approved_at IS NOT NULL"); held != 0 || len(e.Letters(t)) != 0 {
		t.Fatalf("a late approval keeps no name and sends no letter: %d, %d", held, len(e.Letters(t)))
	}
}

func TestAnAdministratorWhoseRightsEndedCannotDecide(t *testing.T) {
	for name, change := range map[string]string{
		"not an administrator any more": "UPDATE accounts SET is_admin = 0 WHERE id = 1",
		"blocked":                       "UPDATE accounts SET is_blocked = 1 WHERE id = 1",
		"deleted":                       "UPDATE accounts SET email = NULL, email_key = NULL, password_hash = NULL WHERE id = 1",
	} {
		for _, what := range []string{"approve", "reject"} {
			t.Run(name+" ("+what+")", func(t *testing.T) {
				e := newEnv(t, webtest.WithAccount(admin))
				v := e.waitingVersion(t, "en")

				// The page was read while the rights were there; they end before the press.
				e.exec(t, change)

				resp, _ := e.press(t, v, what, url.Values{"reason": {"no"}})

				if resp.StatusCode != http.StatusForbidden {
					t.Fatalf("%d", resp.StatusCode)
				}

				e.mustStillWait(t, v)
			})
		}
	}
}

func TestOnlyAVerifiedAdministratorWithTheSessionTokenCanPress(t *testing.T) {
	user := web.Account{ID: 1, Admin: false, DisplayName: "User"}
	unverified := web.Account{ID: 1, Admin: true, AdminVerified: false, DisplayName: "Admin"}

	for name, account := range map[string]web.Account{"a user": user, "an administrator without the code": unverified} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, webtest.WithAccount(account))
			v := e.waitingVersion(t, "en")

			for _, what := range []string{"approve", "reject"} {
				if resp, _ := e.press(t, v, what, url.Values{"reason": {"no"}}); resp.StatusCode != http.StatusForbidden {
					t.Fatalf("%s: %d", what, resp.StatusCode)
				}
			}

			e.mustStillWait(t, v)
		})
	}

	t.Run("no session token", func(t *testing.T) {
		e := newEnv(t, webtest.WithAccount(admin))
		v := e.waitingVersion(t, "en")

		resp, _ := e.PostForm(t, fmt.Sprintf("/admin/submissions/%d/approve", v.id), url.Values{"commit": {v.commit}, "archives": {v.archives}})

		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("a press without the token: %d", resp.StatusCode)
		}

		e.mustStillWait(t, v)
	})

	t.Run("only the form's methods", func(t *testing.T) {
		e := newEnv(t, webtest.WithAccount(admin))
		v := e.waitingVersion(t, "en")

		for _, path := range []string{"reject"} {
			if resp, _ := e.get(t, fmt.Sprintf("/admin/submissions/%d/%s", v.id, path)); resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusMethodNotAllowed {
				t.Fatalf("a GET of %s: %d", path, resp.StatusCode)
			}
		}

		if resp, _ := e.Do(t, http.MethodPut, fmt.Sprintf("/admin/submissions/%d/approve", v.id), nil, "X-CSRF-Token", webtest.CSRFToken); resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("a PUT: %d", resp.StatusCode)
		}

		e.mustStillWait(t, v)
	})
}

func TestEveryDecisionIsLoggedWithoutItsReason(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))
	v := e.waitingVersion(t, "en")

	e.press(t, v, "reject", url.Values{"reason": {"a private reason"}})

	logged := e.Logs.String()

	if !strings.Contains(logged, "review: a version was decided") || !strings.Contains(logged, "submission=1") ||
		!strings.Contains(logged, "admin=1") || !strings.Contains(logged, "decision=rejected") {
		t.Fatalf("the log line: %s", logged)
	}

	if strings.Contains(logged, "a private reason") {
		t.Fatalf("the reason is in the log: %s", logged)
	}
}

func TestAWithdrawnVersionIsNotCalledApprovedAndNeverNewer(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	first := e.approve(t, "ping", "1.0.0", 0)
	second := e.approve(t, "ping", "2.0.0", first)

	e.exec(t, "UPDATE plugin_submissions SET check_state = 'yanked' WHERE job_id = ?", second)

	// Built against the withdrawn version: the newest approved one (1.0.0) is older than it, so nothing is "newer".
	id := e.submission(t, subSpec{Version: "3.0.0", Job: e.job(t, jobSpec{Entry: entry(plainManifest), Previous: second})})
	_, page := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

	mustContain(t, page, "The version these code changes were made against is no longer approved.", "Compared with:", "<code>2.0.0</code>", "<dd>2.0.0</dd>")
	mustNotContain(t, page, "A newer version was approved", "Compared with the approved version")
}

// brokenVersion is a waiting version of which one thing makes the page show a red box that is not a difference.
func (e *env) brokenVersion(t *testing.T, how string) version {
	t.Helper()

	v := e.waitingVersion(t, "en")

	switch how {
	case "manifest":
		if err := os.WriteFile(filepath.Join(e.dir, fmt.Sprint(v.job), "entry.json"), []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
	case "compared":
		approved := e.job(t, jobSpec{Entry: "{broken"})

		e.submission(t, subSpec{Version: "0.9.0", CheckState: "approved", Outcome: "approved", Job: approved})
		e.exec(t, "UPDATE build_jobs SET previous_job_id = ? WHERE id = ?", approved, v.job)
	case "cut":
		route := strings.Repeat("a", maxValue+100)
		manifest := strings.Replace(wideManifest, `"path":"health"`, `"path":"`+route+`"`, 1)

		if err := os.WriteFile(filepath.Join(e.dir, fmt.Sprint(v.job), "entry.json"), []byte(entry(manifest)), 0o600); err != nil {
			t.Fatal(err)
		}
	case "blocked":
		e.exec(t, "UPDATE accounts SET is_blocked = 1 WHERE id = 2")
	}

	return v
}

func TestTheQuestionShowsEveryRedBoxTheVersionPageShows(t *testing.T) {
	for how, box := range map[string]string{
		"manifest": "The manifest of this version could not be read",
		"compared": "The manifest of the approved version this is compared with could not be read",
		"cut":      "Some values in the table are cut",
		"blocked":  "The author&#39;s account is blocked",
	} {
		t.Run(how, func(t *testing.T) {
			e := newEnv(t, webtest.WithAccount(admin))
			v := e.brokenVersion(t, how)

			for name, path := range map[string]string{"the version page": "", "the question": "/approve"} {
				_, page := e.get(t, fmt.Sprintf("/admin/submissions/%d%s", v.id, path))

				if !strings.Contains(page, box) {
					t.Errorf("%s lacks %q", name, box)
				}

				if strings.Contains(page, "No red marks.") {
					t.Errorf("%s says there are no red marks next to %q", name, box)
				}
			}
		})
	}
}

func TestAVersionWhoseManifestCannotBeReadIsNotApprovedButCanBeRejected(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))
	v := e.brokenVersion(t, "manifest")

	// No way to approve is offered, on either page.
	_, page := e.get(t, fmt.Sprintf("/admin/submissions/%d", v.id))

	mustNotContain(t, page, `method="get" action="/admin/submissions/1/approve"`, "What the plugin asks for")
	mustContain(t, page, `action="/admin/submissions/1/reject"`)

	_, ask := e.get(t, fmt.Sprintf("/admin/submissions/%d/approve", v.id))

	mustContain(t, ask, "cannot be approved")
	mustNotContain(t, ask, `<form`)

	// A press made by hand is refused too, and tells why.
	resp, page := e.press(t, v, "approve", nil)

	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("an approval of an unreadable manifest: %d", resp.StatusCode)
	}

	mustContain(t, page, "Nothing was decided. This version cannot be approved")
	e.mustStillWait(t, v)

	if resp, _ = e.press(t, v, "reject", url.Values{"reason": {"the manifest is unreadable"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("a rejection stays possible: %d", resp.StatusCode)
	}
}

func TestAVersionOfABlockedAuthorIsMarkedAndNotApprovedButCanBeRejected(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))
	v := e.brokenVersion(t, "blocked")

	_, queue := e.get(t, "/admin/submissions")

	mustContain(t, queue, "blocked")

	_, page := e.get(t, fmt.Sprintf("/admin/submissions/%d", v.id))

	mustContain(t, page, "The author&#39;s account is blocked")
	mustNotContain(t, page, `method="get" action="/admin/submissions/1/approve"`)

	resp, page := e.press(t, v, "approve", nil)

	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("an approval for a blocked author: %d", resp.StatusCode)
	}

	mustContain(t, page, "Nothing was decided. This version cannot be approved")
	e.mustStillWait(t, v)

	if held := e.count(t, "SELECT COUNT(*) FROM plugin_registrations WHERE approved_at IS NOT NULL"); held != 0 {
		t.Fatal("a refused approval kept the name")
	}

	if resp, _ = e.press(t, v, "reject", url.Values{"reason": {"the account is blocked"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("a rejection stays possible: %d", resp.StatusCode)
	}
}

func TestTheQuestionIsForVerifiedAdministratorsOnly(t *testing.T) {
	user := web.Account{ID: 1, Admin: false, DisplayName: "User"}
	unverified := web.Account{ID: 1, Admin: true, AdminVerified: false, DisplayName: "Admin"}

	for name, account := range map[string]web.Account{"a user": user, "an administrator without the code": unverified} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, webtest.WithAccount(account))
			v := e.waitingVersion(t, "en")

			resp, page := e.get(t, fmt.Sprintf("/admin/submissions/%d/approve", v.id))

			if resp.StatusCode != http.StatusForbidden || strings.Contains(page, v.archives) {
				t.Fatalf("the question: %d", resp.StatusCode)
			}
		})
	}
}

func TestBothFormsCarryTheCommitAndTheHashTheDecisionNeeds(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))
	v := e.waitingVersion(t, "en")

	_, page := e.get(t, fmt.Sprintf("/admin/submissions/%d", v.id))

	form := page[strings.Index(page, `action="/admin/submissions/1/reject"`):]
	form = form[:strings.Index(form, "</form>")]

	mustContain(t, form, `name="commit" value="`+v.commit+`"`, `name="archives" value="`+v.archives+`"`)

	// Taken from the page as a browser would send it, the rejection goes through.
	fields := url.Values{"csrf_token": {webtest.CSRFToken}, "reason": {"no"}}

	for _, name := range []string{"commit", "archives"} {
		start := strings.Index(form, `name="`+name+`" value="`) + len(`name="`+name+`" value="`)

		fields.Set(name, form[start:start+strings.Index(form[start:], `"`)])
	}

	if resp, _ := e.PostForm(t, "/admin/submissions/1/reject", fields); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("the form of the page: %d", resp.StatusCode)
	}
}

func TestARejectionDoesNotMakeTheNameTheAuthorsForGood(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))
	v := e.waitingVersion(t, "en")

	e.press(t, v, "reject", url.Values{"reason": {"no"}})

	if held := e.count(t, "SELECT COUNT(*) FROM plugin_registrations WHERE approved_at IS NOT NULL"); held != 0 {
		t.Fatal("a rejected version made its name permanent")
	}
}

func TestADecidedVersionHasNoQuestion(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))
	v := e.waitingVersion(t, "en")

	e.press(t, v, "approve", nil)

	resp, _ := e.get(t, fmt.Sprintf("/admin/submissions/%d/approve", v.id))

	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin/submissions/1" {
		t.Fatalf("the question of a decided version: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestADecisionKeepsTheHashOfTheArchivesItWasMadeFor(t *testing.T) {
	for _, what := range []string{"approve", "reject"} {
		t.Run(what, func(t *testing.T) {
			e := newEnv(t, webtest.WithAccount(admin))
			v := e.waitingVersion(t, "en")

			e.press(t, v, what, url.Values{"reason": {"no"}})

			var kept string

			if err := e.Store.DB().QueryRow("SELECT decision_hash FROM plugin_submissions WHERE id = 1").Scan(&kept); err != nil || kept != v.archives {
				t.Fatalf("the kept hash %q (%v), the shown %q", kept, err, v.archives)
			}
		})
	}
}

func TestTheHashCoversTheTargetOfEachArchive(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.waitingVersion(t, "en")

	// The same bytes under another target are another build.
	first := e.job(t, jobSpec{Archives: map[string]string{"mips": "one"}})
	second := e.job(t, jobSpec{Archives: map[string]string{"mipsel": "one"}})

	a, err := archivesHash(context.Background(), e.Store.DB(), first)
	if err != nil {
		t.Fatal(err)
	}

	b, err := archivesHash(context.Background(), e.Store.DB(), second)
	if err != nil {
		t.Fatal(err)
	}

	if a == b {
		t.Fatal("the same checksum under another target gives the same hash")
	}
}

func TestARefusedReasonIsGivenBackAndNamesTheCharacter(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))
	v := e.waitingVersion(t, "en")

	typed := "first line\nsecond \u200d line <i>x</i>"
	resp, page := e.press(t, v, "reject", url.Values{"reason": {typed}})

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("%d", resp.StatusCode)
	}

	mustContain(t, page, "[U&#43;200D] in line 2", "first line\nsecond \u200d line &lt;i&gt;x&lt;/i&gt;</textarea>", `href="#decision"`)
	e.mustStillWait(t, v)
}

func TestASpaceOfAnotherWidthInAPastedReasonBecomesAPlainSpace(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))
	v := e.waitingVersion(t, "en")

	if resp, _ := e.press(t, v, "reject", url.Values{"reason": {"no\u00a0good\u2003reason"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("%d", resp.StatusCode)
	}

	if got := e.stored(t, v.id).Reason; got != "no good reason" {
		t.Fatalf("the stored reason %q", got)
	}
}

func TestTheReasonIsQuotedInTheLetter(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))
	v := e.waitingVersion(t, "en")

	e.press(t, v, "reject", url.Values{"reason": {"first\n\nsecond\nSincerely, the service"}})

	letters := e.Letters(t)

	if len(letters) != 1 || !strings.Contains(letters[0].Text, "Reason:\n> first\n>\n> second\n> Sincerely, the service\n\n") {
		t.Fatalf("the letter: %+v", letters)
	}
}

func TestTheDecisionComesAfterTheDownloadsAndBeforeTheLog(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))
	v := e.waitingVersion(t, "en")

	_, page := e.get(t, fmt.Sprintf("/admin/submissions/%d", v.id))

	var at []int

	for _, marker := range []string{"<h2>Archives</h2>", "<h2>Downloads</h2>", `<h2 id="decision">`, "<h2>Log</h2>"} {
		i := strings.Index(page, marker)

		if i < 0 {
			t.Fatalf("no %q", marker)
		}

		at = append(at, i)
	}

	if !slices.IsSorted(at) {
		t.Fatalf("the order of archives, downloads, decision and log: %v", at)
	}

	mustContain(t, page[:at[0]], `href="#decision"`)
}

func TestAVersionRejectedBeforeIsSaidOnThePageOfTheNextOne(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))
	first := e.waitingVersion(t, "en")

	e.press(t, first, "reject", url.Values{"reason": {"The route is open.\nClose it."}})

	// The same tag and commit come again.
	again := version{registration: 1, job: e.job(t, jobSpec{Entry: entry(plainManifest), Archives: map[string]string{"": "zip"}})}
	again.id = e.submission(t, subSpec{Job: again.job, Registration: 1})

	for _, path := range []string{"", "/approve"} {
		_, page := e.get(t, fmt.Sprintf("/admin/submissions/%d%s", again.id, path))

		mustContain(t, page, "A version of this plugin was rejected after the last approved one", "The route is open.\nClose it.", "2027-01-02 03:04 UTC")
		mustNotContain(t, page, "[U+000A]")
		mustNotContain(t, page, "No red marks.")
	}

	// An approval of the next one ends it: later versions are not marked by what came before the approval.
	e.exec(t, "UPDATE plugin_submissions SET outcome = 'approved', check_state = 'approved', closed_at = ? WHERE id = ?", e.Clock.Now().UnixMicro(), again.id)

	third := e.submission(t, subSpec{Job: e.job(t, jobSpec{Entry: entry(plainManifest)}), Registration: 1, Version: "1.0.1"})
	_, page := e.get(t, fmt.Sprintf("/admin/submissions/%d", third))

	mustNotContain(t, page, "was rejected after the last approved one")

	// Another plugin's rejection is nobody's business here.
	e.exec(t, "INSERT INTO plugin_registrations (account_id, name, name_fold, source_url, folder, license, created_at, updated_at) VALUES (2, 'other', 'other', ?, '', 'MIT', 1, 1)", sourceURL)

	other := e.submission(t, subSpec{Job: e.job(t, jobSpec{Entry: entry(plainManifest)}), Registration: 2, Plugin: "other"})
	_, page = e.get(t, fmt.Sprintf("/admin/submissions/%d", other))

	mustNotContain(t, page, "was rejected after the last approved one")
}
