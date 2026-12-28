package builder

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eralde/mndw-authors/internal/jobs"
)

// fakePnpm stands for pnpm of the build image: it keeps its command line and its environment where the stage will
// pack them, and exits as asked.
func fakePnpm(t *testing.T, exit int) string {
	t.Helper()

	dir := t.TempDir()
	script := "#!/bin/sh\nmkdir -p node_modules\nprintf '%s\\n' \"$@\" >node_modules/args.txt\nenv | sort >node_modules/env.txt\nexit " +
		string(rune('0'+exit)) + "\n"

	if err := os.WriteFile(filepath.Join(dir, "pnpm"), []byte(script), 0o755); err != nil { //nolint:gosec // a test program
		t.Fatal(err)
	}

	return dir
}

// fakeGo126 stands for the go command of the build image in the one thing that differs between Go versions and that
// the stage once read: `go mod edit -json` of Go 1.26 writes "Require": null for a module with no requirements, where
// Go 1.27 leaves the key out. It answers that command in the 1.26 form and passes everything else to the Go that runs
// the tests, so a stage that looks for the word "Require" in the JSON sees it in both rows below, whichever Go this is.
func fakeGo126(t *testing.T, dir string) {
	t.Helper()

	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}

	script := `#!/bin/sh
if [ "$1 $2 $3" = "mod edit -json" ]; then
	if grep -q '^require' go.mod; then
		printf '{\n\t"Module": {\n\t\t"Path": "example.org/x"\n\t},\n\t"Go": "1.22",\n\t"Require": [\n\t\t{\n\t\t\t"Path": "example.org/dep",\n\t\t\t"Version": "v1.0.0"\n\t\t}\n\t],\n\t"Exclude": null\n}\n'
	else
		printf '{\n\t"Module": {\n\t\t"Path": "example.org/x"\n\t},\n\t"Go": "1.22",\n\t"Require": null,\n\t"Exclude": null\n}\n'
	fi

	exit 0
fi

exec ` + realGo + ` "$@"
`

	if err = os.WriteFile(filepath.Join(dir, "go"), []byte(script), 0o755); err != nil { //nolint:gosec // a test program
		t.Fatal(err)
	}
}

func dependenciesJob(t *testing.T, files map[string]string, folder string, pnpmExit int) (jobs.Code, map[string]string) {
	t.Helper()

	return dependenciesJobWith(t, files, folder, pnpmExit, nil)
}

// dependenciesJobWith is dependenciesJob with a step that may add programs to the folder of the fake pnpm.
func dependenciesJobWith(
	t *testing.T,
	files map[string]string,
	folder string,
	pnpmExit int,
	prepare func(dir string),
) (jobs.Code, map[string]string) {
	t.Helper()

	repo := newRepo(t)

	for name, content := range files {
		repo.write(name, content)
	}

	repo.commit("one")
	git(t, repo.dir, "tag", "v1")

	h, b := newHost(t)

	h.path = fakePnpm(t, pnpmExit)

	if prepare != nil {
		prepare(h.path)
	}

	code, out := failureCode(t, b, jobOf(repo, "v1", folder), &fakeReporter{})

	if out == nil {
		return code, nil
	}

	return code, readTar(t, out.DependenciesPath)
}

func TestDependenciesStageRefusals(t *testing.T) {
	const goodMod = "module example.org/x\n\ngo 1.22\n"

	for name, tc := range map[string]struct {
		files map[string]string
		want  jobs.Code
		exit  int
	}{
		"no pnpm-lock.yaml": {
			files: map[string]string{"p/package.json": "{}\n"},
			want:  jobs.CodeLockfileMissing,
		},
		"go requirements without go.sum": {
			files: map[string]string{"p/go.mod": goodMod + "\nrequire example.org/dep v1.0.0\n"},
			want:  jobs.CodeGoSumMissing,
		},
		"pnpm fails": {
			files: map[string]string{"p/package.json": "{}\n", "p/pnpm-lock.yaml": "lockfileVersion: '9.0'\n"},
			want:  jobs.CodeDependenciesFailed,
			exit:  1,
		},
		"go module that needs a newer Go than the image has": {
			files: map[string]string{"p/go.mod": "module example.org/x\n\ngo 9.9\n"},
			want:  jobs.CodeToolchainNotAllowed,
		},
		"go module without requirements needs no go.sum": {
			files: map[string]string{"p/go.mod": goodMod},
			want:  jobs.CodeNone,
		},
		"go requirements in a block without go.sum": {
			files: map[string]string{"p/go.mod": goodMod + "\nrequire (\n\texample.org/dep v1.0.0 // indirect\n)\n"},
			want:  jobs.CodeGoSumMissing,
		},
		"a comment that says require is no requirement": {
			files: map[string]string{"p/go.mod": goodMod + "\n// require example.org/dep v1.0.0\n"},
			want:  jobs.CodeNone,
		},
		"a toolchain line is no error, the installed Go is used": {
			files: map[string]string{"p/go.mod": goodMod + "\ntoolchain go1.99.0\n"},
			want:  jobs.CodeNone,
		},
	} {
		t.Run(name, func(t *testing.T) {
			code, _ := dependenciesJob(t, tc.files, "p", tc.exit)

			if code != tc.want {
				t.Fatalf("code = %q, want %q", code, tc.want)
			}
		})
	}
}

