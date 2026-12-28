package builder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func testSpec() Spec {
	return Spec{
		Name:    "mndw-build-7-fetch-ab12",
		Image:   "localhost/build:1",
		Command: []string{"sh", "/mndw/scripts/fetch.sh", "--odd arg", "tag"},
		Env:     map[string]string{"ZED": "z", "ALPHA": "a=b"},
		Mounts: []Mount{
			{Source: "/srv/scripts", Target: "/mndw/scripts"},
			{Source: "/srv/out", Target: "/mndw/out", Writable: true},
		},
		User: "1000:1000",
		Limits: ContainerLimits{
			Timeout:   5 * time.Minute,
			MemoryMiB: 1536,
			CPUs:      1.5,
			Pids:      256,
			WorkMiB:   768,
			MaxStdout: 1 << 20,
			MaxStderr: 1 << 10,
		},
	}
}

func TestContainerArgsCarryEveryLimit(t *testing.T) {
	args := ContainerArgs(testSpec())

	for _, want := range []string{
		"--rm",
		"--pull=never",
		"--name=mndw-build-7-fetch-ab12",
		"--network=none",
		"--cap-drop=all",
		"--security-opt=no-new-privileges",
		"--read-only",
		"--read-only-tmpfs=false",
		"--log-driver=none",
		"--memory=1536m",
		"--memory-swap=1536m",
		"--cpus=1.5",
		"--pids-limit=256",
		"--ulimit=core=0",
		"--timeout=315",
		"--user=1000:1000",
		"--workdir=/work",
		"--tmpfs=/work:rw,noexec,nosuid,nodev,mode=1777,size=768m",
		"--env=ALPHA=a=b",
		"--env=ZED=z",
		"--mount=type=bind,source=/srv/scripts,destination=/mndw/scripts,readonly",
		"--mount=type=bind,source=/srv/out,destination=/mndw/out",
		"--entrypoint=sh",
		"--tmpfs=/tmp:rw,noexec,nosuid,nodev,mode=1777,size=16m",
		"--no-hosts",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("no %q in %v", want, args)
		}
	}

	// The image comes after every option, the command's arguments after the image, as single words.
	image := slices.Index(args, "localhost/build:1")

	if image < 0 || !slices.Equal(args[image+1:], []string{"/mndw/scripts/fetch.sh", "--odd arg", "tag"}) {
		t.Fatalf("image and command: %v", args)
	}

	for _, arg := range args[:image] {
		if strings.HasPrefix(arg, "--network") && arg != "--network=none" {
			t.Fatalf("a network option: %s", arg)
		}

		if arg == "--privileged" || strings.HasPrefix(arg, "--device") || strings.HasPrefix(arg, "--publish") {
			t.Fatalf("a forbidden option: %s", arg)
		}
	}
}

// Only the build stage may run programs from /work, and it keeps every other restriction of the work folder.
func TestWorkFolderIsNoExecUnlessTheStageRunsItsOwnPrograms(t *testing.T) {
	for name, tc := range map[string]struct {
		exec bool
		want string
	}{
		"default":     {false, "--tmpfs=/work:rw,noexec,nosuid,nodev,mode=1777,size=768m"},
		"a build run": {true, "--tmpfs=/work:rw,nosuid,nodev,mode=1777,size=768m"},
	} {
		t.Run(name, func(t *testing.T) {
			spec := testSpec()

			spec.WorkExec = tc.exec

			if args := ContainerArgs(spec); !slices.Contains(args, tc.want) {
				t.Errorf("no %q in %v", tc.want, args)
			}
		})
	}
}

func TestContainerArgsOrderIsStable(t *testing.T) {
	first := ContainerArgs(testSpec())

	for range 20 {
		if !slices.Equal(first, ContainerArgs(testSpec())) {
			t.Fatal("the arguments change between calls")
		}
	}
}

// fakePodman is a program that stands for podman: it knows run, rm and container exists, and acts as its mode file says.
type fakePodman struct {
	dir string
}

