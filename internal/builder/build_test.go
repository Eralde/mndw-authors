package builder

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eralde/mndw-authors/internal/jobs"
)

// fakeCLI is the plugin's own locked CLI in the one thing the stage needs of it: it writes into the plugin folder the
// archives `mndw zip . --target all` writes, named after the manifest, one per target when there is a build script.
const fakeCLI = `#!/bin/sh
name=$(sed -n 's/^ *"name": *"\([^"]*\)".*/\1/p' manifest.json | head -n 1)

# The real CLI talks on stdout too; that must never reach the stream of the archives.
echo "Validated $name"
echo "Warning: a line of the CLI's own"

if grep -q backendBuildScript package.json 2>/dev/null; then
	for target in aarch64 mips mipsel; do
		printf 'archive %s %s' "$name" "$target" >"$name-$target.zip"
	done
else
	printf 'archive %s' "$name" >"$name.zip"
fi
`

// fakePnpmWithCLI stands for the dependencies stage's pnpm: it "installs" the plugin's own CLI.
func fakePnpmWithCLI(t *testing.T, cli string) string {
	t.Helper()

	dir := t.TempDir()
	script := "#!/bin/sh\nmkdir -p node_modules/.bin\n"

	// An empty CLI is a plugin that does not lock one.
	if cli != "" {
		script += "cat >node_modules/.bin/mndw <<'END_OF_CLI'\n" + cli + "END_OF_CLI\nchmod +x node_modules/.bin/mndw\n"
	}

	if err := os.WriteFile(filepath.Join(dir, "pnpm"), []byte(script), 0o755); err != nil { //nolint:gosec // a test program
		t.Fatal(err)
	}

	return dir
}

const (
	pluginManifest = `{"manifestVersion": 1,
  "name": "ping-widget",
  "version": "1.1.2"}
`
	backendPackage = `{"name": "ping", "mndw": {"backendBuildScript": "build-backend"}}` + "\n"
	plainPackage   = `{"name": "ping"}` + "\n"
)

// writePlugin puts a plugin with a lockfile into a folder of the repository.
func writePlugin(repo *testRepo, folder, pkg string) {
	repo.write(folder+"/manifest.json", pluginManifest)
	repo.write(folder+"/package.json", pkg)
	repo.write(folder+"/pnpm-lock.yaml", "lockfileVersion: '9.0'\n")
}

// buildJob runs a whole job on a plugin in folder "p" of a local repository and returns the failure code and the output.
func buildJob(t *testing.T, cli string, files map[string]string) (jobs.Code, *Output, *fakeReporter) {
	t.Helper()

	repo := newRepo(t)

	for name, content := range files {
		repo.write(name, content)
	}

	repo.commit("one")
	git(t, repo.dir, "tag", "v1")

	h, b := newHost(t)

	h.path = fakePnpmWithCLI(t, cli)

	rep := &fakeReporter{}
	out, err := b.Run(context.Background(), jobOf(repo, "v1", "p"), rep)

	var failure *Failure

	switch {
	case err == nil:
		t.Cleanup(func() { _ = out.Close() })

		return jobs.CodeNone, out, rep
	case errors.As(err, &failure):
		return failure.Code, nil, rep
	default:
		t.Fatalf("an error of the builder: %v", err)

		return "", nil, rep
	}
}

// stageName is the stage in a container's name: mndw-build-<job>-<stage>-<random>.
func stageName(spec Spec) string {
	parts := strings.Split(spec.Name, "-")

	if len(parts) != 5 {
		return ""
	}

	return parts[3]
}

func goodFiles(pkg string) map[string]string {
	return map[string]string{"p/manifest.json": pluginManifest, "p/package.json": pkg, "p/pnpm-lock.yaml": "lockfileVersion: '9.0'\n"}
}

