package jobs

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const testToken = "0123456789abcdef0123456789abcdef-token"

type apiEnv struct {
	*env
	api  *API
	srv  *httptest.Server
	logs *bytes.Buffer
}

func newAPIEnv(t *testing.T) *apiEnv {
	t.Helper()

	e := newEnv(t)
	logs := &bytes.Buffer{}

	api, err := NewAPI(e.svc, testToken, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(api.Handler())

	t.Cleanup(srv.Close)

	return &apiEnv{env: e, api: api, srv: srv, logs: logs}
}

func (a *apiEnv) do(t *testing.T, method, path, lease string, body io.Reader, headers map[string]string) (*http.Response, string) {
	t.Helper()

	req, err := http.NewRequest(method, a.srv.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Authorization", "Bearer "+testToken)

	if lease != "" {
		req.Header.Set(LeaseHeader, lease)
	}

	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	text, _ := io.ReadAll(resp.Body)

	return resp, string(text)
}

func (a *apiEnv) take(t *testing.T) TakeResponse {
	t.Helper()

	resp, body := a.do(t, "POST", "/v1/take", "", strings.NewReader("{}"), nil)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("take: %d %s", resp.StatusCode, body)
	}

	var out TakeResponse

	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}

	return out
}

type part struct {
	name string
	data []byte
}