func newFakePodman(t *testing.T, mode string) *fakePodman {
	t.Helper()

	dir := t.TempDir()

	script := fmt.Sprintf(`#!/bin/sh
state=%[1]q
mode=$(cat "$state/mode")
cmd=$1
echo "$@" >>"$state/calls"
case $cmd in
run)
	for a in "$@"; do
		case $a in --name=*) name=${a#--name=} ;; esac
	done
	: >"$state/$name"
	case $mode in
	*-sleep) exec sleep 30 ;;
	exit3) echo log-line >&2; printf result; exit 3 ;;
	podman-fails) echo "no such image" >&2; exit 125 ;;
	sleep|hang-rm) exec sleep 30 ;;
	big-stdout) head -c 5000 /dev/zero; sleep 30 ;;
	big-stderr) head -c 5000 /dev/zero >&2; printf ok; exit 0 ;;
	*) printf result; exit 0 ;;
	esac
	;;
rm)
	[ "$mode" = hang-rm ] && sleep 30
	for a in "$@"; do name=$a; done
	[ "$mode" = leftover ] || rm -f "$state/$name"
	;;
container)
	case $mode in exists-hangs*) sleep 30 ;; exists-fails*) exit 125 ;; esac
	for a in "$@"; do name=$a; done
	[ -e "$state/$name" ] && exit 0
	exit 1
	;;
esac
`, dir)

	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte(script), 0o755); err != nil { //nolint:gosec // a test program
		t.Fatal(err)
	}

	f := &fakePodman{dir: dir}

	f.mode(t, mode)

	return f
}

func (f *fakePodman) mode(t *testing.T, mode string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(f.dir, "mode"), []byte(mode), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *fakePodman) calls(t *testing.T) string {
	t.Helper()

	data, _ := os.ReadFile(filepath.Join(f.dir, "calls"))

	return string(data)
}

func (f *fakePodman) leftovers(t *testing.T) []string {
	t.Helper()

	entries, err := os.ReadDir(f.dir)
	if err != nil {
		t.Fatal(err)
	}

	var names []string

	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "mndw-") {
			names = append(names, e.Name())
		}
	}

	return names
}

func runWith(t *testing.T, mode string, adjust func(*Spec)) (code int, out, errOut string, fake *fakePodman, err error) {
	t.Helper()

	fake = newFakePodman(t, mode)

	var stdout, stderr bytes.Buffer

	spec := testSpec()

	spec.Stdout = &stdout
	spec.Stderr = &stderr

	if adjust != nil {
		adjust(&spec)
	}

	runner := &PodmanRunner{Binary: filepath.Join(fake.dir, "podman"), CallTimeout: time.Second}
	code, err = runner.Run(context.Background(), spec)

	return code, stdout.String(), stderr.String(), fake, err
}

func TestPodmanRunnerReturnsTheExitCodeOfTheContainer(t *testing.T) {
	code, out, log, fake, err := runWith(t, "exit3", nil)

	if err != nil || code != 3 || out != "result" || !strings.Contains(log, "log-line") {
		t.Fatalf("code=%d out=%q log=%q err=%v", code, out, log, err)
	}

	if left := fake.leftovers(t); len(left) != 0 {
		t.Fatalf("containers left: %v", left)
	}
}

func TestPodmanRunnerFailureOfPodmanIsNotAnExitCode(t *testing.T) {
	_, _, _, _, err := runWith(t, "podman-fails", nil)

	if !errors.Is(err, ErrContainer) || !strings.Contains(err.Error(), "no such image") {
		t.Fatalf("err = %v", err)
	}
}

func TestPodmanRunnerTimeLimitKillsAndRemoves(t *testing.T) {
	started := time.Now()

	_, _, _, fake, err := runWith(t, "sleep", func(s *Spec) { s.Limits.Timeout = 200 * time.Millisecond })

	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v", err)
	}

	if time.Since(started) > 5*time.Second {
		t.Fatalf("the run took %s", time.Since(started))
	}

	if left := fake.leftovers(t); len(left) != 0 {
		t.Fatalf("containers left: %v", left)
	}

	if !strings.Contains(fake.calls(t), "rm --force --ignore --time=0 mndw-build-7-fetch-ab12") {
		t.Fatalf("the container was not removed: %s", fake.calls(t))
	}
}

