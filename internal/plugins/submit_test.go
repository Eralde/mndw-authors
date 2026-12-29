package plugins

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/jobs"
	"github.com/eralde/mndw-authors/internal/mail"
	"github.com/eralde/mndw-authors/internal/snapshot"
	"github.com/eralde/mndw-authors/internal/web"
	"github.com/eralde/mndw-authors/internal/web/webtest"
)

const testCommit = "0123456789abcdef0123456789abcdef01234567"

type submitEnv struct {
	*webtest.Env
	svc     *Service
	jobs    *jobs.Service
	account *int64
	files   string
	dir     string
}

type envChange func(*Options, *jobs.Options)

func newSubmitEnv(t *testing.T, changes ...envChange) *submitEnv {
	t.Helper()

	return newServiceEnv(t, 2, changes...)
}

// newServiceEnv is the service with a build queue and as many accounts as asked.
func newServiceEnv(t *testing.T, accounts int, changes ...envChange) *submitEnv {
	t.Helper()

	account := int64(1)
	env := webtest.New(t, webtest.WithResolver(func(*webtest.Env) web.AccountResolver {
		return func(http.ResponseWriter, *http.Request) (web.Account, bool, error) {
			return web.Account{ID: account, AuthorID: fmt.Sprintf("author-%d", account), CSRFToken: webtest.CSRFToken}, true, nil
		}
	}))

	for id := range accounts {
		seedPluginAccount(t, env, int64(id+1))
	}

	jobsDir := filepath.Join(t.TempDir(), "jobs")
	jobOptions := jobs.Options{
		Store:    env.Store,
		Clock:    env.Clock,
		Logger:   env.Logger,
		Dir:      jobsDir,
		LeaseTTL: time.Minute,
		MaxRun:   10 * time.Minute,
		Limits: jobs.Limits{
			Snapshot:   snapshot.Limits{MaxEntries: 50, MaxBytes: 4096},
			PatchBytes: 1024,
			LockBytes:  2048,
			LogBytes:   400,
		},
	}
	options := Options{
		Store:         env.Store,
		Clock:         env.Clock,
		Logger:        env.Logger,
		BuildsEnabled: true,
		Catalog:       env.Catalog,
		BaseURL:       "https://authors.example.org",
		Letters: func(_ string, _ int64, msg mail.Message) {
			if err := env.Outbox.Send(context.Background(), msg); err != nil {
				t.Error(err)
			}
		},
	}

	for _, change := range changes {
		change(&options, &jobOptions)
	}

	queue, err := jobs.New(jobOptions)
	if err != nil {
		t.Fatal(err)
	}

	options.Jobs = queue

	service, err := New(options)
	if err != nil {
		t.Fatal(err)
	}

	service.Register(env.Web)

	return &submitEnv{Env: env, svc: service, jobs: queue, account: &account, files: t.TempDir(), dir: jobsDir}
}

// register makes a plugin of the account and returns its number.
func (e *submitEnv) register(t *testing.T, accountID int64, name string) int64 {
	t.Helper()

	id, err := createPlugin(t, e.svc, accountID, name)
	if err != nil {
		t.Fatal(err)
	}

	return id
}

func (e *submitEnv) submit(t *testing.T, accountID, plugin int64, tag string) int64 {
	t.Helper()

	id, err := e.svc.submit(t.Context(), accountID, plugin, tag, "en")
	if err != nil {
		t.Fatalf("submit %s: %v", tag, err)
	}

	return id
}

func (e *submitEnv) take(t *testing.T) *jobs.Lease {
	t.Helper()

	lease, err := e.jobs.Take(t.Context())
	if err != nil || lease == nil {
		t.Fatalf("a job was expected: %v", err)
	}

	return lease
}

func (e *submitEnv) upload(t *testing.T, content string) *jobs.Upload {
	t.Helper()

	path := filepath.Join(e.files, fmt.Sprintf("up-%d", len(content)+int(e.Clock.Now().UnixNano()%1000)))

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256([]byte(content))

	return &jobs.Upload{TempPath: path, Size: int64(len(content)), SHA256: hex.EncodeToString(sum[:])}
}

// fail takes the oldest job, logs and ends it with the code, as a builder would.
func (e *submitEnv) fail(t *testing.T, code jobs.Code, log string) {
	t.Helper()

	lease := e.take(t)

	if err := e.jobs.Heartbeat(t.Context(), lease.Spec.ID, lease.Token, jobs.Progress{Stage: jobs.StageBuilding, Log: log}); err != nil {
		t.Fatal(err)
	}

	if err := e.jobs.Finish(t.Context(), lease.Spec.ID, lease.Token, jobs.Result{Code: code}); err != nil {
		t.Fatal(err)
	}
}

// succeed takes the oldest job and ends it with the three archives of a plugin with a backend.
func (e *submitEnv) succeed(t *testing.T, log string) {
	t.Helper()

	lease := e.take(t)

	if err := e.jobs.Heartbeat(t.Context(), lease.Spec.ID, lease.Token, jobs.Progress{Stage: jobs.StageBuilding, Commit: testCommit, Log: log}); err != nil {
		t.Fatal(err)
	}

	result := jobs.Result{
		OK:            true,
		Commit:        testCommit,
		Snapshot:      e.upload(t, "snapshot"),
		Entry:         e.upload(t, `{}`),
		PluginName:    "sample-widget",
		PluginVersion: "1.0.0",
	}

	for i, target := range jobs.ArchiveTargets {
		result.Archives = append(result.Archives, jobs.ArchiveUpload{Target: target, Upload: e.upload(t, strings.Repeat("z", 100*(i+1)))})
	}

	if err := e.jobs.Finish(t.Context(), lease.Spec.ID, lease.Token, result); err != nil {
		t.Fatal(err)
	}
}

