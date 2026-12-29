package review

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/eralde/mndw-authors/internal/web"
	"github.com/eralde/mndw-authors/internal/web/webtest"
)

func TestADownloadIsAnAttachmentWithANameOfOurOwn(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	id := e.submission(t, subSpec{
		Tag: "../../evil\"name",
		Job: e.job(t, jobSpec{
			Log: "the log", Patch: "the patch", Lock: "the lock", Snapshot: "the snapshot",
			Archives: map[string]string{"aarch64": "zip-a", "": "zip-any"},
		}),
	})

	for _, row := range []struct {
		name, body, mime, file string
	}{
		{"patch", "the patch", "text/plain; charset=utf-8", "submission-%d-patch.diff"},
		{"lockfiles", "the lock", "text/plain; charset=utf-8", "submission-%d-lockfiles.diff"},
		{"log", "the log", "text/plain; charset=utf-8", "submission-%d-log.txt"},
		{"snapshot", "the snapshot", "application/octet-stream", "submission-%d-snapshot.tar"},
		{"archive-aarch64", "zip-a", "application/zip", "submission-%d-archive-aarch64.zip"},
		{"archive", "zip-any", "application/zip", "submission-%d-archive.zip"},
	} {
		resp, body := e.get(t, fmt.Sprintf("/admin/submissions/%d/files/%s", id, row.name))

		if resp.StatusCode != http.StatusOK || body != row.body {
			t.Errorf("%s: status %d, body %q", row.name, resp.StatusCode, body)
		}

		want := map[string]string{
			"Content-Type":           row.mime,
			"Content-Disposition":    fmt.Sprintf(`attachment; filename=`+row.file, id),
			"X-Content-Type-Options": "nosniff",
			"Content-Length":         strconv.Itoa(len(row.body)),
		}

		for header, value := range want {
			if got := resp.Header.Get(header); got != value {
				t.Errorf("%s: %s = %q, want %q", row.name, header, got, value)
			}
		}
	}
}

func TestOnlyAFileTheRecordNamesIsGivenOut(t *testing.T) {
	e := newEnv(t, webtest.WithAccount(admin))

	e.account(t, 2, "Alice")

	// The job was not diffed and has an archive row for one target only: files that lie in its folder beyond that are
	// left from something else.
	job := e.job(t, jobSpec{Log: "log", Snapshot: "tar", Archives: map[string]string{"aarch64": "zip"}})
	folder := filepath.Join(e.dir, strconv.FormatInt(job, 10))

	for _, name := range []string{"patch.diff", "lockfiles.diff", "archive-mips.zip", "archive.zip", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(folder, name), []byte("stray"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	id := e.submission(t, subSpec{Job: job})
	canceled := e.submission(t, subSpec{Outcome: "canceled", Job: e.job(t, jobSpec{Log: "log"})})
	decided := e.submission(t, subSpec{CheckState: "approved", Outcome: "approved", Job: e.job(t, jobSpec{Log: "log"})})

	for _, row := range []struct {
		path string
		want int
	}{
		{fmt.Sprintf("/admin/submissions/%d/files/log", id), http.StatusOK},
		{fmt.Sprintf("/admin/submissions/%d/files/patch", id), http.StatusNotFound},
		{fmt.Sprintf("/admin/submissions/%d/files/lockfiles", id), http.StatusNotFound},
		{fmt.Sprintf("/admin/submissions/%d/files/archive-mips", id), http.StatusNotFound},
		{fmt.Sprintf("/admin/submissions/%d/files/archive", id), http.StatusNotFound},
		{fmt.Sprintf("/admin/submissions/%d/files/archive-riscv", id), http.StatusNotFound},
		{fmt.Sprintf("/admin/submissions/%d/files/notes.txt", id), http.StatusNotFound},
		{fmt.Sprintf("/admin/submissions/%d/files/..%%2f..%%2fetc%%2fpasswd", id), http.StatusNotFound},
		{fmt.Sprintf("/admin/submissions/%d/files/log.txt", id), http.StatusNotFound},
		{fmt.Sprintf("/admin/submissions/%d/files/log", canceled), http.StatusNotFound},
		{fmt.Sprintf("/admin/submissions/%d/files/log", decided), http.StatusNotFound},
		{fmt.Sprintf("/admin/submissions/%d/files/log", id+1000), http.StatusNotFound},
		{"/admin/submissions/x/files/log", http.StatusNotFound},
		{"/admin/submissions/-1/files/log", http.StatusNotFound},
	} {
		if resp, _ := e.get(t, row.path); resp.StatusCode != row.want {
			t.Errorf("%s: status %d, want %d", row.path, resp.StatusCode, row.want)
		}
	}
}

func TestEveryRouteIsForAVerifiedAdministratorOnly(t *testing.T) {
	for _, row := range []struct {
		name    string
		options []webtest.Option
		status  int
	}{
		{"nobody signed in", nil, http.StatusSeeOther},
		{"an author", []webtest.Option{webtest.WithAccount(web.Account{ID: 2})}, http.StatusForbidden},
		{"an administrator without the code", []webtest.Option{webtest.WithAccount(web.Account{ID: 1, Admin: true})}, http.StatusForbidden},
		{"a verified administrator", []webtest.Option{webtest.WithAccount(admin)}, http.StatusOK},
	} {
		t.Run(row.name, func(t *testing.T) {
			e := newEnv(t, row.options...)

			e.account(t, 2, "Alice")

			id := e.submission(t, subSpec{Job: e.job(t, jobSpec{Log: "log"})})

			for _, path := range []string{
				"/admin/submissions",
				fmt.Sprintf("/admin/submissions/%d", id),
				fmt.Sprintf("/admin/submissions/%d/files/log", id),
			} {
				resp, body := e.get(t, path)

				if resp.StatusCode != row.status {
					t.Errorf("%s: status %d, want %d", path, resp.StatusCode, row.status)
				}

				if row.status != http.StatusOK && (resp.Header.Get("Content-Disposition") != "" || body == "log") {
					t.Errorf("%s: a refusal gave out the file", path)
				}

				if row.status == http.StatusSeeOther && resp.Header.Get("Location") != "/login" {
					t.Errorf("%s: redirect to %q", path, resp.Header.Get("Location"))
				}
			}
		})
	}
}
