package builder

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eralde/mndw-authors/internal/builder/egress"
	"github.com/eralde/mndw-authors/internal/jobs"
)

// fetchOnly stops a job after the fetch stage: the dependency stage needs pnpm and Go of the build image.
func fetchOnly(h *hostRunner) {
	h.replace = func(_ context.Context, spec Spec) (int, error, bool) {
		if strings.Contains(spec.Name, "-dependencies-") {
			return 0, nil, true
		}

		return 0, nil, false
	}
}

func TestFetchRecordsCommitAndSnapshot(t *testing.T) {
	repo := newRepo(t)

	repo.write("plugin/manifest.json", "{}\n")
	repo.write("plugin/src/index.js", "export {}\n")

	commit := repo.commit("one")

	git(t, repo.dir, "tag", "-a", "-m", "v1", "v1.0.0")

	h, b := newHost(t)

	fetchOnly(h)

	rep := &fakeReporter{}
	code, out := failureCode(t, b, jobOf(repo, "v1.0.0", "plugin"), rep)

	if code != jobs.CodeNone {
		t.Fatalf("code = %q, want success; log: %s", code, rep.log.String())
	}

	if out.Commit != commit || len(rep.commits) != 1 || rep.commits[0] != commit {
		t.Fatalf("commit = %q (reported %v), want %q once", out.Commit, rep.commits, commit)
	}

	// The container's user is not the builder's: a file it reads must be readable by others.
	for _, path := range []string{out.SnapshotPath, filepath.Join(b.scriptsDir, "fetch.sh"), b.scriptsDir} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm()&0o044 != 0o044 {
			t.Fatalf("%s is not readable by others: %v %v", path, info, err)
		}
	}

	files := readTar(t, out.SnapshotPath)

	if files["plugin/manifest.json"] != "{}\n" {
		t.Fatalf("snapshot = %v", files)
	}

	if len(rep.stages) < 3 || rep.stages[0] != jobs.StageResolving || rep.stages[1] != jobs.StageFetching {
		t.Fatalf("stages = %v", rep.stages)
	}
}