func (e *submitEnv) state(t *testing.T, accountID, plugin, id int64) Submission {
	t.Helper()

	sub, err := e.svc.submission(t.Context(), accountID, plugin, id)
	if err != nil {
		t.Fatal(err)
	}

	return sub
}

func (e *submitEnv) lettersTo(t *testing.T, subject string) []mail.Letter {
	t.Helper()

	var found []mail.Letter

	for _, letter := range e.Letters(t) {
		if strings.Contains(letter.Subject, subject) {
			found = append(found, letter)
		}
	}

	return found
}

// What a person reads follows the job and the submission's own outcome. Each row is one step of one submission, in
// the order of a life; the second table is the steps that must change nothing.
func TestSubmissionStatesFollowTheJobAndTheOutcome(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1.0.0")

	read := func() Submission { return env.state(t, 1, plugin, id) }

	if got := read(); got.State != StateQueued || got.Commit != "" {
		t.Fatalf("a submission starts in the queue: %+v", got)
	}

	lease := env.take(t)

	if got := read().State; got != StateFetching {
		t.Fatalf("a running job that has not reached the build is fetching, got %s", got)
	}

	if err := env.jobs.Heartbeat(t.Context(), lease.Spec.ID, lease.Token, jobs.Progress{Stage: jobs.StageBuilding, Commit: testCommit}); err != nil {
		t.Fatal(err)
	}

	if got := read(); got.State != StateBuilding || got.Commit != testCommit {
		t.Fatalf("the build stage is building, with the commit: %+v", got)
	}

	if err := env.jobs.Heartbeat(t.Context(), lease.Spec.ID, lease.Token, jobs.Progress{Stage: jobs.StageDiffing}); err != nil {
		t.Fatal(err)
	}

	if got := read().State; got != StateFetching {
		t.Fatalf("the stages before the build are all fetching, got %s", got)
	}

	// Succeed with the lease already held: the same job moves on to built.
	result := jobs.Result{
		OK: true, Commit: testCommit, Snapshot: env.upload(t, "snapshot"), Entry: env.upload(t, `{}`),
		PluginName: "sample-widget", PluginVersion: "1.0.0",
	}

	for _, target := range jobs.ArchiveTargets {
		result.Archives = append(result.Archives, jobs.ArchiveUpload{Target: target, Upload: env.upload(t, "archive-"+target)})
	}

	if err := env.jobs.Finish(t.Context(), lease.Spec.ID, lease.Token, result); err != nil {
		t.Fatal(err)
	}

	built := read()

	if built.State != StateBuilt || len(built.Archives) != 3 || built.Archives[0].Target != "aarch64" {
		t.Fatalf("a good result is built, with its archives: %+v", built)
	}

	if !built.State.Open() || built.State.Live() {
		t.Fatal("a built submission is still open and no longer live")
	}

	for _, step := range []struct {
		why  string
		do   func() error
		want SubmissionState
	}{
		{"settling a built submission changes nothing", func() error { return env.svc.Settle(t.Context()) }, StateBuilt},
		{"canceling closes a built submission without a job to stop", func() error { return env.svc.cancel(t.Context(), 1, plugin, id) }, StateCanceled},
		{"canceling a canceled submission changes nothing", func() error { return env.svc.cancel(t.Context(), 1, plugin, id) }, StateCanceled},
		{"settling a canceled submission changes nothing", func() error { return env.svc.Settle(t.Context()) }, StateCanceled},
	} {
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.why, err)
		}

		if got := read().State; got != step.want {
			t.Fatalf("%s: got %s, want %s", step.why, got, step.want)
		}
	}

	if got := read(); got.Stopping || got.Code != "" {
		t.Fatalf("a build that had finished has nothing to stop and no reason to give: %+v", got)
	}
}

// stateOf is the one function a person's reading depends on. The life cycle test walks the plain states; this is the
// combinations of a job that failed and an outcome.
func TestStateOfTable(t *testing.T) {
	for _, row := range []struct {
		outcome string
		job     jobs.State
		stage   jobs.Stage
		code    jobs.Code
		want    SubmissionState
	}{
		{"", jobs.StateFailed, "", jobs.CodeBuildFailed, StateFailed},
		{"", jobs.StateFailed, "", jobs.CodeCanceled, StateCanceled},
		{"failed", jobs.StateFailed, "", jobs.CodeBuilderLost, StateFailed},
		{"canceled", jobs.StateFailed, "", jobs.CodeCanceled, StateCanceled},
		{"canceled", jobs.StateSucceeded, "", "", StateCanceled},
		{"canceled", jobs.StateRunning, jobs.StageBuilding, "", StateCanceled},
	} {
		if got := stateOf(row.outcome, row.job, row.stage, row.code); got != row.want {
			t.Errorf("outcome %q, job %s/%s/%s: got %s, want %s", row.outcome, row.job, row.stage, row.code, got, row.want)
		}
	}
}