func multipartBody(t *testing.T, parts ...part) (io.Reader, string) {
	t.Helper()

	var buf bytes.Buffer

	w := multipart.NewWriter(&buf)

	for _, p := range parts {
		header := textproto.MIMEHeader{}

		header.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename="../../etc/%s"`, p.name, p.name))

		pw, err := w.CreatePart(header)
		if err != nil {
			t.Fatal(err)
		}

		_, _ = pw.Write(p.data)
	}

	_ = w.Close()

	return &buf, w.FormDataContentType()
}

func meta(t *testing.T, m ResultMeta) part {
	t.Helper()

	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	return part{"meta", raw}
}

func tarOf(t *testing.T, entries ...entryT) []byte {
	t.Helper()

	var buf bytes.Buffer

	w := tar.NewWriter(&buf)

	for _, e := range entries {
		typ := e.typ

		if typ == 0 {
			typ = tar.TypeReg
		}

		h := &tar.Header{Name: e.name, Typeflag: typ, Mode: 0o644, Size: int64(len(e.body)), Linkname: e.target, Uid: 1000}

		if typ != tar.TypeReg {
			h.Size = 0
		}

		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}

		_, _ = w.Write([]byte(e.body))
	}

	_ = w.Close()

	return buf.Bytes()
}

type entryT struct {
	name, body, target string
	typ                byte
}

func (a *apiEnv) result(t *testing.T, id int64, lease string, parts ...part) (*http.Response, string) {
	t.Helper()

	body, contentType := multipartBody(t, parts...)

	return a.do(t, "POST", fmt.Sprintf("/v1/jobs/%d/result", id), lease, body, map[string]string{"Content-Type": contentType})
}

func okMeta() ResultMeta {
	return ResultMeta{OK: true, Commit: testCommit, Name: "ping-widget", Version: "1.0.0"}
}

// zipPart is the one archive of a plugin without a backend. The service never opens it.
var zipPart = part{"archive", []byte("PK pretend archive")}
var entryPart = part{"entry", []byte(`{"version":"1.0.0"}`)}

func TestTheSocketRefusesACallWithoutTheWorkerToken(t *testing.T) {
	a := newAPIEnv(t)

	a.enqueue(t)

	for _, header := range []string{"", "Bearer ", "Bearer wrong", "Bearer " + testToken + "x", "Basic " + testToken, testToken} {
		req, _ := http.NewRequest("POST", a.srv.URL+"/v1/take", nil)

		if header != "" {
			req.Header.Set("Authorization", header)
		}

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("authorization %q: want 401, got %d", header, resp.StatusCode)
		}
	}

	if job := a.state(t, 1); job.State != StateQueued {
		t.Fatalf("a refused call must not take the job: %+v", job)
	}

	if strings.Contains(a.logs.String(), testToken) || strings.Contains(a.logs.String(), "wrong") {
		t.Fatalf("the token must not be logged: %s", a.logs.String())
	}
}

func TestTheTokenMustBeLongEnough(t *testing.T) {
	e := newEnv(t)

	if _, err := NewAPI(e.svc, "short", slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
		t.Fatal("a short token must be refused")
	}
}

func TestTakeAndProgressAndAnswerOverTheSocket(t *testing.T) {
	a := newAPIEnv(t)

	if resp, _ := a.do(t, "POST", "/v1/take", "", nil, nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("an empty queue answers 204, got %d", resp.StatusCode)
	}

	a.enqueue(t)

	taken := a.take(t)

	if taken.Job.SourceURL != testURL || taken.Job.Tag != "v1.0.0" || taken.Job.Folder != "plugins/ping" || len(taken.Lease) != 64 ||
		taken.LeaseSeconds != 60 || taken.Job.Limits.PatchBytes != 1024 {
		t.Fatalf("take: %+v", taken)
	}

	path := fmt.Sprintf("/v1/jobs/%d/progress", taken.Job.ID)
	body := `{"stage":"fetching","commit":"` + testCommit + `","log":"hello\n"}`

	if resp, text := a.do(t, "POST", path, taken.Lease, strings.NewReader(body), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("progress: %d %s", resp.StatusCode, text)
	}

	if job := a.state(t, taken.Job.ID); job.Stage != StageFetching || job.Commit != testCommit || job.LogSize != 6 {
		t.Fatalf("progress is recorded: %+v", job)
	}

	for _, tc := range []struct {
		why, lease, body string
		status           int
	}{
		{"a stage outside the list", taken.Lease, `{"stage":"rm -rf"}`, http.StatusBadRequest},
		{"an unknown field", taken.Lease, `{"stage":"fetching","path":"/etc"}`, http.StatusBadRequest},
		{"a body that is not JSON", taken.Lease, `nope`, http.StatusBadRequest},
		{"a commit that is not a commit", taken.Lease, `{"commit":"../../x"}`, http.StatusBadRequest},
		{"a log piece over its cap", taken.Lease, `{"log":"` + strings.Repeat("x", maxLogPiece+1) + `"}`, http.StatusRequestEntityTooLarge},
		{"a lease of another job", strings.Repeat("a", 64), `{}`, http.StatusConflict},
		{"another commit", taken.Lease, `{"commit":"` + strings.Repeat("c", 40) + `"}`, http.StatusConflict},
	} {
		if resp, text := a.do(t, "POST", path, tc.lease, strings.NewReader(tc.body), nil); resp.StatusCode != tc.status {
			t.Errorf("%s: want %d, got %d %s", tc.why, tc.status, resp.StatusCode, text)
		}
	}
}

func TestAJobNumberIsOnlyDigits(t *testing.T) {
	a := newAPIEnv(t)

	a.enqueue(t)

	taken := a.take(t)

	for _, path := range []string{
		"/v1/jobs/../take/progress", "/v1/jobs/1%2f..%2f2/progress", "/v1/jobs/-1/progress", "/v1/jobs/1e1/progress",
		"/v1/jobs/0/progress", "/v1/jobs/%2e%2e/progress", "/v1/jobs/99999999999999999999/progress", "/v1/jobs/ 1/progress",
	} {
		resp, _ := a.do(t, "POST", path, taken.Lease, strings.NewReader("{}"), nil)

		if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusMovedPermanently && resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%q: want a refusal, got %d", path, resp.StatusCode)
		}
	}
}

func TestThereIsNoCallThatCreatesAJob(t *testing.T) {
	a := newAPIEnv(t)

	for _, tc := range [][2]string{
		{"POST", "/v1/jobs"}, {"PUT", "/v1/jobs"}, {"POST", "/v1/enqueue"}, {"POST", "/v1/jobs/1"}, {"POST", "/jobs"}, {"GET", "/v1/take"},
	} {
		resp, _ := a.do(t, tc[0], tc[1], "", strings.NewReader(`{"source_url":"file:///etc","tag":"v1"}`), nil)

		if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: want 404 or 405, got %d", tc[0], tc[1], resp.StatusCode)
		}
	}

	if _, err := a.svc.Get(context.Background(), 1); err == nil {
		t.Fatal("no call may make a job")
	}
}

func TestAResultStoresTheServicesOwnCopyOfTheSnapshot(t *testing.T) {
	a := newAPIEnv(t)
	id := a.enqueue(t)
	taken := a.take(t)

	// The builder's tar carries an owner and a time; what is stored does not.
	snap := tarOf(t, entryT{name: "pkg/index.js", body: "x"}, entryT{name: "README.md", body: "y"})

	resp, text := a.result(t, id, taken.Lease, meta(t, okMeta()), part{"snapshot", snap}, zipPart, entryPart)

	if resp.StatusCode != http.StatusOK || !strings.Contains(text, "succeeded") {
		t.Fatalf("result: %d %s", resp.StatusCode, text)
	}

	job := a.state(t, id)

	if job.State != StateSucceeded || job.SnapshotSHA256 == "" || job.Commit != testCommit {
		t.Fatalf("job: %+v", job)
	}

	f, err := a.svc.Open(context.Background(), id, FileSnapshot)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	stored, _ := io.ReadAll(f)

	if bytes.Equal(stored, snap) || int64(len(stored)) != job.SnapshotSize {
		t.Fatal("the stored snapshot is the service's own canonical tar, not the bytes it was sent")
	}

	entries, _ := os.ReadDir(filepath.Join(a.dir, tempFolder))

	if len(entries) != 0 {
		t.Fatalf("no upload file may stay behind: %v", entries)
	}

	folder, _ := os.ReadDir(filepath.Join(a.dir, "1"))

	if len(folder) != 3 || folder[0].Name() != "archive.zip" || folder[1].Name() != "entry.json" || folder[2].Name() != "snapshot.tar" {
		t.Fatalf("the part's own file name must not be used: %v", folder)
	}
}

func TestAResultThatComesTwiceChangesNothing(t *testing.T) {
	a := newAPIEnv(t)
	id := a.enqueue(t)
	taken := a.take(t)
	snap := tarOf(t, entryT{name: "a", body: "x"})

	if resp, text := a.result(t, id, taken.Lease, meta(t, okMeta()), part{"snapshot", snap}, zipPart, entryPart); resp.StatusCode != http.StatusOK {
		t.Fatalf("first: %d %s", resp.StatusCode, text)
	}

	before := a.state(t, id)
	resp, _ := a.result(t, id, taken.Lease, meta(t, ResultMeta{Code: string(CodeTagNotFound)}))

	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("a second result must be refused with 409, got %d", resp.StatusCode)
	}

	if after := a.state(t, id); !reflect.DeepEqual(after, before) {
		t.Fatalf("a second result changed the job: %+v", after)
	}
}

func TestAResultWhoseBodyEndsEarlyLeavesTheJobRunning(t *testing.T) {
	a := newAPIEnv(t)
	id := a.enqueue(t)
	taken := a.take(t)
	snap := tarOf(t, entryT{name: "a", body: strings.Repeat("x", 600)})
	body, contentType := multipartBody(t, meta(t, okMeta()), part{"snapshot", snap}, zipPart, entryPart)
	whole, _ := io.ReadAll(body)

	for _, cut := range []int{len(whole) / 3, len(whole) - 20, 40} {
		resp, _ := a.do(t, "POST", fmt.Sprintf("/v1/jobs/%d/result", id), taken.Lease, bytes.NewReader(whole[:cut]),
			map[string]string{"Content-Type": contentType})

		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("a body cut at %d must be answered 400, got %d", cut, resp.StatusCode)
		}
	}

	if job := a.state(t, id); job.State != StateRunning || job.SnapshotSHA256 != "" {
		t.Fatalf("a short body must leave the job as it was: %+v", job)
	}

	if entries, _ := os.ReadDir(filepath.Join(a.dir, tempFolder)); len(entries) != 0 {
		t.Fatalf("no upload file may stay behind: %v", entries)
	}

	if resp, text := a.result(t, id, taken.Lease, meta(t, okMeta()), part{"snapshot", snap}, zipPart, entryPart); resp.StatusCode != http.StatusOK {
		t.Fatalf("the builder may send the whole result after a short one: %d %s", resp.StatusCode, text)
	}
}

func TestAResultThatBreaksTheProtocolFailsTheJobWithBuilderError(t *testing.T) {
	good := tarOf(t, entryT{name: "a", body: "x"})

	for _, tc := range []struct {
		why    string
		parts  []part
		status int
	}{
		{"a snapshot with a link out of the tree", []part{{"meta", mustJSON(t, okMeta())}, {"snapshot", tarOf(t, entryT{name: "l", typ: tar.TypeSymlink, target: "../../etc/passwd"})}}, http.StatusBadRequest},
		{"a snapshot with a git folder", []part{{"meta", mustJSON(t, okMeta())}, {"snapshot", tarOf(t, entryT{name: ".git/config", body: "x"})}}, http.StatusBadRequest},
		{"a snapshot over its size", []part{{"meta", mustJSON(t, okMeta())}, {"snapshot", tarOf(t, entryT{name: "a", body: strings.Repeat("x", 5000)})}}, http.StatusRequestEntityTooLarge},
		{"a patch over its cap", []part{{"meta", mustJSON(t, okMeta())}, {"snapshot", good}, {"patch", bytes.Repeat([]byte("x"), 1025)}}, http.StatusRequestEntityTooLarge},
		{"a part that is not in the list", []part{{"meta", mustJSON(t, okMeta())}, {"snapshot", good}, {"../../etc/passwd", []byte("x")}}, http.StatusBadRequest},
		{"a part before meta", []part{{"snapshot", good}, {"meta", mustJSON(t, okMeta())}}, http.StatusBadRequest},
		{"a part twice", []part{{"meta", mustJSON(t, okMeta())}, {"snapshot", good}, {"snapshot", good}}, http.StatusBadRequest},
		{"parts out of order", []part{{"meta", mustJSON(t, okMeta())}, {"patch", []byte("x")}, {"snapshot", good}}, http.StatusBadRequest},
		{"meta twice", []part{{"meta", mustJSON(t, okMeta())}, {"meta", mustJSON(t, okMeta())}}, http.StatusBadRequest},
		{"a file with a failed result", []part{{"meta", mustJSON(t, ResultMeta{Code: string(CodeTagNotFound)})}, {"snapshot", good}}, http.StatusBadRequest},
		{"meta that is not JSON", []part{{"meta", []byte("{")}}, http.StatusBadRequest},
		{"meta with an unknown field", []part{{"meta", []byte(`{"ok":true,"path":"/etc"}`)}}, http.StatusBadRequest},
		{"no parts", nil, http.StatusBadRequest},
		{"a code outside the list", []part{{"meta", mustJSON(t, ResultMeta{Code: "pwned"})}}, http.StatusBadRequest},
		{"a success without a snapshot", []part{{"meta", mustJSON(t, okMeta())}}, http.StatusBadRequest},
		{"a success without an archive", []part{{"meta", mustJSON(t, okMeta())}, {"snapshot", good}}, http.StatusBadRequest},
		{"an archive with a failed result", []part{{"meta", mustJSON(t, ResultMeta{Code: string(CodeBuildFailed)})}, zipPart}, http.StatusBadRequest},
		{"an archive before the snapshot", []part{{"meta", mustJSON(t, okMeta())}, zipPart, {"snapshot", good}}, http.StatusBadRequest},
		{"an archive of a target nobody builds", []part{{"meta", mustJSON(t, okMeta())}, {"snapshot", good}, {"archive-armv7", []byte("x")}}, http.StatusBadRequest},
		{"an archive twice", []part{{"meta", mustJSON(t, okMeta())}, {"snapshot", good}, zipPart, zipPart}, http.StatusBadRequest},
		{"an archive over its cap", []part{{"meta", mustJSON(t, okMeta())}, {"snapshot", good}, {"archive", bytes.Repeat([]byte("x"), MaxArchiveBytes+1)}}, http.StatusRequestEntityTooLarge},
		{"an archive with no bytes", []part{{"meta", mustJSON(t, okMeta())}, {"snapshot", good}, {"archive", nil}}, http.StatusBadRequest},
		{"only some of the targets", []part{{"meta", mustJSON(t, okMeta())}, {"snapshot", good}, {"archive-mips", []byte("x")}}, http.StatusBadRequest},
		{"a target and the plain archive", []part{{"meta", mustJSON(t, okMeta())}, {"snapshot", good}, zipPart, {"archive-mips", []byte("x")}}, http.StatusBadRequest},
		{"a name that is no name", []part{{"meta", mustJSON(t, ResultMeta{OK: true, Commit: testCommit, Name: "../x", Version: "1"})}, {"snapshot", good}, zipPart}, http.StatusBadRequest},
		{"no version", []part{{"meta", mustJSON(t, ResultMeta{OK: true, Commit: testCommit, Name: "x"})}, {"snapshot", good}, zipPart}, http.StatusBadRequest},
	} {
		a := newAPIEnv(t)
		id := a.enqueue(t)
		taken := a.take(t)

		resp, _ := a.result(t, id, taken.Lease, tc.parts...)

		if resp.StatusCode != tc.status {
			t.Errorf("%s: want %d, got %d", tc.why, tc.status, resp.StatusCode)
		}

		if job := a.state(t, id); job.State != StateFailed || job.ErrorCode != CodeBuilderError {
			t.Errorf("%s: the job must fail with builder error: %+v", tc.why, job)
		}

		if entries, _ := os.ReadDir(filepath.Join(a.dir, tempFolder)); len(entries) != 0 {
			t.Errorf("%s: no upload file may stay behind: %v", tc.why, entries)
		}
	}
}

// A plugin with a backend has three archives, each in its own part, stored under names the service chose.
func TestTheArchivesOfAPluginWithABackendAreStoredOneEachByTarget(t *testing.T) {
	a := newAPIEnv(t)
	id := a.enqueue(t)
	taken := a.take(t)
	snap := tarOf(t, entryT{name: "a", body: "x"})

	resp, text := a.result(t, id, taken.Lease, meta(t, okMeta()), part{"snapshot", snap},
		part{"archive-aarch64", []byte("arm")}, part{"archive-mips", []byte("big")}, part{"archive-mipsel", []byte("little")}, entryPart)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("result: %d %s", resp.StatusCode, text)
	}

	archives, err := a.svc.Archives(context.Background(), id)
	if err != nil || len(archives) != 3 || archives[0].Target != "aarch64" || archives[1].Target != "mips" || archives[2].Target != "mipsel" {
		t.Fatalf("archives: %+v %v", archives, err)
	}

	for target, want := range map[string]string{"aarch64": "arm", "mips": "big", "mipsel": "little"} {
		f, openErr := a.svc.Open(context.Background(), id, ArchiveFile(target))

		if openErr != nil {
			t.Fatal(openErr)
		}

		got, _ := io.ReadAll(f)

		_ = f.Close()

		if string(got) != want {
			t.Errorf("%s holds %q", target, got)
		}
	}

	// The plain archive is not there for a plugin with a backend, also when a file of that name is (the file of an attempt
	// that did not finish stays behind), and a name that is no archive is not a file.
	if err = os.WriteFile(a.svc.path(id, string(ArchiveFile(""))), []byte("stray"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, file := range []File{ArchiveFile(""), File("archive-armv7.zip"), File("archive-mips.zip/../../x")} {
		if _, err = a.svc.Open(context.Background(), id, file); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", file, err)
		}
	}

	if job := a.state(t, id); job.PluginName != "ping-widget" || job.PluginVersion != "1.0.0" {
		t.Fatalf("job: %+v", job)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()

	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

func TestAResultBodyOverTheWholeCapIsCut(t *testing.T) {
	a := newAPIEnv(t)
	id := a.enqueue(t)
	taken := a.take(t)

	huge := bytes.Repeat([]byte("x"), 8<<20)
	resp, _ := a.result(t, id, taken.Lease, meta(t, okMeta()), part{"snapshot", huge})

	if resp.StatusCode != http.StatusRequestEntityTooLarge && resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a body over the cap must be refused, got %d", resp.StatusCode)
	}

	if job := a.state(t, id); job.State == StateSucceeded {
		t.Fatalf("a body over the cap must not succeed: %+v", job)
	}
}

func TestAResultForALostLeaseIsRefusedBeforeItsBodyIsRead(t *testing.T) {
	a := newAPIEnv(t)
	id := a.enqueue(t)
	taken := a.take(t)

	a.clock.Advance(5 * time.Minute)

	// A body that is no multipart at all: read, it would be "bad-request" (400); the lease says 409 first.
	resp, _ := a.do(t, "POST", fmt.Sprintf("/v1/jobs/%d/result", id), taken.Lease, strings.NewReader("not a form"),
		map[string]string{"Content-Type": "text/plain"})

	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("want 409 before the body is read, got %d", resp.StatusCode)
	}
}

// One upload runs at a time: a second result call, with a good lease, is refused before its body is read, and the
// first one is not harmed by it.
func TestOnlyOneResultUploadRunsAtATime(t *testing.T) {
	a := newAPIEnv(t)
	id := a.enqueue(t)
	taken := a.take(t)

	pr, pw := io.Pipe()
	form := multipart.NewWriter(pw)
	first := make(chan *http.Response, 1)

	go func() {
		req, _ := http.NewRequest("POST", fmt.Sprintf("%s/v1/jobs/%d/result", a.srv.URL, id), pr)

		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set(LeaseHeader, taken.Lease)
		req.Header.Set("Content-Type", form.FormDataContentType())

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			first <- nil

			return
		}

		first <- resp
	}()

	// The first upload is running when the handler holds the slot.
	for i := 0; len(a.api.slot) == 0; i++ {
		if i > 2000 {
			t.Fatal("the first upload never started")
		}

		time.Sleep(time.Millisecond)
	}

	resp, body := a.result(t, id, taken.Lease, meta(t, okMeta()), part{"snapshot", tarOf(t, entryT{name: "b", body: "y"})}, zipPart, entryPart)

	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("a second upload: %d %s", resp.StatusCode, body)
	}

	// The first one goes on and ends well.
	raw, _ := json.Marshal(okMeta())
	mw, _ := form.CreateFormField("meta")

	_, _ = mw.Write(raw)

	sw, _ := form.CreateFormField("snapshot")

	_, _ = sw.Write(tarOf(t, entryT{name: "a", body: "x"}))

	aw, _ := form.CreateFormField("archive")

	_, _ = aw.Write(zipPart.data)

	ew, _ := form.CreateFormField("entry")

	_, _ = ew.Write(entryPart.data)

	_ = form.Close()
	_ = pw.Close()

	got := <-first

	if got == nil || got.StatusCode != http.StatusOK {
		t.Fatalf("the first upload: %+v", got)
	}

	_ = got.Body.Close()

	if len(a.api.slot) != 0 {
		t.Fatal("the slot must be free after the upload")
	}
}

func TestThePreviousSnapshotIsGivenToTheLeaseHolderOnly(t *testing.T) {
	a := newAPIEnv(t)
	first := a.enqueue(t)
	taken := a.take(t)
	snap := tarOf(t, entryT{name: "a", body: "x"})

	if resp, text := a.result(t, first, taken.Lease, meta(t, okMeta()), part{"snapshot", snap}, zipPart, entryPart); resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, text)
	}

	second, err := a.svc.Enqueue(context.Background(), Request{SourceURL: testURL, Tag: "v2", PreviousJobID: first})
	if err != nil {
		t.Fatal(err)
	}

	taken = a.take(t)
	path := fmt.Sprintf("/v1/jobs/%d/previous", second)

	if resp, _ := a.do(t, "GET", path, strings.Repeat("a", 64), nil, nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("another lease must not read it: %d", resp.StatusCode)
	}

	resp, body := a.do(t, "GET", path, taken.Lease, nil, nil)

	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Mndw-Sha256") != taken.Job.Previous.SHA256 || int64(len(body)) != taken.Job.Previous.Size {
		t.Fatalf("previous: %d %q", resp.StatusCode, resp.Header)
	}

	// The first job has nothing before it.
	other := a.enqueue(t)
	otherLease := a.take(t)

	if resp, _ = a.do(t, "GET", fmt.Sprintf("/v1/jobs/%d/previous", other), otherLease.Lease, nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a job with no previous snapshot: %d", resp.StatusCode)
	}
}

func TestListenMakesAPrivateSocketAndReplacesOnlyASocket(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "run", "jobs.sock")

	ln, err := Listen(socket, "")
	if err != nil {
		t.Fatal(err)
	}

	info, err := os.Lstat(socket)
	if err != nil || info.Mode().Perm() != 0o600 || info.Mode().Type() != os.ModeSocket {
		t.Fatalf("the socket must be private: %v %v", info, err)
	}

	// A call over the socket itself.
	e := newEnv(t)
	api, _ := NewAPI(e.svc, testToken, slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := &http.Server{Handler: api.Handler(), ReadHeaderTimeout: time.Second}

	go func() { _ = srv.Serve(ln) }()

	defer func() { _ = srv.Close() }()

	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}

	req, _ := http.NewRequest("POST", "http://builder/v1/take", nil)

	req.Header.Set("Authorization", "Bearer "+testToken)

	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("over the socket: %d", resp.StatusCode)
	}

	// A leftover socket of a stopped service is replaced.
	_ = srv.Close()

	stale, err := net.Listen("unix", filepath.Join(dir, "stale.sock"))
	if err != nil {
		t.Fatal(err)
	}

	stale.(*net.UnixListener).SetUnlinkOnClose(false)

	_ = stale.Close()

	again, err := Listen(filepath.Join(dir, "stale.sock"), "")
	if err != nil {
		t.Fatalf("a stale socket is replaced: %v", err)
	}

	_ = again.Close()

	// Anything else at the path is left alone.
	file := filepath.Join(dir, "precious")

	if err = os.WriteFile(file, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err = Listen(file, ""); err == nil {
		t.Fatal("a file that is not a socket must not be removed")
	}

	if data, _ := os.ReadFile(file); string(data) != "keep" {
		t.Fatal("the file must be untouched")
	}

	if _, err = Listen("relative.sock", ""); err == nil {
		t.Fatal("a relative path must be refused")
	}

	if _, err = Listen(filepath.Join(dir, "g.sock"), "no-such-group-xyz"); err == nil {
		t.Fatal("an unknown group must be refused")
	}
}