func fileText(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

func TestBuildMakesTheArchivesOfTheCLIAndKeepsEachUnderAFixedName(t *testing.T) {
	for name, tc := range map[string]struct {
		pkg     string
		targets []string
	}{
		"a plugin with a backend gets one archive per target": {backendPackage, []string{"aarch64", "mips", "mipsel"}},
		"a plugin without one gets a single archive":          {plainPackage, []string{""}},
	} {
		t.Run(name, func(t *testing.T) {
			code, out, _ := buildJob(t, fakeCLI, goodFiles(tc.pkg))

			if code != jobs.CodeNone {
				t.Fatalf("code = %q", code)
			}

			if out.PluginName != "ping-widget" || out.PluginVersion != "1.1.2" || len(out.Archives) != len(tc.targets) {
				t.Fatalf("output: %+v", out)
			}

			for i, target := range tc.targets {
				got := out.Archives[i]
				info, err := os.Stat(got.Path)
				if err != nil || info.Mode().Perm()&0o044 != 0o044 {
					t.Fatalf("archive input is not readable by the container's user: %s (%v, %v)", got.Path, info, err)
				}

				text := fileText(t, got.Path)
				sum := sha256.Sum256([]byte(text))

				want := "archive ping-widget"

				if target != "" {
					want += " " + target
				}

				if got.Target != target || text != want || got.Size != int64(len(text)) || got.SHA256 != hex.EncodeToString(sum[:]) ||
					filepath.Base(got.Path) != string(jobs.ArchiveFile(target)) {
					t.Errorf("archive %d: %+v holds %q", i, got, text)
				}
			}
		})
	}
}

// The build stage is the only stage that runs programs from /work, and it has no way out: no proxy, no relay, no host,
// the two inputs read only, and an environment that holds nothing of the builder or the service.
func TestBuildStageHasNoNetworkAndOnlyItsOwnInputs(t *testing.T) {
	repo := newRepo(t)

	for name, content := range goodFiles(backendPackage) {
		repo.write(name, content)
	}

	repo.commit("one")
	git(t, repo.dir, "tag", "v1")

	h, b := newHost(t)

	h.path = fakePnpmWithCLI(t, fakeCLI)

	t.Setenv("BUILDER_TOKEN", "must-not-be-seen")

	out, err := b.Run(context.Background(), jobOf(repo, "v1", "p"), &fakeReporter{})
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = out.Close() }()

	built := 0
	checked := 0

	for _, spec := range h.calls() {
		isBuild := stageName(spec) == "build"
		isCheck := stageName(spec) == "check"

		// The runner reads the whole log of every stage: the stage log keeps its two ends. A cap there loses the end.
		if spec.Limits.MaxStderr < 1<<40 {
			t.Errorf("%s: the log is capped at %d bytes", spec.Name, spec.Limits.MaxStderr)
		}

		if spec.WorkExec != isBuild {
			t.Errorf("%s: WorkExec = %v; only the build stage runs programs from /work", spec.Name, spec.WorkExec)
		}

		if isCheck {
			checked++

			if spec.Limits.Timeout != DefaultLimits.Check.Timeout || spec.Limits.MemoryMiB != DefaultLimits.Check.MemoryMiB ||
				spec.Limits.CPUs != DefaultLimits.Check.CPUs || spec.Limits.Pids != DefaultLimits.Check.Pids ||
				spec.Limits.WorkMiB != DefaultLimits.Check.WorkMiB || spec.Limits.MaxStdout != jobs.MaxEntryBytes {
				t.Errorf("check limits: %+v", spec.Limits)
			}

			for _, mount := range spec.Mounts {
				if strings.HasPrefix(mount.Target, "/mndw/in/") && mount.Writable {
					t.Errorf("check input is writable: %+v", mount)
				}
			}

			args := strings.Join(ContainerArgs(spec), " ")

			for _, want := range []string{"--network=none", "--read-only", "--cap-drop=all", "--security-opt=no-new-privileges"} {
				if !strings.Contains(args, want) {
					t.Errorf("check container is missing %q", want)
				}
			}

			continue
		}

		if !isBuild {
			continue
		}

		built++

		for _, m := range spec.Mounts {
			if strings.Contains(m.Target, "egress") || m.Target == "/mndw/builder" || (strings.HasPrefix(m.Target, "/mndw/in/") && m.Writable) {
				t.Errorf("a mount the build must not have: %+v", m)
			}
		}

		for name, value := range spec.Env {
			upper := strings.ToUpper(name)

			if strings.Contains(upper, "PROXY") && !strings.HasPrefix(upper, "GO") || strings.HasPrefix(name, "GIT_") ||
				strings.Contains(upper, "TOKEN") || strings.Contains(value, "must-not-be-seen") {
				t.Errorf("an environment variable the build must not have: %s=%s", name, value)
			}
		}

		for name, want := range map[string]string{"GOPROXY": "off", "GOFLAGS": "-mod=readonly", "GOTOOLCHAIN": "local", "CGO_ENABLED": "0", "GOWORK": "off", "GOENV": "off"} {
			if spec.Env[name] != want {
				t.Errorf("%s = %q, want %q", name, spec.Env[name], want)
			}
		}

		// The numbers the limits were chosen at (measured peaks: 1.8 GiB, 68 processes, 84 s); a server of 8 GB holds one.
		if spec.Limits.Timeout != 15*time.Minute || spec.Limits.MemoryMiB != 4096 || spec.Limits.WorkMiB != 2048 ||
			spec.Limits.Pids != 256 || spec.Limits.CPUs != 2 ||
			spec.Limits.MaxStdout != jobs.MaxArchives*jobs.MaxArchiveBytes+archiveStreamSlack {
			t.Errorf("limits: %+v", spec.Limits)
		}
	}

	if built != 1 || checked != 1 {
		t.Fatalf("%d build stages and %d check stages ran", built, checked)
	}
}

