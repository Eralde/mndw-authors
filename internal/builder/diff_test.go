package builder

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eralde/mndw-authors/internal/jobs"
)

// snapshotOf commits the files of one repository state and returns its tar, as the builder keeps it.
func snapshotOf(t *testing.T, b *Builder, h *hostRunner, repo *testRepo, tag string) *Output {
	t.Helper()

	fetchOnly(h)

	repo.commit("snapshot " + tag)
	git(t, repo.dir, "tag", tag)

	code, out := failureCode(t, b, jobOf(repo, tag, ""), &fakeReporter{})

	if code != jobs.CodeNone {
		t.Fatalf("snapshot of %s: %q", tag, code)
	}

	return out
}

func diffOf(t *testing.T, h *hostRunner, b *Builder, old, now *Output, limits jobs.Limits) (*Diff, jobs.Code) {
	t.Helper()

	h.replace = nil

	return diffBetween(t, b, old, now, limits)
}

// diffBetween runs the diff stage of the builder's own runner on two snapshots.
func diffBetween(t *testing.T, b *Builder, old, now *Output, limits jobs.Limits) (*Diff, jobs.Code) {
	t.Helper()

	data, err := os.ReadFile(old.SnapshotPath)
	if err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256(data)
	rep := &fakeReporter{previous: data, size: int64(len(data)), sum: hex.EncodeToString(sum[:])}

	run := &jobRun{
		b:      b,
		spec:   jobs.Spec{ID: 2, Limits: limits, Previous: &jobs.Blob{Size: rep.size, SHA256: rep.sum}},
		rep:    rep,
		dir:    t.TempDir(),
		out:    &Output{SnapshotPath: now.SnapshotPath},
		folder: "",
	}

	err = run.diff(context.Background())
	if err != nil {
		var failure *Failure

		if f, ok := err.(*Failure); ok { //nolint:errorlint // the stage returns it directly
			failure = f
		}

		if failure == nil {
			t.Fatalf("diff: %v", err)
		}

		return nil, failure.Code
	}

	return run.out.Diff, jobs.CodeNone
}

func TestDiffStage(t *testing.T) {
	repo := newRepo(t)

	repo.write("a.txt", "one\n")
	repo.write("pnpm-lock.yaml", "lock: 1\n")
	repo.write("go.mod", "module x\n")

	h, b := newHost(t)
	old := snapshotOf(t, b, h, repo, "v1")

	repo.write("a.txt", "two\n")
	repo.write("pnpm-lock.yaml", "lock: 2\n")
	repo.write("new.txt", "new\n")
	repo.commit("two")

	now := snapshotOf(t, b, h, repo, "v2")
	diff, code := diffOf(t, h, b, old, now, testLimits)

	if code != jobs.CodeNone {
		t.Fatalf("code = %q", code)
	}

	patch, locks := string(diff.Patch), string(diff.Locks)

	if !strings.Contains(patch, "-one") || !strings.Contains(patch, "+two") || !strings.Contains(patch, "new.txt") {
		t.Fatalf("patch = %q", patch)
	}

	if strings.Contains(patch, "lock:") || !strings.Contains(locks, "+lock: 2") || strings.Contains(locks, "a.txt") {
		t.Fatalf("lockfiles are not separate: patch %q locks %q", patch, locks)
	}

	if diff.PatchTruncated || diff.LocksTruncated {
		t.Fatal("a small difference is marked cut")
	}
}

func TestDiffAttributesCannotHideAChange(t *testing.T) {
	repo := newRepo(t)

	repo.write(".gitattributes", "*.js -diff\n*.min binary\n")
	repo.write("a.js", "one\n")

	h, b := newHost(t)
	old := snapshotOf(t, b, h, repo, "v1")

	repo.write("a.js", "two\n")
	repo.commit("two")

	now := snapshotOf(t, b, h, repo, "v2")
	diff, _ := diffOf(t, h, b, old, now, testLimits)

	if !strings.Contains(string(diff.Patch), "+two") {
		t.Fatalf("a -diff attribute hid a change: %q", diff.Patch)
	}
}

