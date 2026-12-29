package review

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/jobs"
	"github.com/eralde/mndw-authors/internal/mail"
	"github.com/eralde/mndw-authors/internal/plugins"
	"github.com/eralde/mndw-authors/internal/snapshot"
	"github.com/eralde/mndw-authors/internal/web"
	"github.com/eralde/mndw-authors/internal/web/webtest"
)

const (
	sourceURL = "https://github.com/team/ping"
	commit    = "0123456789abcdef0123456789abcdef01234567"
)

var admin = web.Account{ID: 1, Admin: true, AdminVerified: true, DisplayName: "Admin"}

type env struct {
	*webtest.Env
	dir     string
	service *Service
}

func newEnv(t *testing.T, options ...webtest.Option) *env {
	t.Helper()

	e := &env{Env: webtest.New(t, options...), dir: filepath.Join(t.TempDir(), "jobs")}
	queue, err := jobs.New(jobs.Options{
		Store:  e.Store,
		Clock:  e.Clock,
		Logger: e.Logger,
		Dir:    e.dir,
		Limits: jobs.Limits{
			Snapshot:   snapshot.Limits{MaxEntries: 50, MaxBytes: 4096},
			PatchBytes: 1024,
			LockBytes:  2048,
			LogBytes:   1 << 20,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	pluginService, err := plugins.New(plugins.Options{
		Store:   e.Store,
		Clock:   e.Clock,
		Logger:  e.Logger,
		Jobs:    queue,
		Catalog: e.Catalog,
		BaseURL: "https://authors.example.org",
		Letters: func(_ string, _ int64, msg mail.Message) {
			if sendErr := e.Outbox.Send(context.Background(), msg); sendErr != nil {
				t.Error(sendErr)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	service, err := New(Options{Store: e.Store, Clock: e.Clock, Logger: e.Logger, Jobs: queue, Plugins: pluginService})
	if err != nil {
		t.Fatal(err)
	}

	service.Register(e.Web)

	e.service = service

	return e
}

func (e *env) exec(t *testing.T, query string, args ...any) {
	t.Helper()

	if _, err := e.Store.DB().Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func (e *env) account(t *testing.T, id int64, name string) {
	t.Helper()

	e.exec(
		t,
		`INSERT INTO accounts (id, display_name, display_name_key, author_id, created_at) VALUES (?, ?, ?, ?, ?)`,
		id,
		name,
		fmt.Sprintf("key-%d", id),
		fmt.Sprintf("author-%d", id),
		e.Clock.Now().UnixMicro(),
	)
}

// jobSpec is a finished build. A file whose text is empty is not written.
type jobSpec struct {
	Entry, Log, Patch, Lock, Snapshot string
	Archives                          map[string]string
	LogCut, PatchCut                  bool
	// Previous is the build this one was compared with (the approved version before it).
	Previous int64
	// Finished is how long before the test clock the build ended.
	Finished time.Duration
}

// job stores a succeeded build with its files and returns its number.
func (e *env) job(t *testing.T, spec jobSpec) int64 {
	t.Helper()

	result, err := e.Store.DB().Exec(
		`INSERT INTO build_jobs (state, source_url, tag, folder, created_at, finished_at, commit_sha, log_size, log_truncated,
			snapshot_size, diffed, patch_size, patch_truncated, lock_size, previous_job_id)
		VALUES ('succeeded', ?, 'v1', '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sourceURL,
		e.Clock.Now().UnixMicro(),
		e.Clock.Now().Add(-spec.Finished).UnixMicro(),
		commit,
		len(spec.Log),
		spec.LogCut,
		len(spec.Snapshot),
		spec.Patch != "" || spec.Lock != "",
		len(spec.Patch),
		spec.PatchCut,
		len(spec.Lock),
		sql.NullInt64{Int64: spec.Previous, Valid: spec.Previous != 0},
	)
	if err != nil {
		t.Fatal(err)
	}

	id, _ := result.LastInsertId()
	folder := filepath.Join(e.dir, strconv.FormatInt(id, 10))

	if err = os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}

	for name, text := range map[string]string{
		"entry.json": spec.Entry, "log.txt": spec.Log, "patch.diff": spec.Patch, "lockfiles.diff": spec.Lock, "snapshot.tar": spec.Snapshot,
	} {
		if text == "" {
			continue
		}

		if err = os.WriteFile(filepath.Join(folder, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for target, text := range spec.Archives {
		file := "archive.zip"

		if target != "" {
			file = "archive-" + target + ".zip"
		}

		sum := sha256.Sum256([]byte(text))

		if err = os.WriteFile(filepath.Join(folder, file), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}

		e.exec(t, `INSERT INTO build_archives (job_id, target, size, sha256) VALUES (?, ?, ?, ?)`, id, target, len(text), hex.EncodeToString(sum[:]))
	}

	return id
}

// subSpec is a submission of a build. Zero values give a version of "ping" that waits for review.
type subSpec struct {
	Account    int64
	Plugin     string
	Source     string
	Version    string
	Tag        string
	Folder     string
	License    string
	Outcome    string
	CheckState string
	Job        int64
	// Registration is the plugin registration the version belongs to; Lang the language of its letters.
	Registration int64
	Lang         string
}

func (e *env) submission(t *testing.T, spec subSpec) int64 {
	t.Helper()

	if spec.Account == 0 {
		spec.Account = 2
	}

	if spec.Plugin == "" {
		spec.Plugin = "ping"
	}

	if spec.Source == "" {
		spec.Source = sourceURL
	}

	if spec.Version == "" {
		spec.Version = "1.0.0"
	}

	if spec.Tag == "" {
		spec.Tag = "v" + spec.Version
	}

	if spec.License == "" {
		spec.License = "MIT"
	}

	if spec.CheckState == "" {
		spec.CheckState = "waiting-review"
	}

	if spec.Job == 0 {
		spec.Job = e.job(t, jobSpec{Entry: entry(plainManifest), Log: "ok\n", Snapshot: "tar", Archives: map[string]string{"": "zip"}})
	}

	if spec.Lang == "" {
		spec.Lang = "en"
	}

	var outcome, closed any

	if spec.Outcome != "" {
		outcome, closed = spec.Outcome, e.Clock.Now().UnixMicro()
	}

	result, err := e.Store.DB().Exec(
		`INSERT INTO plugin_submissions (account_id, plugin_name, source_url, folder, license, tag, lang, job_id, created_at, outcome,
			closed_at, check_state, check_version, check_level, registration_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '0.8', ?)`,
		spec.Account,
		spec.Plugin,
		spec.Source,
		spec.Folder,
		spec.License,
		spec.Tag,
		spec.Lang,
		spec.Job,
		e.Clock.Now().UnixMicro(),
		outcome,
		closed,
		spec.CheckState,
		spec.Version,
		sql.NullInt64{Int64: spec.Registration, Valid: spec.Registration != 0},
	)
	if err != nil {
		t.Fatal(err)
	}

	id, _ := result.LastInsertId()

	return id
}

// entry is the entry.json of a build with this manifest.
func entry(manifest string) string {
	return `{"version":"1.0.0","mndw":"0.8","manifest":` + manifest + `,"archives":{}}`
}

const (
	plainManifest = `{"manifestVersion":1,"name":"ping","version":"1.0.0","type":"page","label":"Ping","entry":"index.js","route":"/ping"}`
	wideManifest  = `{"manifestVersion":1,"name":"ping","version":"1.1.0","type":"page","label":"Ping","entry":"index.js","route":"/ping",
		"capabilities":["events:wan"],"backend":{"kind":"exec","packages":["jq"],"routes":[
		{"id":"health","transport":"http","method":"GET","path":"health","access":"public","command":"backend/health.sh"}]}}`
)

func (e *env) get(t *testing.T, path string, header ...string) (*http.Response, string) {
	t.Helper()

	return e.Do(t, http.MethodGet, path, nil, header...)
}

func mustContain(t *testing.T, body string, wants ...string) {
	t.Helper()

	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q:\n%s", want, body)
		}
	}
}

func mustNotContain(t *testing.T, body string, unwanted ...string) {
	t.Helper()

	for _, text := range unwanted {
		if strings.Contains(body, text) {
			t.Errorf("the page has %q:\n%s", text, body)
		}
	}
}

func TestTheQueueListsOnlyWhatWaitsOldestFirst(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	old := e.job(t, jobSpec{Finished: 50 * time.Hour})

	e.submission(t, subSpec{Plugin: "recent-one", Job: e.job(t, jobSpec{Finished: 2*time.Hour + 5*time.Minute})})
	e.submission(t, subSpec{Plugin: "first-one", Job: old})
	e.submission(t, subSpec{Plugin: "canceled", Outcome: "canceled"})
	e.submission(t, subSpec{Plugin: "decided", Outcome: "approved", CheckState: "approved"})
	e.submission(t, subSpec{Plugin: "building", CheckState: "checking"})

	resp, body := e.get(t, "/admin/submissions")

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}

	mustContain(t, body, "first-one", "recent-one", "Alice", "2 d 2 h", "2 h 5 min", `href="/admin/submissions/`)
	mustNotContain(t, body, "canceled", "decided", "building")

	if strings.Index(body, ">first-one<") > strings.Index(body, ">recent-one<") {
		t.Errorf("the oldest version is not first:\n%s", body)
	}
}

func TestTheQueueSaysWhenItIsEmptyAndWhenItIsCut(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	_, body := e.get(t, "/admin/submissions")

	mustContain(t, body, "No version is waiting for review.")

	for i := range queueLimit + 1 {
		e.submission(t, subSpec{Plugin: fmt.Sprintf("p%d", i), Job: e.job(t, jobSpec{})})
	}

	_, body = e.get(t, "/admin/submissions")

	mustContain(t, body, "Only the oldest 200 are shown.")
	mustNotContain(t, body, "No version is waiting")
}

func TestTheRedMarksComeFromTheVersionComparedWith(t *testing.T) {
	const otherSource = "https://github.com/someone/else"

	for _, row := range []struct {
		name         string
		previous     *subSpec
		source       string
		account      int64
		folder       string
		want, absent []string
	}{
		{
			name:   "nothing differs",
			source: sourceURL, account: 2,
			previous: &subSpec{Account: 2},
			want:     []string{"Compared with the approved version:", "mndw level <code>0.8</code>"},
			absent:   []string{`role="alert"`, "first version"},
		},
		{
			name:   "another repository address",
			source: otherSource, account: 2,
			previous: &subSpec{Account: 2},
			want:     []string{"The repository address differs from the approved version", sourceURL, otherSource},
			absent:   []string{"The author differs", "The folder differs", "first version"},
		},
		{
			name:   "another author",
			source: sourceURL, account: 3,
			previous: &subSpec{Account: 2},
			want:     []string{"The author differs from the approved version", "Alice (author-2)", "Bob (author-3)"},
			absent:   []string{"repository address differs", "The folder differs", "first version"},
		},
		{
			name:   "another folder of the same repository",
			source: sourceURL, account: 2, folder: "other",
			previous: &subSpec{Account: 2, Folder: "good"},
			want: []string{
				"The folder differs from the approved version",
				"read the folder in the snapshot",
				"<dd>good</dd>",
				"<dd>other</dd>",
			},
			absent: []string{"repository address differs", "The author differs"},
		},
		{
			name:   "the folder was the root",
			source: sourceURL, account: 2, folder: "other",
			previous: &subSpec{Account: 2},
			want:     []string{"The folder differs", "<dd>Repository root</dd>", "<dd>other</dd>"},
		},
		{
			name:   "all three differ",
			source: otherSource, account: 3, folder: "other",
			previous: &subSpec{Account: 2},
			want:     []string{"The repository address differs", "The author differs", "The folder differs"},
		},
		{
			name:   "the first version is said calmly",
			source: sourceURL, account: 2,
			want:   []string{"This is the first version of this plugin."},
			absent: []string{`role="alert"`, "differs from the approved version", "The author differs"},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			e := newEnv(t, webtest.WithAccount(admin))

			e.account(t, 2, "Alice")
			e.account(t, 3, "Bob")

			var compared int64

			if row.previous != nil {
				row.previous.CheckState, row.previous.Version, row.previous.Outcome = "approved", "0.9.0", "approved"
				row.previous.Job = e.job(t, jobSpec{Entry: entry(plainManifest)})
				compared = row.previous.Job

				e.submission(t, *row.previous)
			}

			id := e.submission(t, subSpec{
				Account: row.account,
				Source:  row.source,
				Folder:  row.folder,
				Job:     e.job(t, jobSpec{Entry: entry(plainManifest), Previous: compared}),
			})
			_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

			mustContain(t, body, row.want...)
			mustNotContain(t, body, row.absent...)
		})
	}
}

// approve stores an approved version with its own build and returns the number of the build.
func (e *env) approve(t *testing.T, plugin, version string, previous int64) int64 {
	t.Helper()

	job := e.job(t, jobSpec{Entry: entry(plainManifest), Previous: previous})

	e.submission(t, subSpec{Plugin: plugin, Version: version, CheckState: "approved", Outcome: "approved", Job: job})

	return job
}

func TestThePageComparesWithTheVersionTheCodeChangesWereMadeAgainst(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	first := e.approve(t, "ping", "1.0.0", 0)
	second := e.approve(t, "ping", "2.0.0", first)

	// A rejected version and an approved one of another plugin come later and are neither compared with nor called newer.
	e.submission(t, subSpec{Version: "3.0.0", CheckState: "rejected", Outcome: "rejected"})
	e.approve(t, "other", "9.0.0", 0)

	for _, row := range []struct {
		name     string
		previous int64
		want     []string
		absent   []string
	}{
		{"built against the newest approved one", second, []string{"<code>2.0.0</code>"}, []string{"has been approved since", "<code>1.0.0</code>", "<code>3.0.0</code>", "<code>9.0.0</code>"}},
		{
			"built against an older one",
			first,
			[]string{"<code>1.0.0</code>", "A newer version was approved after this one was built", "Newest approved", "<dd>2.0.0</dd>"},
			[]string{"<code>3.0.0</code>", "<code>9.0.0</code>"},
		},
		{
			"built when nothing was approved",
			0,
			[]string{"No version was approved yet when this one was built", "Another version was approved after this one was built.", "<dd>2.0.0</dd>"},
			[]string{"Compared with the approved version:", "This is the first version of this plugin.", "code changes are against the older one"},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			id := e.submission(t, subSpec{Version: "4.0.0", Job: e.job(t, jobSpec{Entry: entry(plainManifest), Previous: row.previous})})
			_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

			mustContain(t, body, row.want...)
			mustNotContain(t, body, row.absent...)

			e.exec(t, `UPDATE plugin_submissions SET outcome = 'canceled', closed_at = 1 WHERE id = ?`, id)
		})
	}
}

func TestThePageShowsWhoWhatAndTheArchives(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	job := e.job(t, jobSpec{
		Entry:    entry(plainManifest),
		Log:      "built\n",
		Snapshot: "tar",
		Archives: map[string]string{"aarch64": "zip-a", "mips": "zip-bb"},
	})
	id := e.submission(t, subSpec{Job: job, Version: "1.2.3", Tag: "release-1", Folder: "plugins/ping"})
	sum := sha256.Sum256([]byte("zip-a"))

	resp, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}

	mustContain(
		t,
		body,
		"ping 1.2.3",
		"Alice (author-2)",
		"release-1",
		commit,
		"plugins/ping",
		"aarch64",
		"mips",
		hex.EncodeToString(sum[:]),
		`href="https://github.com/team/ping/commit/`+commit+`" rel="noopener noreferrer nofollow"`,
		`/admin/submissions/`+strconv.FormatInt(id, 10)+`/files/archive-aarch64`,
	)
}

func TestACommitLinkExistsOnlyForAHostWhoseFormIsKnown(t *testing.T) {
	for source, linked := range map[string]bool{
		"https://github.com/team/ping":     true,
		"https://codeberg.org/team/ping":   true,
		"https://git.example.org/ping":     false,
		"https://GitHub.com/team/ping/":    false,
		"https://github.com/team/ping.git": false,
	} {
		t.Run(source, func(t *testing.T) {
			e := newEnv(t, webtest.WithAccount(admin))

			e.account(t, 2, "Alice")

			_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", e.submission(t, subSpec{Source: source})))

			if got := strings.Contains(body, "/commit/"+commit); got != linked {
				t.Errorf("link present = %v, want %v", got, linked)
			}

			if strings.Contains(body, "<a href=\""+source+"\"") {
				t.Errorf("the source address became a link")
			}
		})
	}
}

func TestAnUpdateShowsWhatGivesMorePower(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	approved := e.approve(t, "ping", "1.0.0", 0)

	id := e.submission(t, subSpec{
		Version: "1.1.0",
		Job:     e.job(t, jobSpec{Entry: entry(wideManifest), Patch: "diff", Previous: approved, Archives: map[string]string{"": "z"}}),
	})

	_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

	mustContain(t, body, "What changed in the manifest", "events:wan", "jq", "backend/health.sh", "More rights", "Anyone can call it, no sign-in", "Highlighted:</strong> open routes 1")
	mustContain(t, body, "A backend runs as root on the device")
	mustContain(t, body, `<a href="/admin/submissions/`+strconv.FormatInt(id, 10)+`/files/patch">`)
	mustContain(t, body, "Lock file changes (dependencies) — nothing changed", "Archive</a> — 0.1 KiB")
	mustNotContain(t, body, "the first version", "/files/lockfiles", "There are no code changes to download", "Archive: Archive")
}

func TestAFirstVersionListsWhatThePluginAsksFor(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	id := e.submission(t, subSpec{Job: e.job(t, jobSpec{Entry: entry(wideManifest), Archives: map[string]string{"": "z"}})})

	_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

	mustContain(t, body, "What the plugin asks for", "events:wan", "Anyone can call it, no sign-in", "There are no code changes to download")
	mustNotContain(t, body, "/files/patch")
}

func TestThePageReadsTheManifestByItsExactKey(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	// The archive check reads "manifest" and ignores the key in another case. The page must show the same manifest,
	// whichever key comes last.
	for name, text := range map[string]string{
		"other case last":  `{"version":"1.0.0","mndw":"0.8","manifest":` + plainManifest + `,"Manifest":` + wideManifest + `,"archives":{}}`,
		"other case first": `{"version":"1.0.0","mndw":"0.8","MANIFEST":` + wideManifest + `,"manifest":` + plainManifest + `,"archives":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			id := e.submission(t, subSpec{Version: name, Job: e.job(t, jobSpec{Entry: text, Archives: map[string]string{"": "z"}})})

			_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

			mustContain(t, body, "What the plugin asks for")
			mustNotContain(t, body, "events:wan", "health", "The manifest of this version could not be read")
		})
	}
}

func TestAnEntryWithARepeatedKeyIsNotShown(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	text := `{"version":"1.0.0","mndw":"0.8","manifest":` + wideManifest + `,"manifest":` + plainManifest + `,"archives":{}}`
	id := e.submission(t, subSpec{Job: e.job(t, jobSpec{Entry: text, Archives: map[string]string{"": "z"}})})

	_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

	mustContain(t, body, "The manifest of this version could not be read")
	mustNotContain(t, body, "events:wan")
}

func TestAFileThatCannotBeReadNeverBreaksThePage(t *testing.T) {
	huge := entry(plainManifest) + strings.Repeat(" ", jobs.MaxEntryBytes)

	for _, row := range []struct {
		name  string
		entry string
	}{
		{"no entry file", ""},
		{"not JSON", "{broken"},
		{"no manifest", `{"version":"1.0.0"}`},
		{"a manifest the validator refuses", entry(`{"name":"ping","<script>":1}`)},
		{"an entry over its limit", huge},
	} {
		t.Run(row.name, func(t *testing.T) {
			e := newEnv(t, webtest.WithAccount(admin))

			e.account(t, 2, "Alice")

			id := e.submission(t, subSpec{Job: e.job(t, jobSpec{Entry: row.entry, Log: "log line\n", Archives: map[string]string{"": "z"}})})
			resp, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d", resp.StatusCode)
			}

			mustContain(t, body, "could not be read", "log line", "/files/snapshot")
			mustNotContain(t, body, "<script>", "More rights")
		})
	}

	t.Run("the last approved version cannot be read", func(t *testing.T) {
		e := newEnv(t, webtest.WithAccount(admin))

		e.account(t, 2, "Alice")

		approved := e.job(t, jobSpec{Entry: "{broken"})

		e.submission(t, subSpec{CheckState: "approved", Outcome: "approved", Job: approved})

		id := e.submission(t, subSpec{Version: "1.1.0", Job: e.job(t, jobSpec{Entry: entry(plainManifest), Previous: approved})})
		_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

		mustContain(t, body, "The manifest of the approved version this is compared with could not be read")
	})
}

func TestAStrangersWordsAreDataOnThePage(t *testing.T) {
	const evil = "<script>alert(1)</script>\u202eevil\u200b\x1b[31m"

	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, evil)

	var log strings.Builder

	log.WriteString("[the start of the log is missing: it was longer than the limit]\n")
	log.WriteString("[99 bytes of this stage's log are missing here]\n")
	log.WriteString("<img src=x onerror=alert(1)>\x1b[2J\u202e\n")
	log.WriteString(strings.Repeat("long ", 200) + "\n")

	id := e.submission(t, subSpec{
		Tag:    evil,
		Folder: "a/<b>\u2028c",
		Job:    e.job(t, jobSpec{Log: log.String(), Entry: entry(plainManifest)}),
	})

	_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

	mustNotContain(t, body, "<script>alert", "<img", "\u202e", "\u200b", "\x1b", "\u2028", "<b>")
	mustContain(
		t,
		body,
		"&lt;script&gt;alert(1)&lt;/script&gt;[U&#43;202E]evil[U&#43;200B][U&#43;001B][31m",
		"a/&lt;b&gt;[U&#43;2028]c",
		"    2 │ [99 bytes of this stage&#39;s log are missing here]",
		"    1 │ [the start of the log is missing",
		"…",
		"Only the end of the log is shown here",
	)
	mustNotContain(t, body, "The start of the log is missing: the log was longer")
}

func TestTheNoticeThatTheLogIsCutComesFromTheRecordAndNotFromTheLog(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	cut := e.submission(t, subSpec{Job: e.job(t, jobSpec{Log: "x\n", LogCut: true})})
	_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", cut))

	mustContain(t, body, "The start of the log is missing: the log was longer")

	plain := e.submission(t, subSpec{Job: e.job(t, jobSpec{Log: "[the start of the log is missing: it was longer than the limit]\n"})})
	_, body = e.get(t, fmt.Sprintf("/admin/submissions/%d", plain))

	mustNotContain(t, body, "The start of the log is missing: the log was longer")
}

func TestTheEndOfALongLogIsShown(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	var log strings.Builder

	for i := 1; i <= maxShownLines+50; i++ {
		fmt.Fprintf(&log, "line %d\n", i)
	}

	id := e.submission(t, subSpec{Job: e.job(t, jobSpec{Log: log.String()})})
	_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

	mustContain(t, body, fmt.Sprintf("│ line %d\n", maxShownLines+50), "Only the end of the log is shown here")
	mustNotContain(t, body, "│ line 1\n", "│ line 50\n")
}

func TestASubmissionThatDoesNotWaitSaysSo(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	for _, row := range []struct {
		spec subSpec
		want string
	}{
		{subSpec{Outcome: "canceled"}, "The author canceled this version."},
		{subSpec{Outcome: "approved", CheckState: "approved"}, "This version has already been decided."},
		{subSpec{Outcome: "rejected", CheckState: "rejected"}, "This version has already been decided."},
		{subSpec{CheckState: "checking"}, "This version is not waiting for review"},
	} {
		id := e.submission(t, row.spec)
		resp, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

		if resp.StatusCode != http.StatusOK {
			t.Errorf("%+v: status %d", row.spec, resp.StatusCode)
		}

		// Every state says which version it is about, and none offers what only a waiting version has.
		mustContain(t, body, row.want, "ping 1.0.0", "Alice (author-2)", "<dd>v1.0.0</dd>", "<code>"+commit+"</code>")
		mustNotContain(t, body, "Downloads", "Approve")
	}

	for _, path := range []string{"/admin/submissions/999", "/admin/submissions/0", "/admin/submissions/abc", "/admin/submissions/-1"} {
		if resp, _ := e.get(t, path); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", path, resp.StatusCode)
		}
	}
}

func TestReadingChangesNothing(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	id := e.submission(t, subSpec{Job: e.job(t, jobSpec{Entry: entry(plainManifest), Patch: "d", Archives: map[string]string{"": "z"}})})
	snapshot := func() string {
		var out strings.Builder

		for _, table := range []string{"plugin_submissions", "build_jobs", "build_archives"} {
			rows, err := e.Store.DB().Query("SELECT * FROM " + table)
			if err != nil {
				t.Fatal(err)
			}

			cols, _ := rows.Columns()

			for rows.Next() {
				values := make([]any, len(cols))
				pointers := make([]any, len(cols))

				for i := range values {
					pointers[i] = &values[i]
				}

				if err = rows.Scan(pointers...); err != nil {
					t.Fatal(err)
				}

				fmt.Fprintln(&out, table, values)
			}

			_ = rows.Close()
		}

		return out.String()
	}
	before := snapshot()

	for _, path := range []string{"/admin/submissions", fmt.Sprintf("/admin/submissions/%d", id), fmt.Sprintf("/admin/submissions/%d/files/patch", id)} {
		e.get(t, path)
	}

	if after := snapshot(); after != before {
		t.Errorf("reading changed the data:\n%s\n---\n%s", before, after)
	}
}

func TestVisibleCutsAndShowsWhatCannotBeSeen(t *testing.T) {
	for _, row := range []struct {
		in    string
		limit int
		want  string
	}{
		{"plain text", 100, "plain text"},
		{"a\u202eb", 100, "a[U+202E]b"},
		{"a\u200db\u00adc", 100, "a[U+200D]b[U+00AD]c"},
		{"a\tb\nc\x00d", 100, "a[U+0009]b[U+000A]c[U+0000]d"},
		{"no\u00a0break", 100, "no[U+00A0]break"},
		{"bad\xffbyte", 100, "bad[invalid UTF-8]byte"},
		{"a\u3164b\u115fc\uffa0d\u2800e\u034ff\u17b4g\ufe0fh\U000e0101i", 100, "a[U+3164]b[U+115F]c[U+FFA0]d[U+2800]e[U+034F]f[U+17B4]g[U+FE0F]h[U+E0101]i"},
		{"абвгд", 3, "абв…"},
		{"abc", 3, "abc"},
	} {
		if got := visible(row.in, row.limit); got != row.want {
			t.Errorf("visible(%q, %d) = %q, want %q", row.in, row.limit, got, row.want)
		}
	}
}

func TestTheRussianPageUsesRussianWordsAndTheSameData(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	id := e.submission(t, subSpec{Job: e.job(t, jobSpec{Entry: entry(wideManifest), Archives: map[string]string{"": "z"}})})
	_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id), "Accept-Language", "ru")

	mustContain(t, body, "Проверка версии", "Что запрашивает плагин", "events:wan", "Расширяет права", "В очереди с")
	mustNotContain(t, body, "review.", "router", "роутер")
}

func TestTheTableKeepsEveryHighlightedLineAndSaysWhenAValueIsCut(t *testing.T) {
	s := &Service{}
	data := &pageData{}
	long := strings.Repeat("x", maxValue+1)

	var changes []Change

	for i := range maxChanges + 50 {
		changes = append(changes, Change{Area: AreaPlugin, Kind: KindChanged, Field: fmt.Sprintf("plain-%d", i)})
	}

	changes = append(changes,
		Change{Area: AreaRoute, Kind: KindAdded, Name: "open", Raises: true, Open: true},
		Change{Area: AreaPackage, Kind: KindAdded, Name: long, Raises: true},
	)

	for i := range 300 {
		changes = append(changes, Change{Area: AreaPackage, Kind: KindAdded, Name: fmt.Sprintf("p%d", i), Raises: true})
	}

	kept := s.tidy(data, changes)

	// The packages are one row; the open route is one line; the plain lines are cut beyond the limit.
	if data.Raising != 302 || data.MoreChanges != 50 || len(kept) != 2+maxChanges {
		t.Errorf("raising %d, more %d, kept %d", data.Raising, data.MoreChanges, len(kept))
	}

	cut := slices.ContainsFunc(kept, func(r row) bool {
		return slices.ContainsFunc(r.Names, func(n string) bool { return strings.Count(n, "x") == maxValue && strings.HasSuffix(n, "…") })
	})

	if !data.ValuesCut || !cut {
		t.Errorf("a highlighted value was cut without notice: notice %v, cut %v", data.ValuesCut, cut)
	}

	// A value that is cut on a line that raises nothing needs no red box.
	quiet := &pageData{}

	s.tidy(quiet, []Change{{Area: AreaPlugin, Field: "label", To: long}})

	if quiet.ValuesCut {
		t.Error("a plain line gave a red box")
	}
}

func TestAllPackagesOfOneKindAreOneRowAndNoNameIsLost(t *testing.T) {
	s := &Service{}
	data := &pageData{}

	var changes []Change

	for i := range 250 {
		changes = append(changes,
			Change{Area: AreaPackage, Kind: KindAdded, Name: fmt.Sprintf("new%d", i), Raises: true},
			Change{Area: AreaPackage, Kind: KindRemoved, Name: fmt.Sprintf("old%d", i)},
		)
	}

	kept := s.tidy(data, changes)

	if len(kept) != 2 || len(kept[0].Names) != 250 || len(kept[1].Names) != 250 || data.MoreChanges != 0 {
		t.Fatalf("%d rows, more %d", len(kept), data.MoreChanges)
	}

	if kept[0].Kind != KindAdded || !kept[0].Raises || kept[1].Kind != KindRemoved || kept[1].Raises {
		t.Errorf("rows %+v and %+v", kept[0], kept[1])
	}

	if kept[0].Names[249] != "new249" || kept[1].Names[0] != "old0" || data.Raising != 250 {
		t.Errorf("names or count lost: %q, %q, %d", kept[0].Names[249], kept[1].Names[0], data.Raising)
	}
}

func TestTheCountAboveTheTableNamesTheParts(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	approved := e.approve(t, "ping", "1.0.0", 0)
	id := e.submission(t, subSpec{Version: "1.1.0", Job: e.job(t, jobSpec{Entry: entry(wideManifest), Previous: approved})})

	_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

	mustContain(t, body, "<strong>Highlighted:</strong> open routes 1, capabilities 1, backend 1, packages 1.", "These lines may give the plugin more rights")

	_, ru := e.get(t, fmt.Sprintf("/admin/submissions/%d", id), "Accept-Language", "ru")

	mustContain(t, ru, "Выделено:</strong> открытые маршруты 1, возможности 1, бэкенд 1, пакеты 1.")

	// Only plain lines changed: no count and no sentence about more rights.
	quiet := e.submission(t, subSpec{Version: "1.2.0", License: "GPL-3.0-only", Job: e.job(t, jobSpec{Entry: entry(plainManifest), Previous: approved})})

	_, body = e.get(t, fmt.Sprintf("/admin/submissions/%d", quiet))

	mustContain(t, body, "<code>license</code>")
	mustNotContain(t, body, "Highlighted:", "may give the plugin more rights")
}

func TestThePlainLinesOfTheManifestAreDataToo(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	manifest := `{"manifestVersion":1,"name":"ping","version":"1.0.0","type":"page","label":"<b>System update</b>\u202e","entry":"index.js","route":"/ping",
		"removalNote":"Run <script>alert(1)</script> first"}`
	id := e.submission(t, subSpec{Job: e.job(t, jobSpec{Entry: entry(manifest)})})

	_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

	mustContain(t, body, "&lt;b&gt;System update&lt;/b&gt;[U&#43;202E]", "Run &lt;script&gt;alert(1)&lt;/script&gt; first", "removalNote")
	mustNotContain(t, body, "<b>System", "<script>alert", "\u202e")
}

func TestAChangedLicenseIsAPlainLineAndAPlainManifestHasNoBackendNote(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	approved := e.approve(t, "ping", "1.0.0", 0)
	id := e.submission(t, subSpec{License: "GPL-3.0-only", Job: e.job(t, jobSpec{Entry: entry(plainManifest), Previous: approved})})

	_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

	mustContain(t, body, "<code>license</code>", "<code>MIT</code> → <code>GPL-3.0-only</code>")
	mustNotContain(t, body, "A backend runs as root", `class="raises"`)
}

func TestALongLastLineDoesNotEmptyTheLogAndControlCharactersAreSpelledOut(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	log := "first line\nsecond \x1b[31mred\x1b[0m line\n" + strings.Repeat("z", 200<<10)
	id := e.submission(t, subSpec{Job: e.job(t, jobSpec{Log: log})})

	_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

	mustContain(t, body, "    1 │ first line", "    2 │ second [U&#43;001B][31mred[U&#43;001B][0m line", "    3 │ zzzz", "Only the end of the log is shown here")
	mustNotContain(t, body, "The log is empty", "\u241b")
}

func TestTheStackedTablesKeepTheirMeaningAndTheirNames(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	approved := e.approve(t, "ping", "1.0.0", 0)
	id := e.submission(t, subSpec{Version: "1.1.0", Job: e.job(t, jobSpec{Entry: entry(wideManifest), Previous: approved})})

	_, queue := e.get(t, "/admin/submissions")
	_, page := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

	mustContain(t, queue, `<div class="wide-page">`, `role="table"`, `role="columnheader"`, `<td role="cell" data-label="Plugin">`, `<td role="cell" data-label="In the queue">`)
	mustContain(t, page, `<div class="wide-page">`, `<table class="changes" role="table">`, `<tr role="row" class="raises">`, `<td role="cell">`)
}

func TestACutPatchIsSaid(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	cut := e.submission(t, subSpec{Job: e.job(t, jobSpec{Entry: entry(plainManifest), Patch: "diff", PatchCut: true})})
	whole := e.submission(t, subSpec{Job: e.job(t, jobSpec{Entry: entry(plainManifest), Patch: "diff"})})

	_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", cut))

	mustContain(t, body, "Code changes</a> — 0.1 KiB (cut: too large to keep whole)")

	_, body = e.get(t, fmt.Sprintf("/admin/submissions/%d", whole))

	mustContain(t, body, "Code changes</a>")
	mustNotContain(t, body, "cut: too large")

	// The administrator who is about to approve reads it again on the question.
	_, body = e.get(t, fmt.Sprintf("/admin/submissions/%d/approve", cut))

	mustContain(t, body, "The code changes are cut")

	_, body = e.get(t, fmt.Sprintf("/admin/submissions/%d/approve", whole))

	mustNotContain(t, body, "The code changes are cut")
}

func TestTheQueueShowsTheAuthorThroughVisible(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Al\u202eice<b>")

	e.submission(t, subSpec{})

	_, body := e.get(t, "/admin/submissions")

	mustContain(t, body, "Al[U&#43;202E]ice&lt;b&gt;")
	mustNotContain(t, body, "\u202e", "<b>")
}

func TestALostPreviousVersionIsSaidAndTheTableShowsEverything(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	approved := e.approve(t, "ping", "1.0.0", 0)
	id := e.submission(t, subSpec{Version: "1.1.0", Job: e.job(t, jobSpec{Entry: entry(wideManifest), Previous: approved})})

	e.exec(t, `DELETE FROM plugin_submissions WHERE job_id = ?`, approved)

	_, body := e.get(t, fmt.Sprintf("/admin/submissions/%d", id))

	mustContain(t, body, "could not be read, so the table shows everything this version asks for", "events:wan")
	mustNotContain(t, body, "Compared with the approved version:")
}

// A connection whose write time ran out before the handler began is what a slow line gives a big download.
func TestABigDownloadGetsItsOwnWriteDeadline(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	body := strings.Repeat("0123456789abcdef", 64<<10)
	id := e.submission(t, subSpec{Job: e.job(t, jobSpec{Log: body})})

	e.Web.Handle("GET /past/{id}/files/{name}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(-time.Hour)); err != nil {
			t.Errorf("no deadline on the connection: %v", err)
		}

		e.service.getFile(w, r)
	}))

	resp, got := e.get(t, fmt.Sprintf("/past/%d/files/log", id))

	if resp.StatusCode != http.StatusOK || got != body {
		t.Errorf("status %d, %d of %d bytes", resp.StatusCode, len(got), len(body))
	}
}

func TestASmallFileNeverReadsZero(t *testing.T) {
	for _, row := range []struct {
		bytes int64
		want  sizeText
	}{
		{0, sizeText{Value: "0.0"}},
		{1, sizeText{Value: "0.1"}},
		{102, sizeText{Value: "0.1"}},
		{1024, sizeText{Value: "1.0"}},
		{1 << 20, sizeText{Value: "1.0", Big: true}},
	} {
		if got := sizeOf(row.bytes); got != row.want {
			t.Errorf("%d bytes: got %+v, want %+v", row.bytes, got, row.want)
		}
	}
}