func TestCheckStageLogsItsOwnMissingLockError(t *testing.T) {
	repo := newRepo(t)

	for name, content := range goodFiles(plainPackage) {
		repo.write(name, content)
	}

	repo.commit("one")
	git(t, repo.dir, "tag", "v1")

	h, b := newHost(t)
	h.path = fakePnpmWithCLI(t, fakeCLI)
	h.checkCLI = writeExecutable(t, "check-cli", "#!/bin/sh\necho 'Archive archive.zip is missing mndw.lock.json' >&2\nexit 1\n")
	rep := &fakeReporter{}

	_, err := b.Run(context.Background(), jobOf(repo, "v1", "p"), rep)
	var failure *Failure

	if !errors.As(err, &failure) || failure.Code != jobs.CodeCheckLockfileMissing {
		t.Fatalf("check error = %v, want %s", err, jobs.CodeCheckLockfileMissing)
	}

	if !strings.Contains(rep.log.String(), "missing mndw.lock.json") {
		t.Fatalf("the check log does not name its own lock error: %q", rep.log.String())
	}
}

func TestCheckStageClassifiesItsExitAndRunErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		code int
		err  error
		want jobs.Code
	}{
		"empty entry":           {0, nil, jobs.CodeCheckInvalid},
		"time limit":            {0, ErrTimeout, jobs.CodeCheckTimeLimit},
		"output limit":          {0, ErrOutputLimit, jobs.CodeCheckError},
		"container start error": {0, errors.New("podman did not start"), jobs.CodeCheckError},
		"unknown process exit":  {127, nil, jobs.CodeCheckError},
	} {
		t.Run(name, func(t *testing.T) {
			h, b := newHost(t)
			h.replace = func(context.Context, Spec) (int, error, bool) { return tc.code, tc.err, true }

			dir := t.TempDir()
			run := &jobRun{b: b, spec: jobs.Spec{ID: 1}, rep: &fakeReporter{}, dir: dir,
				out: &Output{PluginName: "ping-widget", Archives: []Archive{{Path: filepath.Join(dir, "archive.zip")}}}}
			err := run.check(context.Background())
			var failure *Failure

			if !errors.As(err, &failure) || failure.Code != tc.want {
				t.Fatalf("check error = %v, want %s", err, tc.want)
			}
		})
	}
}

func TestCheckScriptPreservesServiceExitCodes(t *testing.T) {
	script, err := scriptFiles.ReadFile("scripts/check.sh")
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		cli     string
		missing bool
		want    int
	}{
		"success":                   {cli: "printf '{}\\n'\n", want: 0},
		"invalid archive":           {cli: "exit 1\n", want: exitCheckInvalid},
		"missing lockfile":          {cli: "echo 'missing mndw.lock.json' >&2\nexit 1\n", want: exitCheckLockMissing},
		"permission error":          {cli: "exit 126\n", want: 126},
		"missing CLI":               {missing: true, want: 127},
		"process stopped by signal": {cli: "exit 137\n", want: 137},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			scriptPath := filepath.Join(dir, "check.sh")

			if err = os.WriteFile(scriptPath, script, 0o755); err != nil {
				t.Fatal(err)
			}

			cli := filepath.Join(dir, "missing-cli")

			if !tc.missing {
				cli = writeExecutable(t, "check-cli", "#!/bin/sh\n"+tc.cli)
			}

			cmd := exec.Command("/bin/sh", scriptPath, "/mndw/in/archive.zip")
			cmd.Env = append(os.Environ(), "MNDW_WORK="+dir, "MNDW_CHECK_CLI="+cli)

			runErr := cmd.Run()
			got := cmd.ProcessState.ExitCode()

			if got != tc.want {
				t.Fatalf("exit = %d, want %d (error %v)", got, tc.want, runErr)
			}
		})
	}
}

