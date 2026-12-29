package plugins

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
	svc      *Service
	jobs     *jobs.Service
	account  *int64
	files    string
	dir      string
	uploadID int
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

	e.uploadID++
	path := filepath.Join(e.files, fmt.Sprintf("up-%d", e.uploadID))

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

	archives := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	e.finishSuccess(t, log, testCommit, "1.0.0", archives.entry, archives.bytes)
}

func (e *submitEnv) finishSuccess(
	t *testing.T,
	log, commit, version string,
	entry []byte,
	archives map[string][]byte,
) {
	e.finishSuccessNamed(t, "sample-widget", log, commit, version, entry, archives)
}

func (e *submitEnv) finishSuccessNamed(
	t *testing.T,
	pluginName, log, commit, version string,
	entry []byte,
	archives map[string][]byte,
) {
	t.Helper()

	lease := e.take(t)

	if err := e.jobs.Heartbeat(t.Context(), lease.Spec.ID, lease.Token, jobs.Progress{Stage: jobs.StageBuilding, Commit: commit, Log: log}); err != nil {
		t.Fatal(err)
	}

	result := jobs.Result{
		OK:            true,
		Commit:        commit,
		Snapshot:      e.upload(t, "snapshot"),
		Entry:         e.upload(t, string(entry)),
		PluginName:    pluginName,
		PluginVersion: version,
	}

	for _, target := range jobs.ArchiveTargets {
		if data, ok := archives[target]; ok {
			result.Archives = append(result.Archives, jobs.ArchiveUpload{Target: target, Upload: e.upload(t, string(data))})
		}
	}

	if data, ok := archives[""]; ok {
		result.Archives = append(result.Archives, jobs.ArchiveUpload{Upload: e.upload(t, string(data))})
	}

	if err := e.jobs.Finish(t.Context(), lease.Spec.ID, lease.Token, result); err != nil {
		t.Fatal(err)
	}
}

type archiveFixture struct {
	entry []byte
	bytes map[string][]byte
}

func checkedArchives(t *testing.T, name, version, level string, targets []string) archiveFixture {
	t.Helper()

	manifest, err := json.Marshal(map[string]string{"name": name, "version": version})
	if err != nil {
		t.Fatal(err)
	}

	result := archiveFixture{bytes: make(map[string][]byte, len(targets))}
	declarations := make(map[string]map[string]any, len(targets))

	for _, rawTarget := range targets {
		target := rawTarget
		entryTarget := rawTarget

		if target == "" {
			entryTarget = "any"
		}

		var archive bytes.Buffer
		writer := zip.NewWriter(&archive)

		for path, content := range map[string][]byte{"manifest.json": manifest, "mndw.lock.json": []byte(`{"sdkVersion":"0.8.0"}`)} {
			file, createErr := writer.Create(path)

			if createErr != nil {
				t.Fatal(createErr)
			}

			if _, writeErr := file.Write(content); writeErr != nil {
				t.Fatal(writeErr)
			}
		}

		if err = writer.Close(); err != nil {
			t.Fatal(err)
		}

		data := archive.Bytes()
		sum := sha256.Sum256(data)
		result.bytes[target] = data
		declarations[entryTarget] = map[string]any{
			"path":   fmt.Sprintf("versions/%s/%s.zip", version, target),
			"size":   len(data),
			"sha256": hex.EncodeToString(sum[:]),
		}
	}

	entry, err := json.Marshal(map[string]any{
		"version":  version,
		"mndw":     level,
		"manifest": json.RawMessage(manifest),
		"texts": map[string]any{
			"en": map[string]string{"label": "Sample"},
			"ru": map[string]string{"label": "Пример"},
		},
		"archives": declarations,
	})
	if err != nil {
		t.Fatal(err)
	}

	result.entry = entry

	return result
}

func replaceFixtureArchive(t *testing.T, fixture *archiveFixture, target string, data []byte, updateDeclaration bool) {
	t.Helper()

	fixture.bytes[target] = data

	if !updateDeclaration {
		return
	}

	entry := map[string]json.RawMessage{}

	if err := json.Unmarshal(fixture.entry, &entry); err != nil {
		t.Fatal(err)
	}

	declarations := map[string]map[string]any{}

	if err := json.Unmarshal(entry["archives"], &declarations); err != nil {
		t.Fatal(err)
	}

	declaration, ok := declarations[target]

	if !ok {
		t.Fatalf("archive target %q is not in the fixture", target)
	}

	sum := sha256.Sum256(data)
	declaration["size"] = len(data)
	declaration["sha256"] = hex.EncodeToString(sum[:])

	encoded, err := json.Marshal(declarations)
	if err != nil {
		t.Fatal(err)
	}

	entry["archives"] = encoded

	encoded, err = json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}

	fixture.entry = encoded
}