func TestEveryFailureCodeHasARuleAndTextsInBothLanguages(t *testing.T) {
	env := newSubmitEnv(t)

	for _, code := range jobs.FailureCodes() {
		if _, ok := tagAgain[code]; !ok {
			t.Errorf("code %s has no rule for submitting its tag again", code)
		}

		// A cancel is shown by the state, never as a reason, and sends no letter: it has no text of its own.
		if code == jobs.CodeCanceled {
			continue
		}

		for _, lang := range []string{"en", "ru"} {
			key := codeKey(code)

			if text := env.Catalog.Translator(lang).T(key); text == key || text == "" {
				t.Errorf("code %s has no %s text", code, lang)
			}
		}
	}

	if len(tagAgain) != len(jobs.FailureCodes()) {
		t.Errorf("the table of tag rules names %d codes, the queue has %d", len(tagAgain), len(jobs.FailureCodes()))
	}

	for _, state := range []SubmissionState{StateQueued, StateFetching, StateBuilding, StateBuilt, StateFailed, StateCanceled} {
		for _, prefix := range []string{"submission.state.", "submission.what."} {
			if text := env.Catalog.Translator("ru").T(prefix + string(state)); text == prefix+string(state) {
				t.Errorf("state %s has no text %s", state, prefix)
			}
		}
	}

	for _, key := range tagProblemKeys {
		if text := env.Catalog.Translator("ru").T(key); text == key {
			t.Errorf("the tag problem text %s is missing", key)
		}
	}
}

// retryable is the rule for the same tag, written out apart from the table in the code so that a change of the table
// shows in a test: after these codes the tag can be submitted again, after the others a new tag is needed.
var retryable = map[jobs.Code]bool{
	jobs.CodeCanceled:           true,
	jobs.CodeBuilderLost:        true,
	jobs.CodeBuilderError:       true,
	jobs.CodeTagNotFound:        true,
	jobs.CodeTagMoved:           true,
	jobs.CodeHostNotAllowed:     true,
	jobs.CodeSourceUnavailable:  true,
	jobs.CodeFolderNotFound:     true,
	jobs.CodeTimeLimit:          true,
	jobs.CodeDependenciesFailed: true,
}

// The same tag again: a failure outside the commit leaves the tag free, a failure of the plugin spends it, a canceled
// submission frees it. One row per code of the table.
func TestTheSameTagAgainAfterEveryKindOfFailure(t *testing.T) {
	for _, code := range jobs.FailureCodes() {
		t.Run(string(code), func(t *testing.T) {
			env := newSubmitEnv(t, func(o *Options, _ *jobs.Options) { o.SubmissionsPerDay = 100 })
			plugin := env.register(t, 1, "sample-widget")

			env.submit(t, 1, plugin, "v1.0.0")
			env.fail(t, code, "")

			_, err := env.svc.submit(t.Context(), 1, plugin, "v1.0.0", "en")

			switch {
			case retryable[code] && err != nil:
				t.Fatalf("the same tag after %s must be accepted: %v", code, err)
			case !retryable[code] && !errors.Is(err, ErrTagUsed):
				t.Fatalf("the same tag after %s must be refused as used: %v", code, err)
			}

			if _, err = env.svc.submit(t.Context(), 1, plugin, "v1.0.1", "en"); retryable[code] && !errors.Is(err, ErrSubmissionOpen) {
				t.Fatalf("a submission is open after the retry, got %v", err)
			} else if !retryable[code] && err != nil {
				t.Fatalf("a new tag is always accepted after %s: %v", code, err)
			}
		})
	}
}

func TestTagProblemsSayWhy(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")

	for tag, problem := range map[string]jobs.TagProblem{
		"":                       jobs.TagEmpty,
		strings.Repeat("a", 129): jobs.TagTooLong,
		"-v1":                    jobs.TagStart,
		".v1":                    jobs.TagStart,
		"v1 0":                   jobs.TagCharacters,
		"v1*":                    jobs.TagCharacters,
		"v1..0":                  jobs.TagShape,
		"v1.lock":                jobs.TagShape,
		"v1/":                    jobs.TagShape,
	} {
		_, err := env.svc.submit(t.Context(), 1, plugin, tag, "en")

		var tagErr *jobs.TagError

		if !errors.As(err, &tagErr) || tagErr.Problem != problem || !errors.Is(err, jobs.ErrTagInvalid) {
			t.Errorf("tag %q: want problem %s, got %v", tag, problem, err)
		}
	}

	if got := rowCount(t, env.Env, "SELECT COUNT(*) FROM build_jobs"); got != 0 {
		t.Fatalf("a refused tag queues nothing, got %d jobs", got)
	}
}

// The address, folder and license are the ones of the moment of the submission, and the author may change them later.
func TestASubmissionKeepsTheRegistrationAsItWasThatMoment(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")

	if err := env.svc.update(t.Context(), 1, plugin, "https://first.example.org/Owner/Repo", "plugins/clock", "ISC"); err != nil {
		t.Fatal(err)
	}

	id := env.submit(t, 1, plugin, "v1.0.0")

	if err := env.svc.update(t.Context(), 1, plugin, "https://second.example.org/other", "elsewhere", "MIT"); err != nil {
		t.Fatalf("a registration can be changed while a build is open: %v", err)
	}

	sub := env.state(t, 1, plugin, id)

	if sub.SourceURL != "https://first.example.org/Owner/Repo" || sub.Folder != "plugins/clock" || sub.License != "ISC" {
		t.Fatalf("the submission keeps what was registered when it was made: %+v", sub)
	}

	lease := env.take(t)

	if lease.Spec.SourceURL != "https://first.example.org/Owner/Repo" || lease.Spec.Folder != "plugins/clock" {
		t.Fatalf("the build runs on the same values: %+v", lease.Spec)
	}
}