func TestBuildFailuresAreCodesOfTheirOwn(t *testing.T) {
	for name, tc := range map[string]struct {
		cli   string
		files map[string]string
		want  jobs.Code
	}{
		"the CLI fails": {
			cli:   "#!/bin/sh\necho 'boom' >&2\nexit 3\n",
			files: goodFiles(plainPackage),
			want:  jobs.CodeBuildFailed,
		},
		"the CLI ends well and writes nothing": {
			cli:   "#!/bin/sh\nexit 0\n",
			files: goodFiles(plainPackage),
			want:  jobs.CodeBuildNoArchive,
		},
		"the CLI writes only some of the archives": {
			cli:   "#!/bin/sh\nprintf x >ping-widget-mips.zip\n",
			files: goodFiles(backendPackage),
			want:  jobs.CodeBuildNoArchive,
		},
		"an archive of the snapshot is not one the build made": {
			cli:   "#!/bin/sh\nexit 0\n",
			files: map[string]string{"p/manifest.json": pluginManifest, "p/package.json": plainPackage, "p/pnpm-lock.yaml": "lockfileVersion: '9.0'\n", "p/ping-widget.zip": "PK committed"},
			want:  jobs.CodeBuildNoArchive,
		},
		"the archive is a link": {
			cli:   "#!/bin/sh\nprintf x >elsewhere\nln -s elsewhere ping-widget.zip\n",
			files: goodFiles(plainPackage),
			want:  jobs.CodeBuildNoArchive,
		},
		"the archive is a folder": {
			cli:   "#!/bin/sh\nmkdir ping-widget.zip\n",
			files: goodFiles(plainPackage),
			want:  jobs.CodeBuildNoArchive,
		},
		"the archive is empty": {
			cli:   "#!/bin/sh\n: >ping-widget.zip\n",
			files: goodFiles(plainPackage),
			want:  jobs.CodeBuildNoArchive,
		},
		"an archive over the size limit": {
			cli:   "#!/bin/sh\nhead -c " + strconv.Itoa(jobs.MaxArchiveBytes+1) + " /dev/zero >ping-widget.zip\n",
			files: goodFiles(plainPackage),
			want:  jobs.CodeArchivesTooLarge,
		},
		"no locked CLI": {
			cli:   "",
			files: goodFiles(plainPackage),
			want:  jobs.CodeBuildFailed,
		},
		"no manifest": {
			cli:   fakeCLI,
			files: map[string]string{"p/package.json": plainPackage, "p/pnpm-lock.yaml": "lockfileVersion: '9.0'\n"},
			want:  jobs.CodeBuildFailed,
		},
	} {
		t.Run(name, func(t *testing.T) {
			code, _, _ := buildJob(t, tc.cli, tc.files)

			if code != tc.want {
				t.Fatalf("code = %q, want %q", code, tc.want)
			}
		})
	}
}

// The log of a failed build says why: what the CLI printed reaches the reporter, cleaned.
func TestBuildLogCarriesWhatTheCLIPrinted(t *testing.T) {
	_, _, rep := buildJob(t, "#!/bin/sh\nprintf 'esbuild: no such file\\033[31m\\n' >&2\nexit 1\n", goodFiles(plainPackage))

	if !strings.Contains(rep.log.String(), "esbuild: no such file\u241b[31m") {
		t.Fatalf("log: %q", rep.log.String())
	}
}

