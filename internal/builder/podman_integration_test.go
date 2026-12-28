//go:build podman

package builder

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/builder/egress"
	"github.com/eralde/mndw-authors/internal/jobs"
)

// These tests run real containers with rootless podman. They need an image on this computer and never pull one: with
// no image they FAIL, with a message that says how to make one, so a green run always means the containers ran.
//
//	go test -tags podman ./internal/builder/
//
// MNDW_TEST_IMAGE names the image; the default is the one that scripts/dev-image.sh makes. The image must hold git and
// the busybox tools that the stage scripts use.
func podmanImage(t *testing.T) string {
	t.Helper()

	image := os.Getenv("MNDW_TEST_IMAGE")

	if image == "" {
		image = "localhost/mndw-dev-fetch:1"
	}

	if _, err := exec.LookPath("podman"); err != nil {
		t.Fatalf("podman is not installed: these tests need it (rootless podman and an image on this computer)")
	}

	if err := exec.Command("podman", "image", "exists", image).Run(); err != nil {
		t.Fatalf("image %q is not on this computer, and the tests never pull one: make it with `sh scripts/dev-image.sh`, "+
			"or name another with MNDW_TEST_IMAGE", image)
	}

	return image
}

// containerLeftovers lists the containers of the builder that are still there.
func containerLeftovers(t *testing.T) string {
	t.Helper()

	out, err := exec.Command("podman", "ps", "--all", "--filter", "name=mndw-build-", "--format", "{{.Names}}").Output()
	if err != nil {
		t.Fatalf("podman ps: %v", err)
	}

	return strings.TrimSpace(string(out))
}

func podmanSpec(image, name string, command ...string) Spec {
	return Spec{
		Name:    name,
		Image:   image,
		Command: command,
		User:    "1000:1000",
		Env:     map[string]string{"PATH": "/bin:/usr/bin"},
		Limits: ContainerLimits{
			Timeout:   20 * time.Second,
			MemoryMiB: 256,
			CPUs:      1,
			Pids:      64,
			WorkMiB:   16,
			MaxStdout: 1 << 20,
			MaxStderr: 1 << 20,
		},
	}
}

func runPodman(t *testing.T, spec Spec) (int, string, error) {
	t.Helper()

	var out bytes.Buffer

	spec.Stdout = &out
	spec.Stderr = io.Discard

	code, err := (&PodmanRunner{}).Run(context.Background(), spec)

	return code, out.String(), err
}

func TestPodmanContainerIsClosed(t *testing.T) {
	image := podmanImage(t)

	script := "grep -c : /proc/net/dev; grep '^Uid' /proc/self/status; touch /etc/x 2>/dev/null && echo etc-writable; " +
		"touch /work/ok && echo work-writable; touch /tmp/ok && echo tmp-writable; [ -s /etc/hosts ] || echo hosts-empty; " +
		"df -k /work | tail -1"
	code, out, err := runPodman(t, podmanSpec(image, "mndw-build-test-closed", "sh", "-c", script))

	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v out=%q", code, err, out)
	}

	lines := strings.Split(out, "\n")

	// /proc/net/dev has two header lines with colons? it has "Inter-|" and "face |": count lines with a colon after the name.
	if !strings.Contains(out, "Uid:\t1000") || strings.Contains(out, "etc-writable") || !strings.Contains(out, "work-writable") ||
		!strings.Contains(out, "tmp-writable") || !strings.Contains(out, "hosts-empty") {
		t.Fatalf("the container is not as closed as asked: %q", out)
	}

	if lines[0] != "1" {
		t.Fatalf("network interfaces other than lo: %q", lines[0])
	}

	if left := containerLeftovers(t); left != "" {
		t.Fatalf("containers left: %q", left)
	}
}

func TestPodmanTimeLimitLeavesNothing(t *testing.T) {
	image := podmanImage(t)
	spec := podmanSpec(image, "mndw-build-test-timeout", "sleep", "60")

	spec.Limits.Timeout = 2 * time.Second

	started := time.Now()
	_, _, err := runPodman(t, spec)

	if !errors.Is(err, ErrTimeout) || time.Since(started) > 15*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(started))
	}

	if left := containerLeftovers(t); left != "" {
		t.Fatalf("containers left: %q", left)
	}
}

