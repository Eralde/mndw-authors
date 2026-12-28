package accounts

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Deleting an account takes its submissions and the builds they own: rows, logs, archives, also a build that is running.
// A build nobody owns (one an operator queued) and the builds of others stay.
func TestAccountDeletePurgesItsBuildsAndLeavesOthers(t *testing.T) {
	env, _ := newEnv(t, testOptions{})

	newAuthor(t, env, "builder@example.org", "Builder", "builder")
	newAuthor(t, env, "neighbor@example.org", "Neighbor", "neighbor")

	mine := int64(queryCount(t, env, "SELECT id FROM accounts WHERE author_id = ?", "builder"))
	neighbor := int64(queryCount(t, env, "SELECT id FROM accounts WHERE author_id = ?", "neighbor"))
	jobsDir := filepath.Join(t.TempDir(), "jobs")
	now := env.Clock.Now().UnixMicro()
	db := env.Store.DB()

	exec := func(query string, args ...any) {
		t.Helper()

		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}

	for _, job := range []struct{ state, code string }{
		{"succeeded", ""}, {"running", ""}, {"failed", "build-failed"}, {"succeeded", ""}, {"succeeded", ""},
	} {
		exec(
			`INSERT INTO build_jobs (state, source_url, tag, folder, created_at, attempts, error_code, lease_hash, lease_expires_at)
			VALUES (?, 'https://git.example.org/ping', 'v1', 'p', ?, 1, ?, CASE ? WHEN 'running' THEN ? END, CASE ? WHEN 'running' THEN ? END)`,
			job.state, now, job.code, job.state, strings.Repeat("a", 64), job.state, now+1_000_000,
		)
	}

	for id := 1; id <= 5; id++ {
		dir := filepath.Join(jobsDir, string(rune('0'+id)))

		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(dir, "log.txt"), []byte("text"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	exec("INSERT INTO build_archives (job_id, target, size, sha256) VALUES (1, 'mips', 5, ?)", strings.Repeat("c", 64))

	// Jobs 1 to 3 are mine (the second one is running), 4 is a neighbor's, 5 belongs to nobody.
	for i, owner := range []int64{mine, mine, mine, neighbor} {
		exec(
			`INSERT INTO plugin_submissions (account_id, plugin_name, source_url, folder, license, tag, lang, job_id, created_at)
			VALUES (?, 'ping-widget', 'https://git.example.org/ping', 'p', 'MIT', 'v1', 'en', ?, ?)`,
			owner, i+1, now,
		)
	}

	management := newManagementForTest(env)

	management.jobs = jobsDir

	_, export, err := management.ExportAccount(t.Context(), "builder")
	if err != nil || bytes.Count(export, []byte(`"build_job_id"`)) != 3 || !bytes.Contains(export, []byte(`"target": "mips"`)) {
		t.Fatalf("the export lists the three builds with the archive: %v %s", err, export)
	}

	if bytes.Contains(export, []byte(strings.Repeat("a", 64))) {
		t.Fatalf("the export holds the lease hash: %s", export)
	}

	if _, err = management.DeleteAccount(t.Context(), "builder"); err != nil {
		t.Fatal(err)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM build_jobs WHERE id IN (1, 2, 3)"); got != 0 {
		t.Errorf("my jobs, also the running one, are gone: %d", got)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM build_jobs WHERE id IN (4, 5)"); got != 2 {
		t.Errorf("the neighbor's and the operator's jobs stay: %d", got)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM build_archives"); got != 0 {
		t.Errorf("the archives go with the job: %d", got)
	}

	if got := queryCount(t, env, "SELECT COUNT(*) FROM plugin_submissions WHERE account_id = ?", mine); got != 0 {
		t.Errorf("the submissions are gone: %d", got)
	}

	for id, want := range map[string]bool{"1": false, "2": false, "3": false, "4": true, "5": true} {
		_, statErr := os.Stat(filepath.Join(jobsDir, id))

		if (statErr == nil) != want {
			t.Errorf("folder of job %s: present %t, want %t", id, statErr == nil, want)
		}
	}
}