func TestOnlyTheOwnerOfAHeldNameSubmitsAndSees(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1.0.0")

	if _, err := env.svc.submit(t.Context(), 2, plugin, "v1.0.1", "en"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another account cannot submit: %v", err)
	}

	if _, err := env.svc.submission(t.Context(), 2, plugin, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another account cannot read: %v", err)
	}

	if err := env.svc.cancel(t.Context(), 2, plugin, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another account cannot cancel: %v", err)
	}

	// A wrong plugin number in the path is the same as a missing submission.
	other := env.register(t, 2, "other-widget")

	if _, err := env.svc.submission(t.Context(), 2, other, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a submission is read only through its own plugin: %v", err)
	}

	if _, err := env.svc.submission(t.Context(), 1, env.register(t, 1, "second-widget"), id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("also through another plugin of the same account: %v", err)
	}

	if _, err := env.svc.submit(t.Context(), 1, plugin+99, "v1.0.0", "en"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a missing plugin is not found: %v", err)
	}

	if got := env.state(t, 1, plugin, id); got.State != StateQueued {
		t.Fatalf("the owner's submission is untouched: %+v", got)
	}

	if _, err := env.Store.DB().Exec("UPDATE accounts SET is_blocked = 1 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}

	if _, err := env.svc.submit(t.Context(), 1, plugin, "v1.0.1", "en"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a blocked account cannot submit: %v", err)
	}
}

// The same answer, page for page, for a submission that is not yours and one that does not exist.
func TestThePageOfAForeignSubmissionIsTheSameAsOfAMissingOne(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 2, "sample-widget")
	id := env.submit(t, 2, plugin, "v1.0.0")

	paths := []string{
		fmt.Sprintf("/plugins/%d/submissions/%d", plugin, id),
		fmt.Sprintf("/plugins/%d/submissions/%d", plugin, id+50),
		fmt.Sprintf("/plugins/%d/submissions/abc", plugin),
	}

	var bodies []string

	for _, path := range paths {
		resp, body := env.Do(t, http.MethodGet, path, nil)

		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s: status %d", path, resp.StatusCode)
		}

		bodies = append(bodies, body)
	}

	if bodies[0] != bodies[1] || bodies[1] != bodies[2] {
		t.Fatal("the answers differ")
	}

	for _, path := range []string{fmt.Sprintf("/plugins/%d/submissions/%d/cancel", plugin, id), fmt.Sprintf("/plugins/%d/submissions", plugin)} {
		resp, _ := env.PostForm(t, path, registrationValues("", "", "", ""))

		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s: a foreign plugin is not found, got %d", path, resp.StatusCode)
		}
	}

	if got := env.state(t, 2, plugin, id); got.State != StateQueued {
		t.Fatal("the owner's submission was changed by a stranger")
	}
}

func TestOneOpenSubmissionPerPluginAlsoWhenTwoRequestsComeTogether(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		accepted int
		refused  int
		start    = make(chan struct{})
	)

	for i := range 8 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			<-start

			_, err := env.svc.submit(t.Context(), 1, plugin, fmt.Sprintf("v1.0.%d", i), "en")

			mu.Lock()

			defer mu.Unlock()

			switch {
			case err == nil:
				accepted++
			case errors.Is(err, ErrSubmissionOpen):
				refused++
			default:
				t.Errorf("unexpected: %v", err)
			}
		}()
	}

	close(start)
	wg.Wait()

	if accepted != 1 || refused != 7 {
		t.Fatalf("accepted %d, refused %d", accepted, refused)
	}

	if got := rowCount(t, env.Env, "SELECT COUNT(*) FROM build_jobs"); got != 1 {
		t.Fatalf("one job is queued, got %d", got)
	}
}

func TestTheDailyLimitCountsSubmissionsInTheLastDayAndATakenBackQueueCostsNothing(t *testing.T) {
	env := newSubmitEnv(t, func(o *Options, j *jobs.Options) {
		o.SubmissionsPerDay = 3
		j.MaxQueued = 1
	})
	first := env.register(t, 1, "sample-widget")
	second := env.register(t, 1, "second-widget")

	count := func() int {
		return rowCount(t, env.Env, "SELECT COUNT(*) FROM plugin_submissions WHERE account_id = 1")
	}

	id := env.submit(t, 1, first, "v1")

	if _, err := env.svc.submit(t.Context(), 1, second, "v1", "en"); !errors.Is(err, jobs.ErrQueueFull) {
		t.Fatalf("a full queue is said plainly: %v", err)
	}

	if count() != 1 {
		t.Fatal("a refused submission leaves nothing behind: it costs nothing of the day")
	}

	if err := env.svc.cancel(t.Context(), 1, first, id); err != nil {
		t.Fatal(err)
	}

	env.submit(t, 1, first, "v2")

	if err := env.svc.cancel(t.Context(), 1, first, id+1); err != nil {
		t.Fatal(err)
	}

	env.submit(t, 1, first, "v3")

	if err := env.svc.cancel(t.Context(), 1, first, id+2); err != nil {
		t.Fatal(err)
	}

	if _, err := env.svc.submit(t.Context(), 1, first, "v4", "en"); !errors.Is(err, ErrDailyLimit) {
		t.Fatalf("a canceled submission still counts: %v", err)
	}

	if _, err := env.svc.submit(t.Context(), 1, second, "v1", "en"); !errors.Is(err, ErrDailyLimit) {
		t.Fatalf("the limit is the account's, not the plugin's: %v", err)
	}

	third := env.register(t, 2, "third-widget")
	other, err := env.svc.submit(t.Context(), 2, third, "v1", "en")
	if err != nil {
		t.Fatalf("another account has its own day: %v", err)
	}

	if err = env.svc.cancel(t.Context(), 2, third, other); err != nil {
		t.Fatal(err)
	}

	env.Clock.Advance(24*time.Hour + time.Second)

	if _, err := env.svc.submit(t.Context(), 1, first, "v4", "en"); err != nil {
		t.Fatalf("a day later the account may submit again: %v", err)
	}
}