func TestPodmanNeverPullsAnImage(t *testing.T) {
	podmanImage(t)

	_, _, err := runPodman(t, podmanSpec("localhost/mndw-no-such-image:0", "mndw-build-test-nopull", "true"))

	if !errors.Is(err, ErrContainer) {
		t.Fatalf("err = %v, want the run to fail without pulling", err)
	}
}

// podmanBuilder builds a builder whose runner is the real podman, except for the dependencies stage, which needs pnpm
// and Go of the build image (see dependencies_podman_test.go for the test that is waiting for that image).
type withoutDependencies struct{ Runner }

func (w withoutDependencies) Run(ctx context.Context, spec Spec) (int, error) {
	if strings.Contains(spec.Name, "-dependencies-") {
		return 0, nil
	}

	return w.Runner.Run(ctx, spec)
}

// podmanBuilder makes a repository and a builder that runs its stages in real containers of the image (all but the
// dependencies stage, which needs pnpm and Go: see dependencies_podman_test.go). Both live in folders that the
// container's user can read, because that user is not this one.
func podmanBuilder(t *testing.T, image string) (*Builder, *testRepo) {
	t.Helper()

	base, err := os.MkdirTemp("", "mndw-fetch")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(base) })

	if err = os.Chmod(base, 0o755); err != nil { //nolint:gosec // a test folder that a container reads
		t.Fatal(err)
	}

	repo := &testRepo{t: t, dir: filepath.Join(base, "repo")}

	if err = os.Mkdir(repo.dir, 0o755); err != nil { //nolint:gosec // see above
		t.Fatal(err)
	}

	git(t, repo.dir, "init", "-q", "-b", "main")

	b, err := New(Options{
		WorkDir:    filepath.Join(base, "work"),
		Image:      image,
		Executable: "/bin/true",
		Dev:        true,
		Runner:     withoutDependencies{&PodmanRunner{}},
		Logger:     newTestLogger(),
		Limits:     DefaultLimits,
	})
	if err != nil {
		t.Fatal(err)
	}

	// The scripts folder is read by the container's user.
	if err = os.Chmod(b.scriptsDir, 0o755); err != nil { //nolint:gosec // see above
		t.Fatal(err)
	}

	if err = os.Chmod(filepath.Dir(b.scriptsDir), 0o755); err != nil { //nolint:gosec // see above
		t.Fatal(err)
	}

	return b, repo
}

func TestPodmanFetchesALocalRepository(t *testing.T) {
	b, repo := podmanBuilder(t, podmanImage(t))

	repo.write("plugin/manifest.json", "{}\n")
	repo.write(".gitattributes", "plugin/manifest.json export-ignore\n")

	commit := repo.commit("one")

	git(t, repo.dir, "tag", "-a", "-m", "v1", "v1.0.0")

	rep := &fakeReporter{}
	code, out := failureCode(t, b, jobOf(repo, "v1.0.0", "plugin"), rep)

	if code != jobs.CodeNone {
		t.Fatalf("code = %q; log: %s", code, rep.log.String())
	}

	if out.Commit != commit {
		t.Fatalf("commit = %q, want %q", out.Commit, commit)
	}

	if files := readTar(t, out.SnapshotPath); files["plugin/manifest.json"] != "{}\n" {
		t.Fatalf("snapshot = %v", files)
	}

	if left := containerLeftovers(t); left != "" {
		t.Fatalf("containers left: %q", left)
	}
}

// The exit codes of the resolve and fetch scripts for a tag that is missing, a tag of a tag and a tag of a tree: the
// scripts read the output of git (ls-remote, cat-file) and the unit tests read it from the git of this computer.
func TestPodmanRefusesTagsThatAreNoVersion(t *testing.T) {
	b, repo := podmanBuilder(t, podmanImage(t))

	repo.write("a.txt", "a\n")
	repo.commit("one")

	git(t, repo.dir, "tag", "-a", "-m", "inner", "inner")
	git(t, repo.dir, "tag", "-a", "-m", "outer", "outer", "inner")
	git(t, repo.dir, "tag", "-a", "-m", "tree", "treetag", git(t, repo.dir, "rev-parse", "HEAD^{tree}"))

	for tag, want := range map[string]jobs.Code{
		"v9":      jobs.CodeTagNotFound,
		"outer":   jobs.CodeTagNotCommit,
		"treetag": jobs.CodeTagNotCommit,
	} {
		if code, _ := failureCode(t, b, jobOf(repo, tag, ""), &fakeReporter{}); code != want {
			t.Errorf("tag %s: code = %q, want %q", tag, code, want)
		}
	}

	if left := containerLeftovers(t); left != "" {
		t.Fatalf("containers left: %q", left)
	}
}

