package builder

import (
	"os"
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

func dependenciesJob(t *testing.T, files map[string]string, folder string, pnpmExit int) (jobs.Code, map[string]string) {
	t.Helper()

	repo := newRepo(t)

	for name, content := range files {
		repo.write(name, content)
	}

	repo.commit("one")
	git(t, repo.dir, "tag", "v1")

	h, b := newHost(t)

	h.path = fakePnpm(t, pnpmExit)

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
	} {
		t.Run(name, func(t *testing.T) {
			code, _ := dependenciesJob(t, tc.files, "p", tc.exit)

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