func TestDiffCapIsVisible(t *testing.T) {
	repo := newRepo(t)

	repo.write("a.txt", "x\n")

	h, b := newHost(t)
	old := snapshotOf(t, b, h, repo, "v1")

	repo.write("a.txt", strings.Repeat("y\n", 3000))
	repo.commit("two")

	now := snapshotOf(t, b, h, repo, "v2")
	diff, _ := diffOf(t, h, b, old, now, testLimits)

	if !diff.PatchTruncated || len(diff.Patch) > int(testLimits.PatchBytes) || len(diff.Patch) == 0 {
		t.Fatalf("cut = %v size = %d, want a cut patch within %d", diff.PatchTruncated, len(diff.Patch), testLimits.PatchBytes)
	}

	if diff.LocksTruncated || len(diff.Locks) != 0 {
		t.Fatal("the lockfile diff is not empty or not clean")
	}
}

func TestDiffBinaryNamesAndLongLines(t *testing.T) {
	repo := newRepo(t)

	repo.write("a.txt", "x\n")

	h, b := newHost(t)
	old := snapshotOf(t, b, h, repo, "v1")

	repo.write("bin.dat", "a\x00b\x00")
	repo.write("long.min.js", strings.Repeat("z", 20000)+"\n")
	repo.write("ansi.txt", "\x1b[31mred\x1b[0m\rtext\u202e\n")
	repo.commit("two")

	now := snapshotOf(t, b, h, repo, "v2")
	diff, code := diffOf(t, h, b, old, now, testLimits)

	if code != jobs.CodeNone {
		t.Fatalf("code = %q", code)
	}

	text := string(diff.Patch)

	for _, bad := range []string{"\x1b", "\r", "\u202e", "\x00"} {
		if strings.Contains(text, bad) {
			t.Fatalf("patch holds %q", bad)
		}
	}
}

// A name with a line break, a terminal code or an invisible character never reaches a difference: the snapshot rules
// refuse it first, so a difference only holds names a person can read.
func TestUnreadableNamesStopAtTheSnapshot(t *testing.T) {
	for name, file := range map[string]string{
		"line break":       "a\nb.txt",
		"terminal code":    "a\x1b[2Jb.txt",
		"right to left":    "a\u202eb.txt",
		"zero width space": "a\u200bb.txt",
		"carriage return":  "a\rb.txt",
	} {
		t.Run(name, func(t *testing.T) {
			repo := newRepo(t)

			repo.write(file, "x\n")
			repo.commit("one")
			git(t, repo.dir, "tag", "v1")

			h, b := newHost(t)

			fetchOnly(h)

			code, _ := failureCode(t, b, jobOf(repo, "v1", ""), &fakeReporter{})

			if code != jobs.CodeSourceInvalid {
				t.Fatalf("code = %q", code)
			}
		})
	}
}

func TestParseDiffRejectsWhatIsNotTheTwoFiles(t *testing.T) {
	build := func(members map[string]string, order []string) []byte {
		var buf bytes.Buffer

		w := tar.NewWriter(&buf)

		for _, name := range order {
			_ = w.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(members[name])), Typeflag: tar.TypeReg})
			_, _ = w.Write([]byte(members[name]))
		}

		_ = w.Close()

		return buf.Bytes()
	}

	good := map[string]string{"./patch.diff": "p", "./lockfiles.diff": "l"}
	order := []string{"./patch.diff", "./lockfiles.diff"}

	if diff, err := parseDiff(build(good, order), testLimits); err != nil || string(diff.Patch) != "p" {
		t.Fatalf("good diff: %v %v", diff, err)
	}

	for name, data := range map[string][]byte{
		"other file":   build(map[string]string{"./patch.diff": "p", "./lockfiles.diff": "l", "../x": "x"}, append(order, "../x")),
		"missing part": build(map[string]string{"./patch.diff": "p"}, []string{"./patch.diff"}),
		"too big":      build(map[string]string{"./patch.diff": strings.Repeat("p", 5000), "./lockfiles.diff": ""}, order),
		"marker body":  build(map[string]string{"./patch.diff": "p", "./lockfiles.diff": "l", "./patch.truncated": "x"}, append(order, "./patch.truncated")),
		"not a tar":    []byte("hello"),
	} {
		if _, err := parseDiff(data, testLimits); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

func TestPreviousSnapshotMustMatch(t *testing.T) {
	_, b := newHost(t)

	run := &jobRun{
		b:    b,
		spec: jobs.Spec{Previous: &jobs.Blob{Size: 3, SHA256: strings.Repeat("0", 64)}},
		rep:  &fakeReporter{previous: []byte("abc"), size: 3, sum: strings.Repeat("0", 64)},
	}

	if err := run.download(context.Background(), filepath.Join(t.TempDir(), "p.tar")); err == nil {
		t.Fatal("a download whose digest differs was accepted")
	}
}