// The diff stage of the unit tests runs on this computer with its tools; this one runs it in the container, with the
// tar, git and sed of the image (the options of `tar -T`, `git diff --no-index` and `head -c` are the ones that differ
// between a busybox image and a Debian one).
func TestPodmanDiffsTwoSnapshots(t *testing.T) {
	b, repo := podmanBuilder(t, podmanImage(t))

	repo.write(".gitattributes", "*.js -diff\n")
	repo.write("a.txt", "one\n")
	repo.write("a.js", "one\n")
	repo.write("pnpm-lock.yaml", "lock: 1\n")
	repo.write("sub/go.mod", "module x\n")
	repo.commit("one")
	git(t, repo.dir, "tag", "v1")

	code, old := failureCode(t, b, jobOf(repo, "v1", ""), &fakeReporter{})

	if code != jobs.CodeNone {
		t.Fatalf("the first snapshot: %q", code)
	}

	repo.write("a.txt", "two\n")
	repo.write("a.js", "two\n")
	repo.write("new.txt", "new\n")
	repo.write("pnpm-lock.yaml", "lock: 2\n")
	repo.commit("two")
	git(t, repo.dir, "tag", "v2")

	code, now := failureCode(t, b, jobOf(repo, "v2", ""), &fakeReporter{})

	if code != jobs.CodeNone {
		t.Fatalf("the second snapshot: %q", code)
	}

	diff, code := diffBetween(t, b, old, now, testLimits)

	if code != jobs.CodeNone {
		t.Fatalf("the diff: %q", code)
	}

	patch, locks := string(diff.Patch), string(diff.Locks)

	if !strings.Contains(patch, "-one") || !strings.Contains(patch, "+two") || !strings.Contains(patch, "new.txt") ||
		!strings.Contains(patch, "a.js") || !strings.Contains(patch, "+two\n") {
		t.Fatalf("patch = %q", patch)
	}

	if strings.Contains(patch, "lock:") || !strings.Contains(locks, "+lock: 2") || strings.Contains(locks, "a.txt") {
		t.Fatalf("the lockfiles are not separate: patch %q locks %q", patch, locks)
	}

	if diff.PatchTruncated || diff.LocksTruncated {
		t.Fatal("a small difference is marked cut")
	}

	if left := containerLeftovers(t); left != "" {
		t.Fatalf("containers left: %q", left)
	}
}

func TestPodmanRelayReachesOnlyTheJobsHost(t *testing.T) {
	image := podmanImage(t)

	// The relay is this program's own relay command, and the client behind it is a program of this test; both are built
	// without cgo so that they run in any image. The client is not nc or a shell: the build image has neither nc nor
	// anything else that speaks TCP, and must not get one for a test.
	dir := t.TempDir()
	exe := filepath.Join(dir, "builder")
	connectExe := filepath.Join(dir, "connect")

	for target, source := range map[string]string{exe: "../../cmd/mndw-authors-builder", connectExe: "./testdata/connect"} {
		build := exec.Command("go", "build", "-o", target, source)

		build.Env = append(os.Environ(), "CGO_ENABLED=0")

		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", source, err, out)
		}
	}

	// A server of this test stands behind the one allowed name: the proxy dials it, whatever the name resolves to.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, acceptErr := ln.Accept()

			if acceptErr != nil {
				return
			}

			go func() {
				defer func() { _ = conn.Close() }()

				buf := make([]byte, 4)

				if _, readErr := io.ReadFull(conn, buf); readErr == nil && string(buf) == "ping" {
					_, _ = conn.Write([]byte("pong"))
				}
			}()
		}
	}()

	h, b := newHost(t)

	b.opts.Executable = exe
	b.opts.Egress = func([]string) egress.Options {
		return egress.Options{
			Resolver: staticResolver{netip.MustParseAddr("93.184.216.34")},
			Dial: func(ctx context.Context, _ netip.AddrPort) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
			},
			Logger: b.opts.Logger,
		}
	}

	_ = h

	run := &jobRun{b: b, spec: jobs.Spec{ID: 9}}
	socket, stop, err := run.startEgress([]string{"git.example.org"})
	if err != nil {
		t.Fatal(err)
	}

	defer stop()

	connect := func(host string) string {
		spec := podmanSpec(image, "mndw-build-test-relay-"+strings.ReplaceAll(host, ".", "-"),
			"/mndw/builder", "relay", "--listen", "127.0.0.1:3128", "--socket", "/mndw/egress.sock", "--", "/mndw/connect", host)

		spec.Mounts = []Mount{
			{Source: exe, Target: "/mndw/builder"},
			{Source: connectExe, Target: "/mndw/connect"},
			{Source: socket, Target: "/mndw/egress.sock"},
		}

		code, out, runErr := runPodman(t, spec)

		if runErr != nil || code != 0 {
			t.Fatalf("code=%d err=%v out=%q", code, runErr, out)
		}

		return out
	}

	if out := connect("git.example.org"); !strings.Contains(out, "200") || !strings.Contains(out, "pong") {
		t.Fatalf("the job's host: %q", out)
	}

	if out := connect("other.example.org"); strings.Contains(out, "pong") || !strings.Contains(out, "403") {
		t.Fatalf("another host: %q", out)
	}
}

