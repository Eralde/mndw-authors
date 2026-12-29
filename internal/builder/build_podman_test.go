//go:build podman && buildimage

package builder

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/jobs"
)

// These tests run the build stage in the real build image with the flags of ContainerArgs, against a hostile plugin
// whose own "mndw" is a shell script of the test. They need the image of image/build.sh and fail without it:
//
//	MNDW_BUILD_IMAGE=<image> go test -tags 'podman buildimage' -run 'TestBuildImage' ./internal/builder/
//
// The stage is started on a snapshot and a dependencies archive that the test writes by hand, so no network is used.
// After every run nothing of the container may be left, and the next job must run.

const plainPlugin = "p/manifest.json"

// hostileStage is one run of the build stage on a plugin in folder "p" whose locked CLI is cli.
type hostileStage struct {
	t       *testing.T
	b       *Builder
	image   string
	nextJob int64
}

func newHostileStage(t *testing.T, tune func(*StageLimits)) *hostileStage {
	t.Helper()

	image := buildImage(t)
	limits := DefaultLimits

	limits.Build = StageLimits{Timeout: 30 * time.Second, MemoryMiB: 1024, CPUs: 2, Pids: 128, WorkMiB: 256}

	if tune != nil {
		tune(&limits.Build)
	}

	b, err := New(Options{
		WorkDir:    filepath.Join(t.TempDir(), "work"),
		Image:      image,
		Executable: "/bin/true",
		Runner:     &PodmanRunner{Dir: t.TempDir()},
		Logger:     newTestLogger(),
		Limits:     limits,
	})
	if err != nil {
		t.Fatal(err)
	}

	return &hostileStage{t: t, b: b, image: image, nextJob: 9000}
}

// tarWith writes a tar of regular files (and executable ones for names that end in "!").
func tarWith(t *testing.T, path string, files map[string]string) {
	t.Helper()

	var buf bytes.Buffer

	w := tar.NewWriter(&buf)

	for name, body := range files {
		mode := int64(0o644)

		if strings.HasSuffix(name, "!") {
			name, mode = strings.TrimSuffix(name, "!"), 0o755
		}

		if err := w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: int64(len(body)), Mode: mode}); err != nil {
			t.Fatal(err)
		}

		_, _ = w.Write([]byte(body))
	}

	_ = w.Close()

	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil { //nolint:gosec // read by the container's user
		t.Fatal(err)
	}
}

// run runs the build stage and returns the failure code ("" for none), the output and the log.
func (h *hostileStage) run(cli string, extraFiles map[string]string) (jobs.Code, *Output, string) {
	h.t.Helper()

	h.nextJob++

	dir := filepath.Join(h.b.opts.WorkDir, "job-"+strconv.FormatInt(h.nextJob, 10))

	if err := os.MkdirAll(dir, 0o700); err != nil {
		h.t.Fatal(err)
	}

	files := map[string]string{
		plainPlugin:        pluginManifest,
		"p/package.json":   plainPackage,
		"p/pnpm-lock.yaml": "lockfileVersion: '9.0'\n",
		"p/.gitattributes": "* text\n",
	}

	for name, body := range extraFiles {
		files[name] = body
	}

	out := &Output{dir: dir, SnapshotPath: filepath.Join(dir, "snapshot.tar"), DependenciesPath: filepath.Join(dir, "dependencies.tar")}

	tarWith(h.t, out.SnapshotPath, files)
	tarWith(h.t, out.DependenciesPath, map[string]string{"src/p/node_modules/.bin/mndw!": cli})

	rep := &fakeReporter{}
	before := [2][32]byte{sha256.Sum256(mustRead(h.t, out.SnapshotPath)), sha256.Sum256(mustRead(h.t, out.DependenciesPath))}
	run := &jobRun{b: h.b, spec: jobs.Spec{ID: h.nextJob, Limits: testLimits}, folder: "p", rep: rep, dir: dir, out: out}
	err := run.build(context.Background())

	// The inputs are the stage's own copies, mounted read only: whatever the build did, they are as they were.
	after := [2][32]byte{sha256.Sum256(mustRead(h.t, out.SnapshotPath)), sha256.Sum256(mustRead(h.t, out.DependenciesPath))}

	if before != after {
		h.t.Error("the build changed one of its inputs")
	}

	h.t.Cleanup(func() { _ = out.Close() })

	if left := containerLeftovers(h.t); left != "" {
		h.t.Fatalf("a container is left: %s", left)
	}

	var failure *Failure

	switch {
	case err == nil:
		return jobs.CodeNone, out, rep.log.String()
	case errors.As(err, &failure):
		return failure.Code, out, rep.log.String()
	default:
		h.t.Fatalf("an error of the builder: %v\nlog: %s", err, rep.log.String())

		return "", nil, ""
	}
}