func TestCancelingAQueuedOrRunningBuildTakesItsLeaseAndFreesThePlugin(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	queued := env.submit(t, 1, plugin, "v1")

	if err := env.svc.cancel(t.Context(), 1, plugin, queued); err != nil {
		t.Fatal(err)
	}

	if lease, err := env.jobs.Take(t.Context()); err != nil || lease != nil {
		t.Fatalf("a canceled job is never taken: %v %v", lease, err)
	}

	if env.state(t, 1, plugin, queued).Stopping {
		t.Fatal("nothing runs for a queued build, so nothing is stopping")
	}

	running := env.submit(t, 1, plugin, "v2")
	lease := env.take(t)

	if err := env.svc.cancel(t.Context(), 1, plugin, running); err != nil {
		t.Fatal(err)
	}

	err := env.jobs.Heartbeat(t.Context(), lease.Spec.ID, lease.Token, jobs.Progress{Stage: jobs.StageBuilding})

	if !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("the builder learns it from its next heartbeat: %v", err)
	}

	sub := env.state(t, 1, plugin, running)

	if sub.State != StateCanceled || sub.Code != "" || !sub.Stopping {
		t.Fatalf("a canceled build says it is stopping for a minute: %+v", sub)
	}

	env.Clock.Advance(env.jobs.LeaseTTL() + time.Second)

	if env.state(t, 1, plugin, running).Stopping {
		t.Fatal("after the lease time the build server has stopped")
	}

	env.submit(t, 1, plugin, "v3")

	if got := env.lettersTo(t, "failed"); len(got) != 0 {
		t.Fatalf("a cancel sends no failure letter: %v", got)
	}
}

func TestAnOpenSubmissionHoldsTheNameAndTheNameCannotBeGivenBack(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1")

	env.Clock.Advance(nameHoldLifetime + 24*time.Hour)

	// A registration made later removes expired rows; this one is held.
	if _, err := createPlugin(t, env.svc, 2, "other-widget"); err != nil {
		t.Fatal(err)
	}

	if got := rowCount(t, env.Env, "SELECT COUNT(*) FROM plugin_registrations WHERE id = ?", plugin); got != 1 {
		t.Fatal("a registration with an open submission is not removed")
	}

	if _, err := env.svc.get(t.Context(), 1, plugin); err != nil {
		t.Fatalf("it is still readable: %v", err)
	}

	if err := env.svc.release(t.Context(), 1, plugin); !errors.Is(err, ErrSubmissionOpen) {
		t.Fatalf("a name with a build cannot be given back: %v", err)
	}

	resp, body := env.PostForm(t, fmt.Sprintf("/plugins/%d/release", plugin), registrationValues("", "", "", ""))

	if resp.StatusCode != http.StatusConflict || !strings.Contains(body, "Cancel it before you give up the name") {
		t.Fatalf("the page says why: %d", resp.StatusCode)
	}

	// The build ends: the thirty days count again, and they are over.
	env.fail(t, jobs.CodeBuildFailed, "")

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if _, err := env.svc.get(t.Context(), 1, plugin); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after the build the expired name is free: %v", err)
	}

	if _, err := env.svc.submission(t.Context(), 1, plugin, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("and its submissions are shown to nobody: %v", err)
	}
}

func TestAGivenBackNameLeavesItsClosedSubmissionsToNobody(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1")

	env.fail(t, jobs.CodeBuildFailed, "")

	if err := env.svc.release(t.Context(), 1, plugin); err != nil {
		t.Fatalf("a closed submission does not hold the name: %v", err)
	}

	again := env.register(t, 2, "sample-widget")

	if _, err := env.svc.submission(t.Context(), 2, again, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the next owner of the name does not see the old submission: %v", err)
	}

	if _, err := env.svc.submission(t.Context(), 1, plugin, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nor does the old owner, who no longer holds the name: %v", err)
	}

	if got := rowCount(t, env.Env, "SELECT COUNT(*) FROM plugin_submissions WHERE registration_id IS NULL"); got != 1 {
		t.Fatalf("the row stays, with no registration: %d", got)
	}
}