type staticResolver struct{ addr netip.Addr }

func (s staticResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return []netip.Addr{s.addr}, nil
}

// startDetached starts a container the way the builder does and leaves it running, without waiting for it: the
// `podman run` client is returned, so that a test can kill it as a killed builder would be.
func startDetached(t *testing.T, spec Spec) *exec.Cmd {
	t.Helper()

	cmd := exec.Command("podman", ContainerArgs(spec)...)

	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = exec.Command("podman", "rm", "--force", "--ignore", "--time=0", spec.Name).Run()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	deadline := time.Now().Add(20 * time.Second)

	for {
		out, _ := exec.Command("podman", "ps", "--filter", "name="+spec.Name, "--format", "{{.Names}}").Output()

		if strings.TrimSpace(string(out)) == spec.Name {
			return cmd
		}

		if time.Now().After(deadline) {
			t.Fatalf("the container %s did not start", spec.Name)
		}

		time.Sleep(100 * time.Millisecond)
	}
}

func containerRuns(name string) bool {
	out, _ := exec.Command("podman", "ps", "--filter", "name="+name, "--format", "{{.Names}}").Output()

	return strings.TrimSpace(string(out)) == name
}

// A builder that was killed leaves its container running. The next builder of the same work folder removes it before it
// takes a job, and only its own: a container of another work folder, or one that only has a similar name, stays.
func TestNewRemovesTheContainerOfAKilledBuilderAndNoOtherOne(t *testing.T) {
	image := podmanImage(t)
	dir := filepath.Join(t.TempDir(), "work")
	otherDir := filepath.Join(t.TempDir(), "work")

	own := identityIn(t, dir)
	other := identityIn(t, otherDir)

	mine := podmanSpec(image, "mndw-build-77-build-aaaaaaaa", "sleep", "120")
	foreign := podmanSpec(image, "mndw-build-78-build-bbbbbbbb", "sleep", "120")
	similar := podmanSpec(image, "mndw-build-79-build-cccccccc", "sleep", "120")

	mine.Owner = own
	foreign.Owner = other

	killed := startDetached(t, mine)

	startDetached(t, foreign)
	startDetached(t, similar)

	// The builder dies without a word: the client of `podman run` goes, the container does not.
	if err := syscall.Kill(-killed.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}

	_ = killed.Wait()

	if !containerRuns(mine.Name) {
		t.Fatal("the container of the killed builder is gone already: the test shows nothing")
	}

	// The new builder reaches the folder through a link: the identity goes with the folder, not with the spelling of its
	// path.
	link := filepath.Join(t.TempDir(), "link")

	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}

	b, err := New(Options{
		WorkDir:    link,
		Image:      image,
		Executable: "/bin/true",
		Runner:     &PodmanRunner{},
		Logger:     newTestLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = b.Close() }()

	if containerRuns(mine.Name) {
		t.Error("the container of the killed builder runs on beside the new builder")
	}

	for _, name := range []string{foreign.Name, similar.Name} {
		if !containerRuns(name) {
			t.Errorf("the container %s is not this builder's and was removed", name)
		}
	}
}