// What the container's exit code means is one table: a code the script gave, the kernel's kill, a time limit, and a
// stream that broke a rule. No text of the container is read for any of them.
func TestBuildExitCodesAndRunErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		code int
		err  error
		want jobs.Code
	}{
		"the script says the build failed":       {exitBuildFailed, nil, jobs.CodeBuildFailed},
		"the script says it ran out of room":     {exitNoRoom, nil, jobs.CodeBuildNoRoom},
		"the script saw the kernel's kill":       {exitOutOfMemory, nil, jobs.CodeBuildOutOfMemory},
		"the container was killed by the kernel": {exitKilled, nil, jobs.CodeBuildOutOfMemory},
		"the script found no archive":            {exitNoArchive, nil, jobs.CodeBuildNoArchive},
		"an exit code nobody knows":              {7, nil, jobs.CodeBuildFailed},
		"the sources could not be unpacked":      {exitUnpackFailed, nil, jobs.CodeBuilderError},
		"the time limit":                         {0, ErrTimeout, jobs.CodeBuildTimeLimit},
		"more output than the limit":             {0, ErrOutputLimit, jobs.CodeArchivesTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			repo := newRepo(t)

			for file, content := range goodFiles(plainPackage) {
				repo.write(file, content)
			}

			repo.commit("one")
			git(t, repo.dir, "tag", "v1")

			h, b := newHost(t)

			h.path = fakePnpmWithCLI(t, fakeCLI)
			h.replace = func(_ context.Context, spec Spec) (int, error, bool) {
				if stageName(spec) != "build" {
					return 0, nil, false
				}

				return tc.code, tc.err, true
			}

			_, err := b.Run(context.Background(), jobOf(repo, "v1", "p"), &fakeReporter{})

			var failure *Failure

			if !errors.As(err, &failure) || failure.Code != tc.want {
				t.Fatalf("err = %v, want code %q", err, tc.want)
			}
		})
	}
}

type archiveMember struct {
	name  string
	typ   byte
	body  string
	size  int64
	link  string
	extra map[string]string
}