func changeFixtureArchiveHash(t *testing.T, fixture *archiveFixture, target, hash string) {
	t.Helper()

	entry := map[string]json.RawMessage{}

	if err := json.Unmarshal(fixture.entry, &entry); err != nil {
		t.Fatal(err)
	}

	declarations := map[string]map[string]any{}

	if err := json.Unmarshal(entry["archives"], &declarations); err != nil {
		t.Fatal(err)
	}

	declaration, ok := declarations[target]

	if !ok {
		t.Fatalf("archive target %q is not in the fixture", target)
	}

	declaration["sha256"] = hash
	encoded, err := json.Marshal(declarations)
	if err != nil {
		t.Fatal(err)
	}

	entry["archives"] = encoded

	encoded, err = json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}

	fixture.entry = encoded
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
	archives := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)
	result := jobs.Result{
		OK:            true,
		Commit:        testCommit,
		Snapshot:      env.upload(t, "snapshot"),
		Entry:         env.upload(t, string(archives.entry)),
		PluginName:    "sample-widget",
		PluginVersion: "1.0.0",
	}

	for _, target := range jobs.ArchiveTargets {
		result.Archives = append(result.Archives, jobs.ArchiveUpload{Target: target, Upload: env.upload(t, string(archives.bytes[target]))})
	}

	if err := env.jobs.Finish(t.Context(), lease.Spec.ID, lease.Token, result); err != nil {
		t.Fatal(err)
	}

	built := read()

	if built.State != StateChecking || len(built.Archives) != 0 {
		t.Fatalf("a good result starts checking before exposing checked archives: %+v", built)
	}

	if !built.State.Open() || !built.State.Live() {
		t.Fatal("a successful build remains open while its archives are checked")
	}

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := read(); got.State != StateWaitingReview || !got.State.Open() || got.State.Live() || len(got.Archives) != 3 ||
		got.Archives[0].Target != "aarch64" {
		t.Fatalf("a checked result waits for review and stays open: %+v", got)
	}

	for _, step := range []struct {
		why  string
		do   func() error
		want SubmissionState
	}{
		{"settling a checked submission changes nothing", func() error { return env.svc.Settle(t.Context()) }, StateWaitingReview},
		{"canceling closes a checked submission without a job to stop", func() error { return env.svc.cancel(t.Context(), 1, plugin, id) }, StateCanceled},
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
		outcome    string
		checkState string
		job        jobs.State
		stage      jobs.Stage
		code       jobs.Code
		want       SubmissionState
	}{
		{"", "", jobs.StateFailed, "", jobs.CodeBuildFailed, StateFailed},
		{"", "", jobs.StateFailed, "", jobs.CodeCanceled, StateCanceled},
		{"failed", "", jobs.StateFailed, "", jobs.CodeBuilderLost, StateFailed},
		{"canceled", "", jobs.StateFailed, "", jobs.CodeCanceled, StateCanceled},
		{"canceled", "", jobs.StateSucceeded, "", "", StateCanceled},
		{"canceled", "", jobs.StateRunning, jobs.StageBuilding, "", StateCanceled},
		{"", "", jobs.StateRunning, jobs.StageChecking, "", StateChecking},
		{"", "checking", jobs.StateSucceeded, "", "", StateChecking},
		{"", "waiting-review", jobs.StateSucceeded, "", "", StateWaitingReview},
		{"failed", "check-failed", jobs.StateSucceeded, "", jobs.CodeCheckArchiveInvalid, StateCheckFailed},
		{"", "", jobs.StateFailed, "", jobs.CodeCheckInvalid, StateCheckFailed},
	} {
		if got := stateOf(row.outcome, row.checkState, row.job, row.stage, row.code); got != row.want {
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

	for _, state := range []SubmissionState{StateQueued, StateFetching, StateBuilding, StateChecking, StateWaitingReview, StateFailed, StateCheckFailed, StateCanceled} {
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
	jobs.CodeCheckError:         true,
	jobs.CodeCheckTimeLimit:     true,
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

func TestCheckSubmittableUsesTheServiceCheckCode(t *testing.T) {
	env := newSubmitEnv(t, func(o *Options, _ *jobs.Options) { o.SubmissionsPerDay = 100 })
	var log bytes.Buffer
	env.svc.log = slog.New(slog.NewTextHandler(&log, nil))

	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1.0.0")
	archives := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	env.finishSuccess(t, "", testCommit, "1.0.0", archives.entry, archives.bytes)

	var jobID int64

	if err := env.Store.DB().QueryRowContext(t.Context(), "SELECT job_id FROM plugin_submissions WHERE id = ?", id).Scan(&jobID); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(filepath.Join(env.dir, fmt.Sprintf("%d", jobID), "entry.json")); err != nil {
		t.Fatal(err)
	}

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if failed := env.state(t, 1, plugin, id); failed.State != StateCheckFailed || failed.Code != jobs.CodeCheckError {
		t.Fatalf("the missing service artifact fails checking with a retryable service code: %+v", failed)
	}

	if text := log.String(); !strings.Contains(text, fmt.Sprintf("submission_id=%d", id)) || !strings.Contains(text, "code=check-error") ||
		!strings.Contains(text, "entry.json") {
		t.Fatalf("the service logs the submission, code and reason: %s", text)
	}

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := len(env.lettersTo(t, "did not pass the check")); got != 1 {
		t.Fatalf("a failed check sends one failure letter even when settled again, got %d", got)
	}

	letter := env.lettersTo(t, "did not pass the check")[0]

	if !strings.Contains(letter.Text, "Tag v1.0.0 of your plugin sample-widget was built") ||
		!strings.Contains(letter.Text, env.Catalog.Translator("en").T(codeKey(jobs.CodeCheckError))) {
		t.Fatalf("the check letter says archives failed after a successful build: %+v", letter)
	}

	if _, err := env.svc.submit(t.Context(), 1, plugin, "v1.0.0", "en"); err != nil {
		t.Fatalf("the service check code controls whether the same tag can be retried: %v", err)
	}
}

func TestCheckReadyContinuesAfterOneSubmissionHasAServiceError(t *testing.T) {
	env := newSubmitEnv(t)
	var log bytes.Buffer
	env.svc.log = slog.New(slog.NewTextHandler(&log, nil))

	firstPlugin := env.register(t, 1, "sample-widget")
	secondPlugin := env.register(t, 1, "second-widget")
	first := env.submit(t, 1, firstPlugin, "v1.0.0")
	second := env.submit(t, 1, secondPlugin, "v1.0.0")
	firstFixture := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)
	secondFixture := checkedArchives(t, "second-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	env.finishSuccessNamed(t, "sample-widget", "", testCommit, "1.0.0", firstFixture.entry, firstFixture.bytes)
	env.finishSuccessNamed(t, "second-widget", "", testCommit, "1.0.0", secondFixture.entry, secondFixture.bytes)

	trigger := fmt.Sprintf(`CREATE TRIGGER fail_first_check BEFORE UPDATE OF check_state ON plugin_submissions
WHEN NEW.id = %d AND NEW.check_state = 'waiting-review'
BEGIN SELECT RAISE(FAIL, 'injected service error'); END;`, first)

	if _, err := env.Store.DB().ExecContext(t.Context(), trigger); err != nil {
		t.Fatal(err)
	}

	err := env.svc.checkReady(t.Context())
	if err == nil || !strings.Contains(err.Error(), "injected service error") {
		t.Fatalf("the first service error is returned: %v", err)
	}

	if got := env.state(t, 1, firstPlugin, first); got.State != StateChecking {
		t.Fatalf("the failed update leaves its submission for recovery: %+v", got)
	}

	if got := env.state(t, 1, secondPlugin, second); got.State != StateWaitingReview {
		t.Fatalf("later submissions are checked despite an earlier service error: %+v", got)
	}

	if text := log.String(); !strings.Contains(text, fmt.Sprintf("submission_id=%d", first)) || !strings.Contains(text, "injected service error") {
		t.Fatalf("the service error is logged with its submission id: %s", text)
	}
}

func TestCheckRejectsAnArchiveThatDoesNotMatchItsEntry(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1.0.0")
	fixture := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)
	different := checkedArchives(t, "sample-widget", "9.0.0", "0.8", []string{"aarch64"})

	replaceFixtureArchive(t, &fixture, "aarch64", different.bytes["aarch64"], true)
	env.finishSuccess(t, "", testCommit, "1.0.0", fixture.entry, fixture.bytes)

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := env.state(t, 1, plugin, id); got.State != StateCheckFailed || got.Code != jobs.CodeCheckArchiveInvalid {
		t.Fatalf("an archive whose manifest differs from the entry is refused: %+v", got)
	}
}

func TestCheckRejectsAnEntryWithAnUnknownArchiveTarget(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1.0.0")
	fixture := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	entry := map[string]json.RawMessage{}

	if err := json.Unmarshal(fixture.entry, &entry); err != nil {
		t.Fatal(err)
	}

	declarations := map[string]json.RawMessage{}

	if err := json.Unmarshal(entry["archives"], &declarations); err != nil {
		t.Fatal(err)
	}

	declarations["unknown"] = declarations["aarch64"]
	encoded, err := json.Marshal(declarations)
	if err != nil {
		t.Fatal(err)
	}

	entry["archives"] = encoded
	fixture.entry, err = json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}

	env.finishSuccess(t, "", testCommit, "1.0.0", fixture.entry, fixture.bytes)

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := env.state(t, 1, plugin, id); got.State != StateCheckFailed || got.Code != jobs.CodeCheckInvalid {
		t.Fatalf("the service rejects an unknown target: %+v", got)
	}
}

func TestCheckReadsTheManifestByItsExactKey(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1.0.0")
	fixture := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	entry := map[string]json.RawMessage{}

	if err := json.Unmarshal(fixture.entry, &entry); err != nil {
		t.Fatal(err)
	}

	// The review page reads "manifest" and nothing else: a key in another case must not change what is checked.
	entry["Manifest"] = json.RawMessage(`{"manifestVersion":1,"name":"other-widget"}`)

	var err error

	fixture.entry, err = json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}

	env.finishSuccess(t, "", testCommit, "1.0.0", fixture.entry, fixture.bytes)

	if err = env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := env.state(t, 1, plugin, id); got.State != StateWaitingReview {
		t.Fatalf("the key in another case is ignored and the manifest is checked: %+v", got)
	}
}

