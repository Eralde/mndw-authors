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

func TestPodmanFetchesALocalRepository(t *testing.T) {
	image := podmanImage(t)

	base, err := os.MkdirTemp("", "mndw-fetch")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(base) })

	// The container's user is not this user: it must be able to read the repository.
	if err = os.Chmod(base, 0o755); err != nil { //nolint:gosec // a test folder that a container reads
		t.Fatal(err)
	}

	repo := &testRepo{t: t, dir: filepath.Join(base, "repo")}

	if err = os.Mkdir(repo.dir, 0o755); err != nil { //nolint:gosec // see above
		t.Fatal(err)
	}

	git(t, repo.dir, "init", "-q", "-b", "main")
	repo.write("plugin/manifest.json", "{}\n")
	repo.write(".gitattributes", "plugin/manifest.json export-ignore\n")

	commit := repo.commit("one")

	git(t, repo.dir, "tag", "-a", "-m", "v1", "v1.0.0")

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

func TestPodmanRelayReachesOnlyTheJobsHost(t *testing.T) {
	image := podmanImage(t)

	// The relay is this program's own relay command, built without cgo so that it runs in any image.
	exe := filepath.Join(t.TempDir(), "builder")
	build := exec.Command("go", "build", "-o", exe, "../../cmd/mndw-authors-builder")

	build.Env = append(os.Environ(), "CGO_ENABLED=0")

	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the relay: %v\n%s", err, out)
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
		script := "(printf 'CONNECT " + host + ":443 HTTP/1.1\\r\\nHost: " + host + ":443\\r\\n\\r\\n'; sleep 1; printf ping; sleep 1) | nc 127.0.0.1 3128"
		spec := podmanSpec(image, "mndw-build-test-relay-"+strings.ReplaceAll(host, ".", "-"),
			"/mndw/builder", "relay", "--listen", "127.0.0.1:3128", "--socket", "/mndw/egress.sock", "--", "sh", "-c", script)

		spec.Mounts = []Mount{{Source: exe, Target: "/mndw/builder"}, {Source: socket, Target: "/mndw/egress.sock"}}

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