// The end of a job reaches the submission once, whoever looks first, also after two lost leases.
func TestTheEndOfAJobIsLearnedOnceAndSendsOneLetter(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1.0.0")

	env.take(t)
	env.Clock.Advance(env.jobs.LeaseTTL() + time.Second)
	env.take(t)

	// The second lease is lost too and nobody asks: the service was "down" while it happened.
	env.Clock.Advance(env.jobs.LeaseTTL() + time.Second)

	if got := rowCount(t, env.Env, "SELECT COUNT(*) FROM plugin_submissions WHERE outcome IS NULL"); got != 1 {
		t.Fatal("nothing has settled yet")
	}

	for range 3 {
		if err := env.svc.Settle(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	// A cancel that comes after the failure changes nothing.
	if err := env.svc.cancel(t.Context(), 1, plugin, id); err != nil {
		t.Fatal(err)
	}

	sub := env.state(t, 1, plugin, id)

	if sub.State != StateFailed || sub.Code != jobs.CodeBuilderLost {
		t.Fatalf("two lost leases fail the submission, and a late cancel does not change it: %+v", sub)
	}

	if got := rowCount(t, env.Env, "SELECT COUNT(*) FROM plugin_submissions WHERE outcome = 'failed'"); got != 1 {
		t.Fatalf("the outcome is written once, got %d rows", got)
	}

	letters := env.lettersTo(t, "failed")

	if len(letters) != 1 {
		t.Fatalf("one failure letter, got %d", len(letters))
	}

	if letters[0].To != "author1@example.org" || !strings.Contains(letters[0].Text, env.Catalog.Translator("en").T(codeKey(jobs.CodeBuilderLost))) ||
		!strings.Contains(letters[0].Text, "https://authors.example.org/plugins/") {
		t.Fatalf("the letter names the reason and the page: %+v", letters[0])
	}
}

func TestTheLettersCarryNoTextOfTheBuildAndGoInTheLanguageOfTheRequest(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")

	if _, err := env.svc.submit(t.Context(), 1, plugin, "v1.0.0", "ru"); err != nil {
		t.Fatal(err)
	}

	submitted := env.Letters(t)

	if len(submitted) != 1 || !strings.Contains(submitted[0].Subject, "Отправлена версия") || !strings.Contains(submitted[0].Text, "sample-widget") ||
		!strings.Contains(submitted[0].Text, "v1.0.0") || !strings.Contains(submitted[0].Text, "https://source.example.org/repo") ||
		!strings.Contains(submitted[0].Text, "https://authors.example.org/reset") {
		t.Fatalf("the submission letter: %+v", submitted)
	}

	env.fail(t, jobs.CodeBuildFailed, "SECRET-OF-THE-BUILD https://evil.example/\x1b[31m")

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	for _, letter := range env.Letters(t) {
		if strings.Contains(letter.Text, "SECRET-OF-THE-BUILD") || strings.Contains(letter.Text, "evil.example") || strings.Contains(letter.Text, "\x1b") {
			t.Fatalf("a letter holds text of the build: %q", letter.Text)
		}
	}

	failed := env.lettersTo(t, "не удалась")

	if len(failed) != 1 || !strings.Contains(failed[0].Text, "Плагин не собрался") {
		t.Fatalf("the failure letter is in the language of the submission: %+v", failed)
	}
}

func TestASubmissionThatIsSettledWhileAnotherIsMadeSendsItsLetterOnce(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")

	env.submit(t, 1, plugin, "v1")
	env.fail(t, jobs.CodeBuildFailed, "")

	// No Settle ran: the new submission closes the old one and sends its letter.
	env.submit(t, 1, plugin, "v2")

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := len(env.lettersTo(t, "failed")); got != 1 {
		t.Fatalf("one failure letter, got %d", got)
	}
}

func TestThePageShowsEveryStateAndNeverCallsABuiltSubmissionWaitingForReview(t *testing.T) {
	env := newSubmitEnv(t, func(o *Options, _ *jobs.Options) { o.SubmissionsPerDay = 50 })
	plugin := env.register(t, 1, "sample-widget")
	pageOf := func(id int64) (int, string) {
		resp, body := env.Do(t, http.MethodGet, fmt.Sprintf("/plugins/%d/submissions/%d", plugin, id), nil)

		return resp.StatusCode, body
	}

	queued := env.submit(t, 1, plugin, "v1")

	status, body := pageOf(queued)

	if status != http.StatusOK || !strings.Contains(body, `http-equiv="refresh" content="30"`) || !strings.Contains(body, "In the queue") ||
		!strings.Contains(body, "Cancel this submission") || strings.Contains(body, "<pre") {
		t.Fatalf("a live page reloads itself, has a cancel button and no log: %d", status)
	}

	env.succeed(t, "built fine")

	_, body = pageOf(queued)

	for _, want := range []string{"Built", "aarch64", "mipsel", testCommit, "cannot check or approve", "built fine", "Cancel this submission"} {
		if !strings.Contains(body, want) {
			t.Fatalf("the built page lacks %q", want)
		}
	}

	if strings.Contains(body, "http-equiv") || strings.Contains(strings.ToLower(body), "waiting for review") || strings.Contains(body, "<script") {
		t.Fatal("a final page does not reload, does not promise a review and has no script")
	}

	if err := env.svc.cancel(t.Context(), 1, plugin, queued); err != nil {
		t.Fatal(err)
	}

	failed := env.submit(t, 1, plugin, "v2")

	env.fail(t, jobs.CodeLockfileMissing, "")

	_, body = pageOf(failed)

	if !strings.Contains(body, "Failed") || !strings.Contains(body, "pnpm-lock.yaml") || strings.Contains(body, "Cancel this submission") {
		t.Fatalf("a failed page says why and what to do, and cannot be canceled")
	}

	_, body = pageOf(queued)

	if !strings.Contains(body, "Canceled") || !strings.Contains(body, "You can submit this tag or another one") ||
		strings.Contains(body, "What happened") || strings.Contains(body, "being stopped") {
		t.Fatal("a canceled page says so, says what is next, and has no reason block and no stopping note")
	}

	resp, list := env.Do(t, http.MethodGet, fmt.Sprintf("/plugins/%d", plugin), nil)

	if resp.StatusCode != http.StatusOK || !strings.Contains(list, "v1") || !strings.Contains(list, "v2") {
		t.Fatal("the plugin page lists the submissions")
	}
}

// Everything from the build is hostile: escaped, no direction or control characters, long lines wrap.
func TestTheLogOnThePageIsEscapedCleanedAndItsMissingStartComesFromTheFlag(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1")

	marker := "[the start of the log is missing: it was longer than the limit]"

	env.fail(t, jobs.CodeBuildFailed, "<script>alert(1)</script> \u202e\u2066 end\x1b[31m red\n"+marker+"\n"+strings.Repeat("x", 100))

	path := fmt.Sprintf("/plugins/%d/submissions/%d", plugin, id)

	// The marker line is only text: the note comes from the flag, which this log (under the limit) does not have.
	_, body := env.Do(t, http.MethodGet, path, nil)

	if !strings.Contains(body, "&lt;script&gt;") || !strings.Contains(body, marker) || strings.Contains(body, "The start of the log is missing") {
		t.Fatal("the text is escaped and the marker line raises no note")
	}

	// A log written to the disk by something else is cleaned again when it is read.
	if err := os.WriteFile(filepath.Join(env.dir, "1", "log.txt"), []byte("raw \u202e bidi \x07 bell \x1b[31m <b>bold</b>"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, body = env.Do(t, http.MethodGet, path, nil)

	for _, bad := range []string{"<script>", "<b>", "\u202e", "\u2066", "\x1b", "\x07"} {
		if strings.Contains(body, bad) {
			t.Fatalf("the page holds %q", bad)
		}
	}

	if !strings.Contains(body, "&lt;b&gt;bold&lt;/b&gt;") {
		t.Fatal("the text is escaped")
	}

	// A log the queue cut has the note.
	env2 := newSubmitEnv(t)
	plugin2 := env2.register(t, 1, "sample-widget")
	id2 := env2.submit(t, 1, plugin2, "v1")

	env2.fail(t, jobs.CodeBuildFailed, strings.Repeat("a", 300)+"\n"+strings.Repeat("b", 300))

	_, body = env2.Do(t, http.MethodGet, fmt.Sprintf("/plugins/%d/submissions/%d", plugin2, id2), nil)

	if !strings.Contains(body, "The start of the log is missing") {
		t.Fatal("a log the queue cut has the note, from its flag")
	}
}

func TestSubmittingNeedsABuildServer(t *testing.T) {
	env := newSubmitEnv(t, func(o *Options, _ *jobs.Options) { o.BuildsEnabled = false })
	plugin := env.register(t, 1, "sample-widget")

	if _, err := env.svc.submit(t.Context(), 1, plugin, "v1", "en"); !errors.Is(err, ErrBuildsOff) {
		t.Fatalf("with no build server nothing is queued: %v", err)
	}

	path := fmt.Sprintf("/plugins/%d", plugin)
	resp, body := env.PostForm(t, path+"/submissions", registrationValues("", "", "", ""))

	if resp.StatusCode != http.StatusServiceUnavailable || strings.Contains(body, "Submit this tag") || !strings.Contains(body, "Builds are not available now") {
		t.Fatalf("the refusal says builds are off and offers no form: %d", resp.StatusCode)
	}

	_, body = env.Do(t, http.MethodGet, path, nil)

	if strings.Contains(body, "Submit this tag") || !strings.Contains(body, "Builds are not available now") {
		t.Fatal("the page says builds are off and offers no form")
	}

	// A build that was open before the server went away is still shown, can be opened and canceled.
	env.svc.builds = true
	id := env.submit(t, 1, plugin, "v1")
	env.svc.builds = false

	_, body = env.Do(t, http.MethodGet, path, nil)

	if !strings.Contains(body, fmt.Sprintf(`href="%s/submissions/%d"`, path, id)) || strings.Contains(body, "Builds are not available now") {
		t.Fatal("an open submission has its link also while builds are off")
	}

	if err := env.svc.cancel(t.Context(), 1, plugin, id); err != nil {
		t.Fatalf("a submission can be canceled also while builds are off: %v", err)
	}
}

func TestTheFormsOfThePluginPage(t *testing.T) {
	env := newSubmitEnv(t, func(o *Options, _ *jobs.Options) { o.SubmissionsPerDay = 1 })
	plugin := env.register(t, 1, "sample-widget")
	path := fmt.Sprintf("/plugins/%d/submissions", plugin)
	form := func(tag string) (*http.Response, string) {
		values := registrationValues("", "", "", "")

		values.Set("tag", tag)

		return env.PostForm(t, path, values)
	}

	resp, body := form("v1 0")

	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "can have only letters") || !strings.Contains(body, `value="v1 0"`) {
		t.Fatalf("a bad tag is said why and kept: %d", resp.StatusCode)
	}

	resp, _ = form("  v1.0.0  ")

	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), path+"/") {
		t.Fatalf("a good tag, with spaces around it, goes to the page of the submission: %d", resp.StatusCode)
	}

	resp, body = form("v1.0.1")

	if resp.StatusCode != http.StatusConflict || !strings.Contains(body, "already has an open submission") ||
		!strings.Contains(body, "Open submission:") {
		t.Fatalf("a second submission is refused plainly and the open one is linked: %d", resp.StatusCode)
	}

	if strings.Contains(body, "The name is yours until") {
		t.Fatal("an open submission holds the name, so the page names no date")
	}

	if err := env.svc.cancel(t.Context(), 1, plugin, 1); err != nil {
		t.Fatal(err)
	}

	resp, body = form("v1.0.2")

	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(body, "The limit is 1 submissions in 24 hours") {
		t.Fatalf("the daily limit is said with its number: %d", resp.StatusCode)
	}
}

func TestSettleAndTheTimerStopWithTheirContext(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")

	env.submit(t, 1, plugin, "v1")
	env.fail(t, jobs.CodeBuildFailed, "")

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		env.svc.RunSettle(ctx, time.Hour)
		close(done)
	}()

	deadline := time.After(5 * time.Second)

	for len(env.lettersTo(t, "failed")) == 0 {
		select {
		case <-deadline:
			t.Fatal("the first settling runs at once")
		case <-time.After(5 * time.Millisecond):
		}
	}

	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the timer must stop with its context")
	}

	if env.state(t, 1, plugin, 1).State != StateFailed {
		t.Fatal("the submission is failed")
	}
}