func tarStream(t *testing.T, members ...archiveMember) []byte {
	t.Helper()

	var buf bytes.Buffer

	w := tar.NewWriter(&buf)

	for _, m := range members {
		typ := m.typ

		if typ == 0 {
			typ = tar.TypeReg
		}

		size := int64(len(m.body))

		if m.size != 0 {
			size = m.size
		}

		header := &tar.Header{Name: m.name, Typeflag: typ, Size: size, Mode: 0o644, Linkname: m.link, PAXRecords: m.extra}

		if typ != tar.TypeReg {
			header.Size = 0
		}

		if err := w.WriteHeader(header); err != nil {
			t.Fatal(err)
		}

		if typ == tar.TypeReg {
			if _, err := io.WriteString(w, m.body); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

// The stream of the build is read as hostile: only plain files with the names that were asked for, each once, each under
// its cap and all under theirs.
func TestCollectArchivesRefusesWhatABuildMayNotHandBack(t *testing.T) {
	names := map[string]string{"p-aarch64.zip": "aarch64", "p-mips.zip": "mips", "p-mipsel.zip": "mipsel"}
	good := archiveMember{name: "p-mips.zip", body: "zip"}
	big := strings.Repeat("x", jobs.MaxArchiveBytes)

	for name, tc := range map[string]struct {
		members []archiveMember
		want    error
	}{
		"a name that climbs out":           {[]archiveMember{{name: "../x.zip", body: "zip"}}, errNoArchive},
		"an absolute name":                 {[]archiveMember{{name: "/etc/p-mips.zip", body: "zip"}}, errNoArchive},
		"a name in a folder":               {[]archiveMember{{name: "d/p-mips.zip", body: "zip"}}, errNoArchive},
		"a name with a dot slash":          {[]archiveMember{{name: "./p-mips.zip", body: "zip"}}, errNoArchive},
		"a name that was not asked for":    {[]archiveMember{{name: "other.zip", body: "zip"}}, errNoArchive},
		"the same name twice":              {[]archiveMember{good, good}, errNoArchive},
		"an empty archive":                 {[]archiveMember{{name: "p-mips.zip"}}, errNoArchive},
		"a size that is more than the cap": {[]archiveMember{{name: "p-mips.zip", body: big + "x"}}, errArchivesTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			stream := tarStream(t, tc.members...)

			_, err := collectArchives(bytes.NewReader(stream), dir, names)

			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// A header can say "link" or "folder" and still claim a size: a size alone must not make it an archive.
func TestCollectArchivesRefusesATypeThatClaimsASize(t *testing.T) {
	for name, typ := range map[string]byte{
		"a symbolic link":   tar.TypeSymlink,
		"a hard link":       tar.TypeLink,
		"a folder":          tar.TypeDir,
		"a device":          tar.TypeChar,
		"a block device":    tar.TypeBlock,
		"a fifo":            tar.TypeFifo,
		"a contiguous file": tar.TypeCont,
	} {
		t.Run(name, func(t *testing.T) {
			stream := tarStream(t, archiveMember{name: "p.zip", body: "12345"})

			// The type byte and the checksum that covers it.
			stream[156] = typ

			sum := 0

			for i, b := range stream[:512] {
				if i >= 148 && i < 156 {
					b = ' '
				}

				sum += int(b)
			}

			copy(stream[148:156], fmt.Sprintf("%06o\x00 ", sum))

			if _, err := collectArchives(bytes.NewReader(stream), t.TempDir(), map[string]string{"p.zip": ""}); !errors.Is(err, errNoArchive) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// The total is a cap of its own: three archives at the cap each are the most a job may hand back.
func TestCollectArchivesCapsTheTotal(t *testing.T) {
	names := map[string]string{"a.zip": "a", "b.zip": "b", "c.zip": "c", "d.zip": "d"}
	big := strings.Repeat("x", jobs.MaxArchiveBytes)
	stream := tarStream(t, archiveMember{name: "a.zip", body: big}, archiveMember{name: "b.zip", body: big},
		archiveMember{name: "c.zip", body: big}, archiveMember{name: "d.zip", body: "x"})

	if _, err := collectArchives(bytes.NewReader(stream), t.TempDir(), names); !errors.Is(err, errArchivesTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

func TestCollectArchivesKeepsTheBytesUnderNamesOfItsOwn(t *testing.T) {
	names := map[string]string{"p-aarch64.zip": "aarch64", "p-mips.zip": "mips"}
	dir := t.TempDir()
	stream := tarStream(t, archiveMember{name: "p-mips.zip", body: "second"}, archiveMember{name: "p-aarch64.zip", body: "first"})

	got, err := collectArchives(bytes.NewReader(stream), dir, names)
	if err != nil {
		t.Fatal(err)
	}

	if len(got) != 2 || got[0].Target != "mips" || got[1].Target != "aarch64" {
		t.Fatalf("archives: %+v", got)
	}

	for _, archive := range got {
		info, statErr := os.Stat(archive.Path)

		if statErr != nil || info.Mode().Perm()&0o044 != 0o044 {
			t.Fatalf("archive is not readable by the container's user: %s (%v, %v)", archive.Path, info, statErr)
		}
	}

	entries, _ := os.ReadDir(dir)
	files := []string{}

	for _, e := range entries {
		files = append(files, e.Name())
	}

	slices.Sort(files)

	if !slices.Equal(files, []string{"archive-aarch64.zip", "archive-mips.zip"}) || fileText(t, filepath.Join(dir, "archive-mips.zip")) != "second" {
		t.Fatalf("files: %v", files)
	}
}

// A stream that stops short is no archive, not a short one.
func TestCollectArchivesRefusesAStreamThatStopsInTheMiddleOfAFile(t *testing.T) {
	stream := tarStream(t, archiveMember{name: "p.zip", body: strings.Repeat("x", 4096)})

	_, err := collectArchives(bytes.NewReader(stream[:700]), t.TempDir(), map[string]string{"p.zip": ""})

	if !errors.Is(err, errNoArchive) {
		t.Fatalf("err = %v", err)
	}
}

func TestReadFactsTakesNameAndVersionFromTheManifestAndNothingElse(t *testing.T) {
	snapshot := func(files map[string]string, links map[string]string) string {
		var buf bytes.Buffer

		w := tar.NewWriter(&buf)

		for name, body := range files {
			if err := w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: int64(len(body)), Mode: 0o644}); err != nil {
				t.Fatal(err)
			}

			_, _ = io.WriteString(w, body)
		}

		for name, target := range links {
			if err := w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: target}); err != nil {
				t.Fatal(err)
			}
		}

		_ = w.Close()

		path := filepath.Join(t.TempDir(), "snapshot.tar")

		if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}

		return path
	}

	manifest := func(name, version string) string {
		return `{"name": "` + name + `", "version": "` + version + `"}`
	}

	for name, tc := range map[string]struct {
		files   map[string]string
		links   map[string]string
		folder  string
		want    pluginFacts
		wantErr bool
	}{
		"a plugin in a folder":           {files: map[string]string{"p/manifest.json": manifest("a-b", "1.0.0")}, folder: "p", want: pluginFacts{name: "a-b", version: "1.0.0"}},
		"a plugin at the root":           {files: map[string]string{"manifest.json": manifest("a", "2")}, want: pluginFacts{name: "a", version: "2"}},
		"a backend script":               {files: map[string]string{"manifest.json": manifest("a", "1"), "package.json": backendPackage}, want: pluginFacts{name: "a", version: "1", hasBackend: true}},
		"an empty backend script":        {files: map[string]string{"manifest.json": manifest("a", "1"), "package.json": `{"mndw": {"backendBuildScript": ""}}`}, want: pluginFacts{name: "a", version: "1"}},
		"a script that is no text":       {files: map[string]string{"manifest.json": manifest("a", "1"), "package.json": `{"mndw": {"backendBuildScript": 5}}`}, want: pluginFacts{name: "a", version: "1"}},
		"the manifest of another folder": {files: map[string]string{"q/manifest.json": manifest("a", "1")}, folder: "p", wantErr: true},
		"no manifest":                    {files: map[string]string{"package.json": plainPackage}, wantErr: true},
		"a manifest that is a link":      {links: map[string]string{"manifest.json": "other.json"}, files: map[string]string{"other.json": manifest("a", "1")}, wantErr: true},
		"a name with a capital":          {files: map[string]string{"manifest.json": manifest("Ping", "1")}, wantErr: true},
		"a name with a slash":            {files: map[string]string{"manifest.json": manifest("a/b", "1")}, wantErr: true},
		"a name that starts with a dash": {files: map[string]string{"manifest.json": manifest("-a", "1")}, wantErr: true},
		"a name over 64 characters":      {files: map[string]string{"manifest.json": manifest(strings.Repeat("a", 65), "1")}, wantErr: true},
		"a version with a space":         {files: map[string]string{"manifest.json": manifest("a", "1 0")}, wantErr: true},
		"a version that is empty":        {files: map[string]string{"manifest.json": manifest("a", "")}, wantErr: true},
		"a name that is a number":        {files: map[string]string{"manifest.json": `{"name": 5, "version": "1"}`}, wantErr: true},
		// A JSON reader that ignores the case of a key would take "NAME" for the name; JSON.parse in the CLI does not.
		"a key in another case":          {files: map[string]string{"manifest.json": `{"name": "good", "NAME": "evil", "version": "1"}`}, want: pluginFacts{name: "good", version: "1"}},
		"a manifest that is no JSON":     {files: map[string]string{"manifest.json": "{"}, wantErr: true},
		"a package.json that is no JSON": {files: map[string]string{"manifest.json": manifest("a", "1"), "package.json": "["}, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := readFacts(snapshot(tc.files, tc.links), tc.folder)

			if (err != nil) != tc.wantErr || (err == nil && got != tc.want) {
				t.Fatalf("facts = %+v, err = %v", got, err)
			}
		})
	}
}

// A file that the builder cannot write is the builder's error, never the author's: no archive is "missing" because
// the disk of the builder is full or locked.
func TestAnArchiveThatCannotBeKeptIsTheBuildersOwnError(t *testing.T) {
	stream := tarStream(t, archiveMember{name: "p.zip", body: "zip"})
	dir := filepath.Join(t.TempDir(), "gone")

	_, err := collectArchives(bytes.NewReader(stream), dir, map[string]string{"p.zip": ""})

	if err == nil || errors.Is(err, errNoArchive) || errors.Is(err, errArchivesTooLarge) {
		t.Fatalf("err = %v", err)
	}

	repo := newRepo(t)

	for name, content := range goodFiles(plainPackage) {
		repo.write(name, content)
	}

	repo.commit("one")
	git(t, repo.dir, "tag", "v1")

	h, b := newHost(t)

	h.path = fakePnpmWithCLI(t, fakeCLI)
	h.replace = func(_ context.Context, spec Spec) (int, error, bool) {
		if stageName(spec) != "build" {
			return 0, nil, false
		}

		// The job folder cannot be written; the container hands back a good archive.
		for _, m := range spec.Mounts {
			if m.Target == "/mndw/in/source.tar" {
				folder := filepath.Dir(m.Source)

				if err := os.Chmod(folder, 0o500); err != nil {
					t.Error(err)
				}

				t.Cleanup(func() { _ = os.Chmod(folder, 0o700) })
			}
		}

		_, _ = spec.Stdout.Write(tarStream(t, archiveMember{name: "ping-widget.zip", body: "zip"}))

		return 0, nil, true
	}

	_, runErr := b.Run(context.Background(), jobOf(repo, "v1", "p"), &fakeReporter{})

	var failure *Failure

	if runErr == nil || errors.As(runErr, &failure) {
		t.Fatalf("err = %v: the builder's own fault must not be a code of the author's", runErr)
	}
}