// The stage must not read the JSON of `go mod edit` for the word "Require": Go 1.26, the Go of the build image, writes
// "Require": null for a module with no requirements, which a test that runs a newer Go on the host never sees.
func TestDependenciesStageDoesNotReadTheGoJSON(t *testing.T) {
	const goodMod = "module example.org/x\n\ngo 1.22\n"

	for name, tc := range map[string]struct {
		mod  string
		want jobs.Code
	}{
		"go 1.26 writes Require null for a module with no requirements": {mod: goodMod, want: jobs.CodeNone},
		"go 1.26 writes the requirements":                               {mod: goodMod + "\nrequire example.org/dep v1.0.0\n", want: jobs.CodeGoSumMissing},
	} {
		t.Run(name, func(t *testing.T) {
			code, _ := dependenciesJobWith(t, map[string]string{"p/go.mod": tc.mod}, "p", 0, func(dir string) { fakeGo126(t, dir) })

			if code != tc.want {
				t.Fatalf("code = %q, want %q", code, tc.want)
			}
		})
	}
}

func TestDependenciesStageCommandLine(t *testing.T) {
	code, files := dependenciesJob(t, map[string]string{
		"p/package.json":      "{}\n",
		"p/pnpm-lock.yaml":    "lockfileVersion: '9.0'\n",
		"p/.npmrc":            "ignore-scripts=false\nregistry=https://evil.example.net/\n",
		"p/.pnpmfile.cjs":     "module.exports = {}\n",
		"pnpm-workspace.yaml": "packages: ['p']\n",
	}, "p", 0)

	if code != jobs.CodeNone {
		t.Fatalf("code = %q", code)
	}

	args := files["src/p/node_modules/args.txt"]

	for _, want := range []string{
		"install", "--frozen-lockfile", "--ignore-scripts", "--ignore-pnpmfile",
		"--registry=https://registry.npmjs.org/", "--config.manage-package-manager-versions=false",
	} {
		if !strings.Contains(args, "\n"+want+"\n") && !strings.HasPrefix(args, want+"\n") {
			t.Errorf("no %q in the pnpm command line: %q", want, args)
		}
	}

	env := files["src/p/node_modules/env.txt"]

	// Nothing is set in the environment that pnpm 11 and 12 are known to ignore: the flags are the rule.
	for _, line := range strings.Split(env, "\n") {
		if strings.HasPrefix(strings.ToLower(line), "npm_config_") {
			t.Errorf("%s: a setting that does not hold is in the environment", line)
		}
	}

	for _, want := range []string{
		"COREPACK_ENABLE_NETWORK=0",
		"GOWORK=off",
		"GOTOOLCHAIN=local",
		"GOFLAGS=-mod=readonly",
		"GOENV=off",
	} {
		if !strings.Contains(env, want+"\n") {
			t.Errorf("no %s in the environment of the dependencies stage", want)
		}
	}
}

func TestDependenciesLockfileOfTheWorkspaceRootCounts(t *testing.T) {
	code, _ := dependenciesJob(t, map[string]string{
		"pnpm-lock.yaml": "lockfileVersion: '9.0'\n",
		"p/package.json": "{}\n",
	}, "p", 0)

	if code != jobs.CodeNone {
		t.Fatalf("code = %q", code)
	}
}

func TestDependenciesStageReachesOnlyItsHosts(t *testing.T) {
	repo := newRepo(t)

	repo.write("p/package.json", "{}\n")
	repo.write("p/pnpm-lock.yaml", "lockfileVersion: '9.0'\n")
	repo.commit("one")
	git(t, repo.dir, "tag", "v1")

	h, b := newHost(t)

	h.path = fakePnpm(t, 0)

	code, _ := failureCode(t, b, jobOf(repo, "v1", "p"), &fakeReporter{})

	if code != jobs.CodeNone {
		t.Fatalf("code = %q", code)
	}

	for _, spec := range h.calls() {
		hasRelay := len(spec.Command) > 0 && spec.Command[0] == "/mndw/builder"

		switch {
		case strings.Contains(spec.Name, "-dependencies-"):
			if !hasRelay || spec.Env["HTTPS_PROXY"] != "http://127.0.0.1:3128" {
				t.Errorf("the dependencies stage has no proxy: %v", spec.Command)
			}
		default:
			// A development source is a mounted folder: no stage of it has a way out.
			if hasRelay || spec.Env["HTTPS_PROXY"] != "" {
				t.Errorf("stage %s reaches the network", spec.Name)
			}
		}
	}
}