func TestFetchTagFailures(t *testing.T) {
	setup := func(t *testing.T) *testRepo {
		t.Helper()

		repo := newRepo(t)

		repo.write("a.txt", "a\n")
		repo.commit("one")

		return repo
	}

	t.Run("missing tag", func(t *testing.T) {
		repo := setup(t)
		_, b := newHost(t)

		code, _ := failureCode(t, b, jobOf(repo, "v9", ""), &fakeReporter{})

		if code != jobs.CodeTagNotFound {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("tag of a tag", func(t *testing.T) {
		repo := setup(t)

		git(t, repo.dir, "tag", "-a", "-m", "inner", "inner")
		git(t, repo.dir, "tag", "-a", "-m", "outer", "outer", "inner")

		_, b := newHost(t)

		code, _ := failureCode(t, b, jobOf(repo, "outer", ""), &fakeReporter{})

		// resolve peels fully and finds the commit; the fetch stage refuses what is not one step from a commit.
		if code != jobs.CodeTagNotCommit {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("tag of a tree", func(t *testing.T) {
		repo := setup(t)

		tree := git(t, repo.dir, "rev-parse", "HEAD^{tree}")

		git(t, repo.dir, "tag", "-a", "-m", "tree", "treetag", tree)

		_, b := newHost(t)

		code, _ := failureCode(t, b, jobOf(repo, "treetag", ""), &fakeReporter{})

		if code != jobs.CodeTagNotCommit {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("moving tag", func(t *testing.T) {
		repo := setup(t)

		git(t, repo.dir, "tag", "v1")

		h, b := newHost(t)

		h.after = map[string]func(){"-resolve-": func() {
			repo.write("b.txt", "b\n")
			repo.commit("two")
			git(t, repo.dir, "tag", "-f", "v1")
		}}

		code, _ := failureCode(t, b, jobOf(repo, "v1", ""), &fakeReporter{})

		if code != jobs.CodeTagMoved {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("branch with the tag's name", func(t *testing.T) {
		repo := setup(t)

		git(t, repo.dir, "tag", "v1")

		tagged := git(t, repo.dir, "rev-parse", "HEAD")

		git(t, repo.dir, "checkout", "-q", "-b", "other")
		repo.write("b.txt", "b\n")
		repo.commit("two")
		git(t, repo.dir, "branch", "-f", "v1", "HEAD")

		h, b := newHost(t)

		fetchOnly(h)

		code, out := failureCode(t, b, jobOf(repo, "v1", ""), &fakeReporter{})

		if code != jobs.CodeNone || out.Commit != tagged {
			t.Fatalf("code = %q commit = %v, want the tag's commit %s", code, out, tagged)
		}

		if _, has := readTar(t, out.SnapshotPath)["b.txt"]; has {
			t.Fatal("the branch's file is in the snapshot")
		}
	})
}

func TestFetchIgnoresAttributesOfTheRepository(t *testing.T) {
	repo := newRepo(t)

	repo.write(".gitattributes", "secret.txt export-ignore\nid.txt export-subst\ncrlf.txt text eol=crlf\n*.dat filter=evil\n[attr]x export-ignore\nmacro.txt x\n")
	repo.write("secret.txt", "kept\n")
	repo.write("id.txt", "$Format:%H$\n")
	repo.write("crlf.txt", "a\nb\n")
	repo.write("macro.txt", "kept too\n")
	repo.commit("one")

	git(t, repo.dir, "tag", "v1")

	h, b := newHost(t)

	fetchOnly(h)

	code, out := failureCode(t, b, jobOf(repo, "v1", ""), &fakeReporter{})

	if code != jobs.CodeNone {
		t.Fatalf("code = %q", code)
	}

	files := readTar(t, out.SnapshotPath)

	if files["secret.txt"] != "kept\n" || files["macro.txt"] != "kept too\n" {
		t.Fatalf("export-ignore dropped a file: %v", files)
	}

	if files["id.txt"] != "$Format:%H$\n" {
		t.Fatalf("export-subst rewrote a file: %q", files["id.txt"])
	}

	if files["crlf.txt"] != "a\nb\n" {
		t.Fatalf("eol rewrote a file: %q", files["crlf.txt"])
	}
}

func TestFetchSnapshotRules(t *testing.T) {
	t.Run("a link that leaves the tree", func(t *testing.T) {
		repo := newRepo(t)

		repo.write("plugin/a.txt", "a\n")

		if err := os.Symlink("../../../etc/passwd", filepath.Join(repo.dir, "plugin/link")); err != nil {
			t.Fatal(err)
		}

		repo.commit("one")
		git(t, repo.dir, "tag", "v1")

		h, b := newHost(t)

		fetchOnly(h)

		code, _ := failureCode(t, b, jobOf(repo, "v1", "plugin"), &fakeReporter{})

		if code != jobs.CodeSourceInvalid {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("names that differ by case", func(t *testing.T) {
		repo := newRepo(t)

		repo.write("a/Readme", "1\n")
		repo.write("a/readme", "2\n")
		repo.commit("one")
		git(t, repo.dir, "tag", "v1")

		h, b := newHost(t)

		fetchOnly(h)

		code, _ := failureCode(t, b, jobOf(repo, "v1", "a"), &fakeReporter{})

		if code != jobs.CodeSourceInvalid {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("a committed node_modules", func(t *testing.T) {
		repo := newRepo(t)

		repo.write("plugin/package.json", "{}\n")
		repo.write("plugin/Node_Modules/left-pad/index.js", "x\n")
		repo.commit("one")
		git(t, repo.dir, "tag", "v1")

		h, b := newHost(t)

		fetchOnly(h)

		code, _ := failureCode(t, b, jobOf(repo, "v1", "plugin"), &fakeReporter{})

		if code != jobs.CodeSourceInvalid {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("a folder that is not in the sources", func(t *testing.T) {
		repo := newRepo(t)

		repo.write("a.txt", "a\n")
		repo.commit("one")
		git(t, repo.dir, "tag", "v1")

		h, b := newHost(t)

		fetchOnly(h)

		code, _ := failureCode(t, b, jobOf(repo, "v1", "plugin"), &fakeReporter{})

		if code != jobs.CodeFolderNotFound {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("a folder that is a file", func(t *testing.T) {
		repo := newRepo(t)

		repo.write("plugin", "file\n")
		repo.commit("one")
		git(t, repo.dir, "tag", "v1")

		h, b := newHost(t)

		fetchOnly(h)

		code, _ := failureCode(t, b, jobOf(repo, "v1", "plugin"), &fakeReporter{})

		if code != jobs.CodeFolderNotFound {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("sources over the byte cap", func(t *testing.T) {
		repo := newRepo(t)

		repo.write("big.bin", strings.Repeat("x", 80<<10))
		repo.commit("one")
		git(t, repo.dir, "tag", "v1")

		h, b := newHost(t)

		fetchOnly(h)

		code, _ := failureCode(t, b, jobOf(repo, "v1", ""), &fakeReporter{})

		if code != jobs.CodeSourceTooLarge {
			t.Fatalf("code = %q", code)
		}
	})
}

func TestFetchArgumentsAreNeverOptions(t *testing.T) {
	_, b := newHost(t)

	// The service and the builder both refuse an address that starts like an option; this stands for one that got past.
	mark := filepath.Join(t.TempDir(), "never")
	option := "--upload-pack=touch " + mark
	commit := strings.Repeat("a", 40)

	for name, args := range map[string][]string{
		"resolve, address": {"resolve.sh", option, "v1"},
		"fetch, address":   {"fetch.sh", option, "v1", commit},
		"resolve, tag":     {"resolve.sh", "file:///nonexistent", option},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command("sh", append([]string{filepath.Join(b.scriptsDir, args[0])}, args[1:]...)...)

			cmd.Env = append(gitEnv(t.TempDir()), "TMPDIR="+t.TempDir(), "MNDW_WORK="+t.TempDir(),
				"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=protocol.file.allow", "GIT_CONFIG_VALUE_0=always")

			_ = cmd.Run()

			if _, err := os.Stat(mark); err == nil {
				t.Fatal("an option of git ran a program")
			}
		})
	}
}

// The Git of every fetch stage is configured from the environment alone: nothing of the system or the user is read,
// and the one protocol is https (file only in a development run).
func TestGitConfigIsClosed(t *testing.T) {
	has := func(pairs [][2]string, key, value string) bool {
		for _, pair := range pairs {
			if pair[0] == key && pair[1] == value {
				return true
			}
		}

		return false
	}

	prod := gitConfig(false)

	for key, value := range map[string]string{
		"protocol.allow":          "never",
		"protocol.https.allow":    "always",
		"core.hooksPath":          "/dev/null",
		"transfer.fsckObjects":    "true",
		"fetch.fsckObjects":       "true",
		"fetch.recurseSubmodules": "false",
		"submodule.recurse":       "false",
		"credential.helper":       "",
		"http.followRedirects":    "initial",
	} {
		if !has(prod, key, value) {
			t.Errorf("no %s=%q in the Git configuration", key, value)
		}
	}

	if has(prod, "protocol.file.allow", "always") {
		t.Error("a production fetch allows the file protocol")
	}

	if !has(gitConfig(true), "protocol.file.allow", "always") {
		t.Error("a development fetch does not allow the file protocol")
	}

	run := &jobRun{b: &Builder{opts: Options{}}}

	env := run.baseEnv()

	for name, want := range map[string]string{
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   "/dev/null",
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_ATTR_NOSYSTEM":   "1",
	} {
		if env[name] != want {
			t.Errorf("%s = %q, want %q", name, env[name], want)
		}
	}
}

func TestRunRefusesALocalSourceWithoutDev(t *testing.T) {
	repo := newRepo(t)

	h := &hostRunner{t: t}
	b := newTestBuilder(t, h, false)

	h.scripts = b.scriptsDir

	code, _ := failureCode(t, b, jobOf(repo, "v1", ""), &fakeReporter{})

	if code != jobs.CodeSourceInvalid {
		t.Fatalf("code = %q", code)
	}

	if len(h.calls()) != 0 {
		t.Fatal("a container ran for a file:// source without --dev")
	}
}

func TestRunRefusesBadFieldsBeforeAnyContainer(t *testing.T) {
	for name, spec := range map[string]jobs.Spec{
		"option-like tag":    {ID: 1, SourceURL: "https://github.com/a/b", Tag: "--upload-pack=x", Limits: testLimits},
		"folder with ..":     {ID: 1, SourceURL: "https://github.com/a/b", Tag: "v1", Folder: "../x", Limits: testLimits},
		"address with port":  {ID: 1, SourceURL: "https://github.com:22/a/b", Tag: "v1", Limits: testLimits},
		"address, user info": {ID: 1, SourceURL: "https://u@github.com/a/b", Tag: "v1", Limits: testLimits},
	} {
		t.Run(name, func(t *testing.T) {
			h := &hostRunner{t: t}
			b := newTestBuilder(t, h, false)

			h.scripts = b.scriptsDir

			out, err := b.Run(context.Background(), spec, &fakeReporter{})

			if out != nil || err == nil || len(h.calls()) != 0 {
				t.Fatalf("out=%v err=%v calls=%d", out, err, len(h.calls()))
			}
		})
	}
}

// A read that failed while the proxy turned a request away is "host not allowed" (a redirect to another host, a name
// that leads to a forbidden address); one that failed with no refusal is only "source unavailable".
func TestARefusalOfTheProxyNamesTheHost(t *testing.T) {
	run := &jobRun{}
	table := map[int]jobs.Code{exitUnavailable: jobs.CodeSourceUnavailable, exitNoRoom: jobs.CodeSourceTooLarge}

	for name, tc := range map[string]struct {
		code  int
		stats egress.Stats
		want  jobs.Code
	}{
		"no refusal":                  {exitUnavailable, egress.Stats{}, jobs.CodeSourceUnavailable},
		"refused name":                {exitUnavailable, egress.Stats{RefusedHost: 1}, jobs.CodeHostNotAllowed},
		"refused address":             {exitUnavailable, egress.Stats{RefusedAddress: 1}, jobs.CodeHostNotAllowed},
		"refused port":                {exitUnavailable, egress.Stats{RefusedPort: 1}, jobs.CodeHostNotAllowed},
		"a specific answer stays":     {exitNoRoom, egress.Stats{RefusedHost: 1}, jobs.CodeSourceTooLarge},
		"an unknown exit, no refusal": {99, egress.Stats{}, jobs.CodeSourceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			err := run.mapExit(tc.code, tc.stats, table, jobs.CodeSourceUnavailable)

			var failure *Failure

			if !errors.As(err, &failure) || failure.Code != tc.want {
				t.Fatalf("err = %v, want code %q", err, tc.want)
			}
		})
	}

	if err := run.mapExit(0, egress.Stats{RefusedHost: 3}, table, jobs.CodeSourceUnavailable); err != nil {
		t.Fatalf("a run that ended well is no failure: %v", err)
	}
}

// A builder that was killed leaves the folders of its jobs and its egress sockets; the next start removes those, by
// their exact form, and nothing else.
func TestAStartRemovesWhatAKilledRunLeft(t *testing.T) {
	work := filepath.Join(t.TempDir(), "work")
	sockets := t.TempDir()

	mk := func(path string, folder bool) {
		t.Helper()

		var err error

		if folder {
			err = os.MkdirAll(filepath.Join(path, "inner"), 0o700)
		} else {
			err = os.WriteFile(path, []byte("x"), 0o600)
		}

		if err != nil {
			t.Fatal(err)
		}
	}

	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}

	mine := []string{filepath.Join(work, "job-12"), filepath.Join(work, "job-7")}
	foreign := []string{
		filepath.Join(work, "job-x"), filepath.Join(work, "jobs"), filepath.Join(work, "my-job-1"),
		filepath.Join(work, "notes.txt"),
	}

	for _, p := range append(append([]string{}, mine...), foreign[:3]...) {
		mk(p, true)
	}

	mk(foreign[3], false)

	mySockets := []string{filepath.Join(sockets, "e0123abcd.sock"), filepath.Join(sockets, "eaaaabbbb.sock")}
	foreignSockets := []string{filepath.Join(sockets, "keep.sock"), filepath.Join(sockets, "eABCDEFGH.sock"), filepath.Join(sockets, "e12.sock")}

	for _, p := range append(append([]string{}, mySockets...), foreignSockets...) {
		mk(p, false)
	}

	mk(filepath.Join(sockets, "e11112222.sock.d"), true)

	if _, err := New(Options{
		WorkDir: work, SocketDir: sockets, Image: "i", Executable: "/bin/true", Runner: &hostRunner{t: t}, Logger: newTestLogger(),
	}); err != nil {
		t.Fatal(err)
	}

	for _, p := range append(mine, mySockets...) {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is a leftover and must go: %v", filepath.Base(p), err)
		}
	}

	for _, p := range append(foreign[:3], append(foreignSockets, foreign[3], filepath.Join(sockets, "e11112222.sock.d"))...) {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s is not the builder's and must stay: %v", filepath.Base(p), err)
		}
	}
}