func TestPodmanRunnerCancelKillsAndRemoves(t *testing.T) {
	fake := newFakePodman(t, "sleep")
	ctx, cancel := context.WithCancel(context.Background())

	time.AfterFunc(200*time.Millisecond, cancel)

	spec := testSpec()

	spec.Stdout = &bytes.Buffer{}

	_, err := (&PodmanRunner{Binary: filepath.Join(fake.dir, "podman")}).Run(ctx, spec)

	if !errors.Is(err, context.Canceled) || len(fake.leftovers(t)) != 0 {
		t.Fatalf("err = %v, left = %v", err, fake.leftovers(t))
	}
}

func TestPodmanRunnerStdoutOverTheLimitKills(t *testing.T) {
	_, out, _, fake, err := runWith(t, "big-stdout", func(s *Spec) { s.Limits.MaxStdout = 1000 })

	if !errors.Is(err, ErrOutputLimit) || len(out) > 1000 {
		t.Fatalf("err = %v, took %d bytes", err, len(out))
	}

	if left := fake.leftovers(t); len(left) != 0 {
		t.Fatalf("containers left: %v", left)
	}
}

func TestPodmanRunnerLogOverTheLimitIsCutNotFatal(t *testing.T) {
	code, out, log, _, err := runWith(t, "big-stderr", func(s *Spec) { s.Limits.MaxStderr = 1000 })

	if err != nil || code != 0 || out != "ok" || len(log) > 1000 {
		t.Fatalf("code=%d out=%q log=%d err=%v", code, out, len(log), err)
	}
}

func TestPodmanRunnerNeverReportsAContainerThatStays(t *testing.T) {
	_, _, _, _, err := runWith(t, "leftover", nil)

	if !errors.Is(err, ErrLeftover) {
		t.Fatalf("err = %v", err)
	}
}

// A podman that gives no clear answer after a run (it hangs, or fails with its own code) is a container that may be
// there, and the builder takes no job after it. A run that was killed ends the same way.
func TestPodmanRunnerCountsNoAnswerAboutTheContainerAsLeftover(t *testing.T) {
	for _, mode := range []string{"exists-hangs", "exists-fails"} {
		t.Run(mode, func(t *testing.T) {
			_, _, _, _, err := runWith(t, mode, nil)

			if !errors.Is(err, ErrLeftover) {
				t.Fatalf("a run after which podman gave no answer: err = %v", err)
			}
		})

		t.Run(mode+" after a kill", func(t *testing.T) {
			_, _, _, _, err := runWith(t, mode+"-sleep", func(s *Spec) { s.Limits.Timeout = 200 * time.Millisecond })

			if !errors.Is(err, ErrLeftover) || !errors.Is(err, ErrTimeout) {
				t.Fatalf("a killed run after which podman gave no answer: err = %v", err)
			}
		})
	}
}

func TestPodmanRunnerNeedsNameImageAndCommand(t *testing.T) {
	runner := &PodmanRunner{Binary: "/nonexistent/podman"}

	for _, spec := range []Spec{{}, {Name: "n", Image: "i"}, {Name: "n", Command: []string{"x"}}} {
		if _, err := runner.Run(context.Background(), spec); err == nil {
			t.Fatalf("accepted %+v", spec)
		}
	}
}

func TestPodmanRunnerEnvironmentHasNoSecrets(t *testing.T) {
	t.Setenv("BUILDER_TOKEN", "secret-value")

	for _, entry := range environment() {
		if strings.Contains(entry, "secret-value") || strings.HasPrefix(entry, "BUILDER_TOKEN") {
			t.Fatalf("the environment of podman has %q", entry)
		}
	}
}

// A podman that hangs on a short call (remove, exists) must not hang the builder: the call ends at its limit and the
// run is reported as failed with a container that may be left.
func TestPodmanRunnerShortCallsHaveATimeLimit(t *testing.T) {
	fake := newFakePodman(t, "hang-rm")
	spec := testSpec()

	spec.Limits.Timeout = 100 * time.Millisecond
	spec.Stdout = &bytes.Buffer{}

	started := time.Now()
	_, err := (&PodmanRunner{Binary: filepath.Join(fake.dir, "podman"), CallTimeout: 200 * time.Millisecond}).Run(context.Background(), spec)

	if err == nil || time.Since(started) > 10*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(started))
	}
}