func TestCheckRefusesAnEntryWithARepeatedKey(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1.0.0")
	fixture := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	// The second "manifest" is what a map keeps; the first is what a person reads in the file.
	fixture.entry = append([]byte(`{"manifest":{"manifestVersion":1,"name":"other-widget"},`), fixture.entry[1:]...)

	env.finishSuccess(t, "", testCommit, "1.0.0", fixture.entry, fixture.bytes)

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := env.state(t, 1, plugin, id); got.State != StateCheckFailed || got.Code != jobs.CodeCheckInvalid {
		t.Fatalf("an entry that writes a key twice is refused: %+v", got)
	}
}

func TestCheckRejectsAnotherPluginName(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1.0.0")
	fixture := checkedArchives(t, "other-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	env.finishSuccess(t, "", testCommit, "1.0.0", fixture.entry, fixture.bytes)

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := env.state(t, 1, plugin, id); got.State != StateCheckFailed || got.Code != jobs.CodeCheckNameMismatch {
		t.Fatalf("an entry for another name is refused: %+v", got)
	}
}

func TestCheckTreatsAStoredHashMismatchAsAServiceError(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1.0.0")
	fixture := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	changeFixtureArchiveHash(t, &fixture, "aarch64", strings.Repeat("0", 64))
	env.finishSuccess(t, "", testCommit, "1.0.0", fixture.entry, fixture.bytes)

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := env.state(t, 1, plugin, id); got.State != StateCheckFailed || got.Code != jobs.CodeCheckError {
		t.Fatalf("a stored archive with a different digest is a service error: %+v", got)
	}
}

func TestCheckRequiresANewerVersionAtItsOwnLevel(t *testing.T) {
	for _, row := range []struct {
		name, version, level string
		code                 jobs.Code
	}{
		{name: "equal on the same level", version: "2.0.0", level: "0.8", code: jobs.CodeCheckVersionNotNew},
		{name: "lower on the same level", version: "1.9.9", level: "0.8", code: jobs.CodeCheckVersionNotNew},
		{name: "lower on another level", version: "1.0.0", level: "0.7"},
	} {
		t.Run(row.name, func(t *testing.T) {
			env := newSubmitEnv(t)
			plugin := env.register(t, 1, "sample-widget")
			first := env.submit(t, 1, plugin, "v2.0.0")
			fixture := checkedArchives(t, "sample-widget", "2.0.0", "0.8", jobs.ArchiveTargets)

			env.finishSuccess(t, "", testCommit, "2.0.0", fixture.entry, fixture.bytes)

			if err := env.svc.Settle(t.Context()); err != nil {
				t.Fatal(err)
			}

			if err := env.svc.cancel(t.Context(), 1, plugin, first); err != nil {
				t.Fatal(err)
			}

			second := env.submit(t, 1, plugin, "v2.1.0")

			if _, err := env.Store.DB().ExecContext(t.Context(),
				"UPDATE plugin_submissions SET check_state = 'approved', outcome = 'approved', closed_at = ? WHERE id = ?",
				env.Clock.Now().UTC().UnixMicro(), first); err != nil {
				t.Fatal(err)
			}

			fixture = checkedArchives(t, "sample-widget", row.version, row.level, jobs.ArchiveTargets)

			env.finishSuccess(t, "", testCommit, row.version, fixture.entry, fixture.bytes)

			if err := env.svc.Settle(t.Context()); err != nil {
				t.Fatal(err)
			}

			got := env.state(t, 1, plugin, second)

			if row.code == jobs.CodeNone && (got.State != StateWaitingReview || len(got.Archives) != 3) {
				t.Fatalf("a lower version on another level is accepted: %+v", got)
			}

			if row.code != jobs.CodeNone && (got.State != StateCheckFailed || got.Code != row.code) {
				t.Fatalf("%s is refused: %+v", row.name, got)
			}
		})
	}
}

func TestVersionNumbersCountOnlyWaitingAndApprovedSubmissions(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1.0.0")
	fixture := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	env.finishSuccess(t, "", testCommit, "1.0.0", fixture.entry, fixture.bytes)

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	version, err := parseVersionEntry(fixture.entry, checkedSubmission{
		name: "sample-widget", source: "https://source.example.org/repo", folder: "plugins/sample-widget", license: "MIT", commit: testCommit,
	})
	if err != nil {
		t.Fatal(err)
	}

	if newer, checkErr := env.svc.versionIsNew(t.Context(), "sample-widget", version); checkErr != nil || newer {
		t.Fatalf("a waiting version reserves its number: newer %v, error %v", newer, checkErr)
	}

	if err = env.svc.cancel(t.Context(), 1, plugin, id); err != nil {
		t.Fatal(err)
	}

	if newer, checkErr := env.svc.versionIsNew(t.Context(), "sample-widget", version); checkErr != nil || !newer {
		t.Fatalf("a canceled waiting version frees its number: newer %v, error %v", newer, checkErr)
	}

	if _, err = env.Store.DB().ExecContext(t.Context(),
		"UPDATE plugin_submissions SET check_state = 'approved', outcome = 'approved' WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}

	if newer, checkErr := env.svc.versionIsNew(t.Context(), "sample-widget", version); checkErr != nil || newer {
		t.Fatalf("an approved version reserves its number: newer %v, error %v", newer, checkErr)
	}

	if _, err = env.Store.DB().ExecContext(t.Context(),
		"UPDATE plugin_submissions SET check_state = 'rejected', outcome = 'rejected' WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}

	if newer, checkErr := env.svc.versionIsNew(t.Context(), "sample-widget", version); checkErr != nil || !newer {
		t.Fatalf("a rejected version does not reserve its number: newer %v, error %v", newer, checkErr)
	}
}

func TestCompareVersionsUsesSemanticVersionOrder(t *testing.T) {
	for _, row := range []struct {
		left, right string
		want        int
	}{
		{"1.0.0-rc.1", "1.0.0", -1},
		{"1.10.0", "1.9.0", 1},
		{"1.0.0-rc.10", "1.0.0-rc.2", 1},
		{"1.0.0+build.2", "1.0.0+build.1", 0},
	} {
		if got := compareVersions(row.left, row.right); got != row.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", row.left, row.right, got, row.want)
		}
	}
}

func TestCheckRejectsJobMetadataThatDiffersFromEntry(t *testing.T) {
	for name, tc := range map[string]struct {
		jobName    string
		jobVersion string
		want       jobs.Code
	}{
		"job name":    {jobName: "other-widget", jobVersion: "1.0.0", want: jobs.CodeCheckNameMismatch},
		"job version": {jobName: "sample-widget", jobVersion: "1.0.1", want: jobs.CodeCheckArchiveInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			env := newSubmitEnv(t)
			plugin := env.register(t, 1, "sample-widget")
			id := env.submit(t, 1, plugin, "v1.0.0")
			fixture := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

			env.finishSuccessNamed(t, tc.jobName, "", testCommit, tc.jobVersion, fixture.entry, fixture.bytes)

			if err := env.svc.Settle(t.Context()); err != nil {
				t.Fatal(err)
			}

			if got := env.state(t, 1, plugin, id); got.State != StateCheckFailed || got.Code != tc.want {
				t.Fatalf("job metadata mismatch is refused: %+v", got)
			}
		})
	}
}

func TestCheckRejectsAnUnsupportedOrOversizedVersion(t *testing.T) {
	longVersion := "1." + strings.Repeat("1", 65) + ".0"
	longLevel := "0." + strings.Repeat("1", 32)

	for name, tc := range map[string]struct {
		version string
		level   string
	}{
		"level above the build image":       {version: "1.0.0", level: "0.9"},
		"level exceeds its storage limit":   {version: "1.0.0", level: longLevel},
		"version exceeds its storage limit": {version: longVersion, level: "0.8"},
	} {
		t.Run(name, func(t *testing.T) {
			env := newSubmitEnv(t)
			plugin := env.register(t, 1, "sample-widget")
			id := env.submit(t, 1, plugin, "v1.0.0")
			fixture := checkedArchives(t, "sample-widget", tc.version, tc.level, jobs.ArchiveTargets)

			env.finishSuccess(t, "", testCommit, "1.0.0", fixture.entry, fixture.bytes)

			if err := env.svc.Settle(t.Context()); err != nil {
				t.Fatal(err)
			}

			if got := env.state(t, 1, plugin, id); got.State != StateCheckFailed || got.Code != jobs.CodeCheckInvalid {
				t.Fatalf("unsupported or oversized version is refused before storage: %+v", got)
			}
		})
	}
}

func TestCanceledCheckDoesNotReserveItsVersion(t *testing.T) {
	env := newSubmitEnv(t, func(o *Options, _ *jobs.Options) { o.SubmissionsPerDay = 100 })
	plugin := env.register(t, 1, "sample-widget")
	first := env.submit(t, 1, plugin, "v1.0.0")
	fixture := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	env.finishSuccess(t, "", testCommit, "1.0.0", fixture.entry, fixture.bytes)

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if err := env.svc.cancel(t.Context(), 1, plugin, first); err != nil {
		t.Fatal(err)
	}

	second := env.submit(t, 1, plugin, "v1.0.1")
	fixture = checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	env.finishSuccess(t, "", testCommit, "1.0.0", fixture.entry, fixture.bytes)

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := env.state(t, 1, plugin, second); got.State != StateWaitingReview {
		t.Fatalf("canceling a waiting submission frees its version number: %+v", got)
	}
}

func TestCancelDuringCheckWinsAgainstAFailedCheck(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1.0.0")
	fixture := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	env.finishSuccess(t, "", testCommit, "1.0.0", fixture.entry, fixture.bytes)

	if _, err := env.Store.DB().ExecContext(t.Context(), "UPDATE plugin_submissions SET check_state = 'checking' WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}

	if err := env.svc.cancel(t.Context(), 1, plugin, id); err != nil {
		t.Fatal(err)
	}

	if err := env.svc.failCheck(t.Context(), checkedSubmission{id: id}, jobs.CodeCheckInvalid); err != nil {
		t.Fatal(err)
	}

	if got := env.state(t, 1, plugin, id); got.State != StateCanceled || len(env.lettersTo(t, "did not pass the check")) != 0 {
		t.Fatalf("a cancellation committed during checking stays canceled without a failure letter: %+v", got)
	}
}

func TestCheckGivesUpAfterOneHourAndAllowsTheSameTag(t *testing.T) {
	env := newSubmitEnv(t, func(o *Options, _ *jobs.Options) { o.SubmissionsPerDay = 100 })
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1.0.0")
	fixture := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	env.finishSuccess(t, "", testCommit, "1.0.0", fixture.entry, fixture.bytes)

	if _, err := env.Store.DB().ExecContext(t.Context(), "UPDATE plugin_submissions SET check_state = 'checking' WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}

	env.Clock.Advance(checkTimeout)

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := env.state(t, 1, plugin, id); got.State != StateCheckFailed || got.Code != jobs.CodeCheckError {
		t.Fatalf("a stuck check ends as a retryable service error: %+v", got)
	}

	if _, err := env.svc.submit(t.Context(), 1, plugin, "v1.0.0", "en"); err != nil {
		t.Fatalf("the same tag can be submitted after a stuck check: %v", err)
	}
}

func TestCheckRejectsATagThatMovedToAnotherCommit(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	first := env.submit(t, 1, plugin, "v1.0.0")
	fixture := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	env.finishSuccess(t, "", testCommit, "1.0.0", fixture.entry, fixture.bytes)

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if err := env.svc.cancel(t.Context(), 1, plugin, first); err != nil {
		t.Fatal(err)
	}

	second := env.submit(t, 1, plugin, "v1.0.0")
	commit := "abcdef0123456789abcdef0123456789abcdef01"
	fixture = checkedArchives(t, "sample-widget", "1.0.1", "0.8", jobs.ArchiveTargets)

	env.finishSuccess(t, "", commit, "1.0.1", fixture.entry, fixture.bytes)

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := env.state(t, 1, plugin, second); got.State != StateCheckFailed || got.Code != jobs.CodeCheckTagMoved {
		t.Fatalf("a previously checked tag cannot point to another commit: %+v", got)
	}
}

func TestCheckingResumesBeforeAndAfterTheCheckedFilesWereKept(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1.0.0")
	fixture := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	env.finishSuccess(t, "built", testCommit, "1.0.0", fixture.entry, fixture.bytes)

	var jobID int64

	if err := env.Store.DB().QueryRowContext(t.Context(), "SELECT job_id FROM plugin_submissions WHERE id = ?", id).Scan(&jobID); err != nil {
		t.Fatal(err)
	}

	if _, err := env.Store.DB().ExecContext(t.Context(), "UPDATE plugin_submissions SET check_state = 'checking' WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := env.state(t, 1, plugin, id); got.State != StateWaitingReview || len(got.Archives) != 3 {
		t.Fatalf("checking resumes after its claim was saved: %+v", got)
	}

	checked := make([]jobs.CheckedArchive, 0, len(jobs.ArchiveTargets))

	for _, target := range jobs.ArchiveTargets {
		checked = append(checked, jobs.CheckedArchive{Target: target, Bytes: fixture.bytes[target]})
	}

	if err := env.jobs.KeepCheckedArchives(t.Context(), jobID, checked); err != nil {
		t.Fatal(err)
	}

	if _, err := env.Store.DB().ExecContext(t.Context(), "UPDATE plugin_submissions SET check_state = 'checking' WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := env.svc.Settle(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	if got := env.state(t, 1, plugin, id); got.State != StateWaitingReview || len(got.Archives) != 3 {
		t.Fatalf("checking resumes after files were kept and settles once: %+v", got)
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

	if _, err := env.svc.get(t.Context(), 1, plugin); err != nil {
		t.Fatalf("it is readable: %v", err)
	}

	if err := env.svc.release(t.Context(), 1, plugin); !errors.Is(err, ErrSubmissionOpen) {
		t.Fatalf("a name with a build cannot be given back: %v", err)
	}

	resp, body := env.PostForm(t, fmt.Sprintf("/plugins/%d/release", plugin), registrationValues("", "", "", ""))

	if resp.StatusCode != http.StatusConflict || !strings.Contains(body, "Cancel it before you give up the name") {
		t.Fatalf("the page says why: %d", resp.StatusCode)
	}

	// The build ends: the name stays with the author, and so does the submission.
	env.fail(t, jobs.CodeBuildFailed, "")

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if _, err := env.svc.get(t.Context(), 1, plugin); err != nil {
		t.Fatalf("after the build the name is still the author's: %v", err)
	}

	if _, err := env.svc.submission(t.Context(), 1, plugin, id); err != nil {
		t.Fatalf("and so is its submission: %v", err)
	}
}

// Whatever happened to the versions, a name that no version has been approved for stays with its author, however much
// time passes, and nobody else can register it.
func TestANameStaysWithItsAuthorAfterAYearWhateverBecameOfItsVersions(t *testing.T) {
	ends := map[string]func(env *submitEnv, plugin int64){
		"rejected": func(env *submitEnv, plugin int64) {
			env.decide(t, env.waiting(t, plugin), "rejected", "no")
		},
		"canceled": func(env *submitEnv, plugin int64) {
			if err := env.svc.cancel(t.Context(), 1, plugin, env.waiting(t, plugin)); err != nil {
				t.Fatal(err)
			}
		},
		"build failed": func(env *submitEnv, plugin int64) {
			env.submit(t, 1, plugin, "v1")
			env.fail(t, jobs.CodeBuildFailed, "")

			if err := env.svc.Settle(t.Context()); err != nil {
				t.Fatal(err)
			}
		},
		"waiting for a decision": func(env *submitEnv, plugin int64) {
			env.waiting(t, plugin)
		},
	}

	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			env := newSubmitEnv(t)
			plugin := env.register(t, 1, "sample-widget")

			end(env, plugin)
			env.Clock.Advance(365 * 24 * time.Hour)

			if _, err := env.svc.get(t.Context(), 1, plugin); err != nil {
				t.Fatalf("the author still has the name: %v", err)
			}

			if resp, _ := env.Do(t, http.MethodGet, fmt.Sprintf("/plugins/%d", plugin), nil); resp.StatusCode != http.StatusOK {
				t.Fatalf("the page answers: %d", resp.StatusCode)
			}

			if _, list := env.Do(t, http.MethodGet, "/plugins", nil); !strings.Contains(list, "sample-widget") {
				t.Fatalf("the list shows it: %q", list)
			}

			if _, err := createPlugin(t, env.svc, 2, "sample-widget"); !errors.Is(err, ErrNameTaken) {
				t.Fatalf("nobody else can register it: %v", err)
			}

			if _, err := createPlugin(t, env.svc, 2, "other-widget"); err != nil {
				t.Fatal(err)
			}

			if rowCount(t, env.Env, "SELECT COUNT(*) FROM plugin_registrations WHERE id = ?", plugin) != 1 {
				t.Fatal("a registration of another name removes nothing")
			}
		})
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

func TestThePageShowsCheckingAndWaitingForReview(t *testing.T) {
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

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	_, body = pageOf(queued)

	for _, want := range []string{"Waiting for approval", "aarch64", "mipsel", testCommit, "You will get a letter with the decision", "built fine", "Cancel this submission"} {
		if !strings.Contains(body, want) {
			t.Fatalf("the built page lacks %q", want)
		}
	}

	if strings.Contains(body, "http-equiv") || strings.Contains(body, "<script") {
		t.Fatal("a waiting page does not reload and has no script")
	}

	resp, list := env.Do(t, http.MethodGet, fmt.Sprintf("/plugins/%d", plugin), nil)

	if resp.StatusCode != http.StatusOK || !strings.Contains(list, "Open submission:") ||
		!strings.Contains(list, fmt.Sprintf(`href="/plugins/%d/submissions/%d"`, plugin, queued)) {
		t.Fatal("the plugin page keeps a waiting submission in its open list")
	}

	values := registrationValues("", "", "", "")

	values.Set("tag", "v1.0.1")

	resp, list = env.PostForm(t, fmt.Sprintf("/plugins/%d/submissions", plugin), values)

	if resp.StatusCode != http.StatusConflict || !strings.Contains(list, "already has an open submission") ||
		!strings.Contains(list, fmt.Sprintf(`href="/plugins/%d/submissions/%d"`, plugin, queued)) {
		t.Fatal("a waiting submission stays open and is linked when another one is refused")
	}

	if err := env.svc.cancel(t.Context(), 1, plugin, queued); err != nil {
		t.Fatal(err)
	}

	failed := env.submit(t, 1, plugin, "v2")

	env.fail(t, jobs.CodeCheckLockfileMissing, "")

	_, body = pageOf(failed)

	if !strings.Contains(body, "Archives not accepted") || !strings.Contains(body, "mndw zip --target all") || strings.Contains(body, "Cancel this submission") {
		t.Fatalf("a failed page says why and what to do, and cannot be canceled")
	}

	_, body = pageOf(queued)

	if !strings.Contains(body, "Canceled") || !strings.Contains(body, "You can submit again") ||
		strings.Contains(body, "What happened") || strings.Contains(body, "being stopped") {
		t.Fatal("a canceled page says so, says what is next, and has no reason block and no stopping note")
	}

	resp, list = env.Do(t, http.MethodGet, fmt.Sprintf("/plugins/%d", plugin), nil)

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

// waiting submits a version and takes it as far as the administrator's queue.
func (e *submitEnv) waiting(t *testing.T, plugin int64) int64 {
	t.Helper()

	id := e.submit(t, 1, plugin, "v1.0.0")

	e.succeed(t, "")

	if err := e.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	return id
}

// decide is what the review package writes when an administrator decides; the rules of the decision are tested there.
func (e *submitEnv) decide(t *testing.T, id int64, outcome, reason string) {
	t.Helper()

	if _, err := e.Store.DB().ExecContext(
		t.Context(),
		`UPDATE plugin_submissions SET outcome = ?, check_state = ?, closed_at = ?, decision_reason = ? WHERE id = ?`,
		outcome,
		outcome,
		e.Clock.Now().UnixMicro(),
		reason,
		id,
	); err != nil {
		t.Fatal(err)
	}
}

func TestTheAuthorReadsTheDecisionAndItsReasonAsPlainText(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1.0.0")
	fixture := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	env.finishSuccess(t, "", testCommit, "1.0.0", fixture.entry, fixture.bytes)

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	path := fmt.Sprintf("/plugins/%d/submissions/%d", plugin, id)

	env.decide(t, id, "rejected", "Route <b>x</b> is open.\nSecond line.")

	_, page := env.Do(t, http.MethodGet, path, nil)

	for _, want := range []string{"Rejected.", "Route &lt;b&gt;x&lt;/b&gt; is open.\nSecond line.", "the version number may stay the same", "2027-01-02 03:04 UTC", "aarch64"} {
		if !strings.Contains(page, want) {
			t.Fatalf("the rejected page lacks %q:\n%s", want, page)
		}
	}

	if strings.Contains(page, "<b>x</b>") || strings.Contains(page, "Cancel this submission") {
		t.Fatalf("the reason is text and a decided version has no cancel button:\n%s", page)
	}

	_, russian := env.Do(t, http.MethodGet, path, nil, "Accept-Language", "ru")

	if !strings.Contains(russian, "Отклонено.") || !strings.Contains(russian, "номер версии можно оставить прежним") {
		t.Fatalf("the Russian page:\n%s", russian)
	}

	env.decide(t, id, "approved", "")

	_, page = env.Do(t, http.MethodGet, path, nil)

	for _, want := range []string{"Approved.", "It is not in the catalog yet", "yours for good", "needs a higher number"} {
		if !strings.Contains(page, want) {
			t.Fatalf("the approved page lacks %q:\n%s", want, page)
		}
	}

	if strings.Contains(page, "Cancel this submission") || strings.Contains(page, `class="reason"`) {
		t.Fatalf("an approval has no cancel button and no reason:\n%s", page)
	}
}

func TestACancelAfterTheDecisionChangesNothing(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.submit(t, 1, plugin, "v1.0.0")
	fixture := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	env.finishSuccess(t, "", testCommit, "1.0.0", fixture.entry, fixture.bytes)

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	// The author's button was on a page that was read before the administrator pressed theirs.
	env.decide(t, id, "approved", "")

	if err := env.svc.cancel(t.Context(), 1, plugin, id); err != nil {
		t.Fatal(err)
	}

	if got := env.state(t, 1, plugin, id); got.State != StateApproved {
		t.Fatalf("a decision stays: %+v", got)
	}
}

func TestARejectedVersionCanBeSentAgainWithANewTagButTheOldTagKeepsItsCommit(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	first := env.submit(t, 1, plugin, "v1.0.0")
	fixture := checkedArchives(t, "sample-widget", "1.0.0", "0.8", jobs.ArchiveTargets)

	env.finishSuccess(t, "", testCommit, "1.0.0", fixture.entry, fixture.bytes)

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	env.decide(t, first, "rejected", "no")

	// The same version, a new tag and a new commit: the number of a rejected version is free.
	second := env.submit(t, 1, plugin, "v1.0.0-fixed")
	fixed := "abcdef0123456789abcdef0123456789abcdef01"

	env.finishSuccess(t, "", fixed, "1.0.0", fixture.entry, fixture.bytes)

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := env.state(t, 1, plugin, second); got.State != StateWaitingReview {
		t.Fatalf("the same version number is free after a rejection: %+v", got)
	}

	// The old tag moved to the fixed commit: it stays with the commit that was rejected.
	if err := env.svc.cancel(t.Context(), 1, plugin, second); err != nil {
		t.Fatal(err)
	}

	third := env.submit(t, 1, plugin, "v1.0.0")

	env.finishSuccess(t, "", fixed, "1.0.0", fixture.entry, fixture.bytes)

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := env.state(t, 1, plugin, third); got.State != StateCheckFailed || got.Code != jobs.CodeCheckTagMoved {
		t.Fatalf("a rejected tag keeps its commit: %+v", got)
	}
}

// Nothing closes a waiting version by time, and nothing asks for the age of a registration: after a year the version
// still waits, the author can cancel it and send another, and a name with nothing open can be given back.
func TestAfterAYearAWaitingVersionStillWaitsAndEveryActionOfTheAuthorWorks(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	id := env.waiting(t, plugin)

	env.Clock.Advance(365 * 24 * time.Hour)

	if err := env.svc.Settle(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := env.state(t, 1, plugin, id); got.State != StateWaitingReview {
		t.Fatalf("a version nobody decided on is not closed by time: %+v", got)
	}

	if err := env.svc.cancel(t.Context(), 1, plugin, id); err != nil {
		t.Fatalf("the author can cancel after a year: %v", err)
	}

	second := env.submit(t, 1, plugin, "v2.0.0")

	if got := env.state(t, 1, plugin, second); !got.State.Open() {
		t.Fatalf("the author can send a version after a year: %+v", got)
	}

	other := env.register(t, 1, "other-widget")

	env.Clock.Advance(365 * 24 * time.Hour)

	if err := env.svc.release(t.Context(), 1, other); err != nil {
		t.Fatalf("the author can give a name back after a year: %v", err)
	}
}