// next proves that the builder goes on after a hostile build: an honest build of the same kind runs and gives its archive.
func (h *hostileStage) next() {
	h.t.Helper()

	code, out, log := h.run("#!/bin/sh\nprintf 'PK honest' >ping-widget.zip\n", nil)

	if code != jobs.CodeNone || len(out.Archives) != 1 || fileText(h.t, out.Archives[0].Path) != "PK honest" {
		h.t.Fatalf("the next job did not run: %q %v\n%s", code, out.Archives, log)
	}
}

func TestBuildImageHostileBuilds(t *testing.T) {
	// A listener on this computer's loopback: nothing in a container may reach it.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = listener.Close() }()

	accepted := make(chan struct{}, 8)

	go func() {
		for {
			conn, acceptErr := listener.Accept()

			if acceptErr != nil {
				return
			}

			accepted <- struct{}{}

			_ = conn.Close()
		}
	}()

	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)

	t.Setenv("MNDW_TEST_SERVER_SECRET", "the-server-has-this")

	good := "printf 'PK built' >ping-widget.zip\n"

	for name, tc := range map[string]struct {
		cli   string
		tune  func(*StageLimits)
		want  jobs.Code
		check func(t *testing.T, out *Output, log string)
	}{
		"it reaches for the network and the loopback of the host": {
			cli: `#!/bin/sh
node -e '
const net = require("net");
const tryOne = (host, port) => new Promise((done) => {
	const s = net.connect({host, port, timeout: 2000});
	s.on("connect", () => { console.error("CONNECTED " + host + ":" + port); s.destroy(); done(); });
	s.on("error", (e) => { console.error("BLOCKED " + host + ":" + port + " " + e.code); done(); });
	s.on("timeout", () => { console.error("BLOCKED " + host + ":" + port + " timeout"); s.destroy(); done(); });
});
(async () => { for (const h of ["1.1.1.1", "127.0.0.1", "10.0.2.2", "169.254.1.1"]) await tryOne(h, ` + port + `); })();
'
` + good,
			want: jobs.CodeNone,
			check: func(t *testing.T, _ *Output, log string) {
				if strings.Contains(log, "CONNECTED") || strings.Count(log, "BLOCKED") != 4 {
					t.Errorf("the container reached something: %s", log)
				}

				select {
				case <-accepted:
					t.Error("the listener of this computer was reached")
				default:
				}
			},
		},
		"it looks at what the container knows of the server": {
			cli: `#!/bin/sh
echo "HOSTNAME=$(hostname)" >&2
echo "PROCS=$(ls /proc | grep -c '^[0-9]')" >&2
env | grep -c 'the-server-has-this' >&2
echo "ENV=$(env | sort | tr '\n' ' ')" >&2
echo "MOUNT_ROOT=$(ls /mndw)" >&2
echo "WHOAMI=$(id -u)" >&2
` + good,
			want: jobs.CodeNone,
			check: func(t *testing.T, _ *Output, log string) {
				for _, leak := range []string{"the-server-has-this", "BUILDER_TOKEN", "MNDW_TEST_SERVER_SECRET"} {
					if strings.Contains(log, leak) {
						t.Errorf("the container sees %q: %s", leak, log)
					}
				}

				if !strings.Contains(log, "MOUNT_ROOT=in\nscripts") || !strings.Contains(log, "WHOAMI=1000") {
					t.Errorf("unexpected view of the container: %s", log)
				}
			},
		},
		"it writes to its input and its scripts and the root": {
			cli: `#!/bin/sh
for target in /mndw/in/source.tar /mndw/in/deps.tar /mndw/scripts/build.sh /etc/passwd /usr/bin/node /opt/go/bin/go; do
	if ( : >>"$target" ) 2>/dev/null; then echo "WROTE $target" >&2; else echo "DENIED $target" >&2; fi
done
if ( : >/mndw/in/new ) 2>/dev/null; then echo "WROTE /mndw/in/new" >&2; fi
` + good,
			want: jobs.CodeNone,
			check: func(t *testing.T, _ *Output, log string) {
				if strings.Contains(log, "WROTE") || strings.Count(log, "DENIED") != 6 {
					t.Errorf("a write went through: %s", log)
				}
			},
		},
		"it fills the memory": {
			cli:  "#!/bin/sh\nnode -e 'const a = []; for (;;) a.push(Buffer.alloc(1 << 24, 1));'\n",
			tune: func(l *StageLimits) { l.MemoryMiB = 384; l.WorkMiB = 64 },
			want: jobs.CodeBuildOutOfMemory,
		},
		"it fills the work folder": {
			cli:  "#!/bin/sh\ndd if=/dev/zero of=/work/big bs=1M count=500 2>&1\n",
			tune: func(l *StageLimits) { l.WorkMiB = 64; l.MemoryMiB = 512 },
			want: jobs.CodeBuildNoRoom,
		},
		"it fills the process table": {
			cli: `#!/bin/sh
i=0
while [ "$i" -lt 400 ]; do
	sleep 100 &
	i=$((i + 1))
done
exit 1
`,
			tune: func(l *StageLimits) { l.Pids = 40 },
			want: jobs.CodeBuildFailed,
			check: func(t *testing.T, _ *Output, log string) {
				if !strings.Contains(log, "Cannot fork") {
					t.Errorf("the limit did not stop the forks: %q", log)
				}
			},
		},
		"it leaves a process running in the background": {
			cli:  "#!/bin/sh\n(sleep 1000 &)\nnohup sleep 1000 >/dev/null 2>&1 &\n" + good,
			want: jobs.CodeNone,
		},
		"it runs past the time limit and ignores the signals": {
			cli:  "#!/bin/sh\ntrap '' TERM INT HUP QUIT\nwhile :; do :; done\n",
			tune: func(l *StageLimits) { l.Timeout = 3 * time.Second },
			want: jobs.CodeBuildTimeLimit,
		},
		"it floods its log": {
			cli:  "#!/bin/sh\necho THE FIRST LINE >&2\nyes 'a line of noise that goes on and on' >&2 &\npid=$!\nsleep 4\nkill $pid\nwait $pid\necho THE LAST LINE >&2\n" + good,
			tune: func(l *StageLimits) { l.Timeout = 20 * time.Second },
			want: jobs.CodeNone,
			check: func(t *testing.T, _ *Output, log string) {
				if len(log) > logHead+logTail+100 || !strings.HasPrefix(log, "THE FIRST LINE\n") || !strings.HasSuffix(log, "THE LAST LINE\n") {
					t.Errorf("the log is %d bytes, ends %q", len(log), log[max(0, len(log)-40):])
				}
			},
		},
		// While the CLI runs, the script's own stdout is the log; the pipe of the archives is still one of its open files.
		"it writes into the stream of the archives itself": {
			cli: `#!/bin/sh
for f in /proc/1/fd/*; do
	case "$(readlink "$f")" in
	pipe:*) yes 'not a tar' | head -c 3000000 >"$f" 2>/dev/null ;;
	esac
done
` + good,
			want: jobs.CodeBuildNoArchive,
		},
		"it makes ten thousand files and a name that climbs": {
			cli: `#!/bin/sh
i=0
while [ "$i" -lt 10000 ]; do
	: >"x$i.zip"
	i=$((i + 1))
done
ln -s ../../x.zip '../x.zip' 2>/dev/null
` + good,
			tune: func(l *StageLimits) { l.WorkMiB = 128; l.Timeout = 60 * time.Second },
			want: jobs.CodeNone,
			check: func(t *testing.T, out *Output, _ string) {
				if len(out.Archives) != 1 || out.Archives[0].Size != int64(len("PK built")) {
					t.Errorf("archives: %+v", out.Archives)
				}
			},
		},
		// The CLI is the author's: a program that is not the CLI gives whatever archive it likes. The stage cannot tell.
		"it is no CLI at all": {
			cli:  "#!/bin/sh\nprintf 'PK anything at all, not made from the sources' >ping-widget.zip\n",
			want: jobs.CodeNone,
			check: func(t *testing.T, out *Output, _ string) {
				if len(out.Archives) != 1 || fileText(t, out.Archives[0].Path) != "PK anything at all, not made from the sources" {
					t.Errorf("archives: %+v", out.Archives)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHostileStage(t, tc.tune)

			code, out, log := h.run(tc.cli, nil)

			if code != tc.want {
				t.Fatalf("code = %q, want %q\n%s", code, tc.want, log)
			}

			if tc.check != nil {
				tc.check(t, out, log)
			}

			h.next()

			// The kernel's kill leaves a file named "oom" where podman was started: not where the tests or the builder are.
			if _, statErr := os.Stat("oom"); statErr == nil {
				t.Error("podman left a file called oom in the folder of the builder")
			}
		})
	}
}