// The notice letter is for the owner of the address even when the client that made the submission has gone: its
// request is over by then.
func TestLettersGoOutAlthoughTheRequestHasEnded(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1")

	if got := len(env.lettersTo(t, "was submitted")); got != 1 {
		t.Fatalf("one notice from the request itself, got %d", got)
	}

	gone, end := context.WithCancel(t.Context())

	end()

	env.svc.sendSubmitted(gone, 1, id, Plugin{ID: plugin, Name: "sample-widget", SourceURL: "https://source.example.org/repo"}, "v2", "en")
	env.svc.sendEnded(gone, []ended{{ID: id, AccountID: 1, PluginID: plugin, Lang: "en", Name: "sample-widget", Tag: "v1", Outcome: outcomeFailed, Code: jobs.CodeBuildFailed}})

	if got := len(env.lettersTo(t, "was submitted")); got != 2 {
		t.Fatalf("the notice goes out after the request ended, got %d letters", got)
	}

	if got := len(env.lettersTo(t, "failed")); got != 1 {
		t.Fatalf("the failure letter too, got %d", got)
	}
}

// A failure that is the commit's own spends the tag only for the address and folder it was built from: after the author
// corrects either, the tag is free.
func TestACorrectedAddressOrFolderFreesTheTag(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")

	if err := env.svc.update(t.Context(), 1, plugin, "https://source.example.org/repo", "plugins", "MIT"); err != nil {
		t.Fatal(err)
	}

	env.submit(t, 1, plugin, "v1.0.0")
	env.fail(t, jobs.CodeLockfileMissing, "")

	if _, err := env.svc.submit(t.Context(), 1, plugin, "v1.0.0", "en"); !errors.Is(err, ErrTagUsed) {
		t.Fatalf("the same address and folder: the tag is spent: %v", err)
	}

	for _, change := range []struct{ source, folder string }{
		{"https://source.example.org/repo", "plugins/clock"},
		{"https://other.example.org/repo", "plugins"},
	} {
		if err := env.svc.update(t.Context(), 1, plugin, change.source, change.folder, "MIT"); err != nil {
			t.Fatal(err)
		}

		id, err := env.svc.submit(t.Context(), 1, plugin, "v1.0.0", "en")
		if err != nil {
			t.Fatalf("after correcting to %v the tag is free: %v", change, err)
		}

		env.fail(t, jobs.CodeLockfileMissing, "")

		if err = env.svc.Settle(t.Context()); err != nil || env.state(t, 1, plugin, id).State != StateFailed {
			t.Fatalf("settle: %v", err)
		}
	}
}

func TestCommitLinksOnlyForTheKnownHosts(t *testing.T) {
	const commit = testCommit

	for _, row := range []struct{ source, commit, want string }{
		{"https://github.com/owner/repo", commit, "https://github.com/owner/repo/commit/" + commit},
		{"https://codeberg.org/owner/repo", commit, "https://codeberg.org/owner/repo/commit/" + commit},
		{"https://gitlab.com/owner/repo", commit, "https://gitlab.com/owner/repo/-/commit/" + commit},
		{"https://git.example.org/owner/repo", commit, ""},
		{"https://github.com.evil.example/owner/repo", commit, ""},
		{"https://github.com@evil.example/owner/repo", commit, ""},
		{"https://github.com/owner/repo", "", ""},
	} {
		if got := commitLink(row.source, row.commit); got != row.want {
			t.Errorf("%s %q: got %q, want %q", row.source, row.commit, got, row.want)
		}
	}
}