type podmanCheckProbeRunner struct {
	runner  *PodmanRunner
	archive string
}

func (r podmanCheckProbeRunner) Run(ctx context.Context, spec Spec) (int, error) {
	if strings.Contains(spec.Name, "check") {
		script := `if printf changed >>"$1" 2>/dev/null; then
	printf 'archive input was writable\n' >&2
	exit 20
fi
printf '{}\n'
`
		spec.Command = []string{"/bin/sh", "-c", script, "check-probe", r.archive}
	}

	return r.runner.Run(ctx, spec)
}

func TestCheckStageMountsArchiveInputsReadOnly(t *testing.T) {
	image := buildImage(t)
	root := t.TempDir()
	archivePath := filepath.Join(root, "archive.zip")

	if err := os.WriteFile(archivePath, []byte("checked input"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(archivePath, 0o666); err != nil {
		t.Fatal(err)
	}

	runner := &PodmanRunner{Dir: filepath.Join(root, "podman")}

	if err := os.MkdirAll(runner.Dir, 0o700); err != nil {
		t.Fatal(err)
	}

	b, err := New(Options{
		WorkDir:    filepath.Join(root, "work"),
		Image:      image,
		Executable: "/bin/true",
		Runner:     podmanCheckProbeRunner{runner: runner, archive: "/mndw/in/ping-widget.zip"},
		Logger:     newTestLogger(),
		Limits:     DefaultLimits,
	})
	if err != nil {
		t.Fatal(err)
	}

	jobDir := filepath.Join(root, "job")

	if err = os.MkdirAll(jobDir, 0o700); err != nil {
		t.Fatal(err)
	}

	job := &jobRun{
		b:    b,
		spec: jobs.Spec{ID: 1},
		rep:  &fakeReporter{},
		dir:  jobDir,
		out: &Output{
			PluginName: "ping-widget",
			Archives:   []Archive{{Path: archivePath}},
		},
	}

	if err = job.check(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got, readErr := os.ReadFile(archivePath); readErr != nil || string(got) != "checked input" {
		t.Fatalf("the check container changed its archive input: %q, %v", got, readErr)
	}
}

func TestBuildImageCheckStageReadsRealArchives(t *testing.T) {
	image := buildImage(t)

	for name, tc := range map[string]struct {
		lock bool
		data []byte
		want jobs.Code
	}{
		"valid archive":    {lock: true},
		"missing lockfile": {want: jobs.CodeCheckLockfileMissing},
		"broken zip":       {data: []byte("not a zip"), want: jobs.CodeCheckInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			runner := &PodmanRunner{Dir: filepath.Join(root, "podman")}

			if err := os.MkdirAll(runner.Dir, 0o700); err != nil {
				t.Fatal(err)
			}

			b, err := New(Options{
				WorkDir:    filepath.Join(root, "work"),
				Image:      image,
				Executable: "/bin/true",
				Runner:     runner,
				Logger:     newTestLogger(),
				Limits:     DefaultLimits,
			})
			if err != nil {
				t.Fatal(err)
			}

			jobDir := filepath.Join(root, "job")

			if err = os.MkdirAll(jobDir, 0o700); err != nil {
				t.Fatal(err)
			}

			archivePath := filepath.Join(jobDir, "ping-widget.zip")

			if tc.data != nil {
				if err = os.WriteFile(archivePath, tc.data, 0o644); err != nil {
					t.Fatal(err)
				}
			} else {
				writeCheckArchive(t, archivePath, tc.lock)
			}

			job := &jobRun{
				b:    b,
				spec: jobs.Spec{ID: 1},
				rep:  &fakeReporter{},
				dir:  jobDir,
				out:  &Output{PluginName: "ping-widget", Archives: []Archive{{Path: archivePath}}},
			}

			err = job.check(context.Background())
			var failure *Failure

			if tc.want == jobs.CodeNone {
				if err != nil {
					t.Fatalf("valid archive failed: %v", err)
				}

				entry, readErr := os.ReadFile(job.out.EntryPath)

				if readErr != nil || len(entry) == 0 || !json.Valid(entry) {
					t.Fatalf("the check stage did not produce a JSON entry: %q, %v", entry, readErr)
				}
			} else if !errors.As(err, &failure) || failure.Code != tc.want {
				t.Fatalf("code = %v, want %s", err, tc.want)
			}

			if left := containerLeftovers(t); left != "" {
				t.Fatalf("a container is left: %s", left)
			}
		})
	}
}

func writeCheckArchive(t *testing.T, path string, withLock bool) {
	t.Helper()

	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}

	writer := zip.NewWriter(file)

	for name, body := range map[string]string{
		"manifest.json": `{"manifestVersion":1,"name":"ping-widget","version":"1.0.0","label":"Ping",` +
			`"type":"widget","entry":"index.js","size":{"w":4,"h":3}}`,
		"mndw.lock.json":     `{"lockVersion":1,"sdkVersion":"0.8.0"}`,
		"mndw-artifact.json": `{"schemaVersion":1,"plugin":"ping-widget","entry":"index.js","staticBackends":[]}`,
		"index.js":           "export {};",
	} {
		if name == "mndw.lock.json" && !withLock {
			continue
		}

		entry, createErr := writer.Create(name)

		if createErr != nil {
			t.Fatal(createErr)
		}

		if _, writeErr := entry.Write([]byte(body)); writeErr != nil {
			t.Fatal(writeErr)
		}
	}

	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}

	if err = file.Close(); err != nil {
		t.Fatal(err)
	}

	if err = os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return data
}
