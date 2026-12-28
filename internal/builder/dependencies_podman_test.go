//go:build buildimage

package builder

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eralde/mndw-authors/internal/jobs"
)

// This test needs the build image, the one that has pnpm and Go: the dependencies stage cannot run without them, and
// no image like that existed on the computer where the stage was written. It is kept behind its own tag so that the
// run of the other container tests stays green, and it FAILS, never skips, when the image is not named:
//
//	MNDW_BUILD_IMAGE=<image> go test -tags 'podman buildimage' -run TestBuildImageDependencies ./internal/builder/
//
// It checks what a fake pnpm and the Go of the computer that runs the tests cannot: that the author's own files (.npmrc,
// .pnpmfile.cjs, a package script) do not change what the stage runs, and what the Go of the image does with the three
// kinds of go.mod that matter: no requirements (no go.sum is needed), a toolchain line (nothing is fetched, the
// installed Go is used) and a go line newer than the installed Go (refused).
func TestBuildImageDependencies(t *testing.T) {
	image := os.Getenv("MNDW_BUILD_IMAGE")

	if image == "" {
		t.Fatal("MNDW_BUILD_IMAGE is not set: this test needs the build image with pnpm and Go on this computer, and " +
			"the tests never pull one")
	}

	if err := exec.Command("podman", "image", "exists", image).Run(); err != nil {
		t.Fatalf("image %q is not on this computer", image)
	}

	exe := filepath.Join(t.TempDir(), "builder")
	build := exec.Command("go", "build", "-o", exe, "../../cmd/mndw-authors-builder")

	build.Env = append(os.Environ(), "CGO_ENABLED=0")

	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the relay: %v\n%s", err, out)
	}

	repo := newRepo(t)

	repo.write("p/package.json", `{"name":"p","version":"1.0.0","scripts":{"postinstall":"mkdir -p node_modules && touch node_modules/ran-script"}}`+"\n")
	repo.write("p/pnpm-lock.yaml", "lockfileVersion: '9.0'\n\nsettings:\n  autoInstallPeers: true\n  excludeLinksFromLockfile: false\n\nimporters:\n\n  .: {}\n")
	repo.write("p/.npmrc", "ignore-scripts=false\nregistry=https://evil.example.net/\nscript-shell=/bin/false\n")
	repo.write("p/.pnpmfile.cjs", "require('fs').mkdirSync('node_modules', {recursive: true}); require('fs').writeFileSync('node_modules/ran-pnpmfile', '');\nmodule.exports = {}\n")
	repo.write("q/go.mod", "module example.org/q\n\ngo 1.22\n\ntoolchain go1.99.0\n")
	repo.write("r/go.mod", "module example.org/r\n\ngo 1.22\n")
	repo.write("s/go.mod", "module example.org/s\n\ngo 1.99\n")
	repo.commit("one")
	git(t, repo.dir, "tag", "v1")

	b, err := New(Options{
		WorkDir:    filepath.Join(t.TempDir(), "work"),
		Image:      image,
		Executable: exe,
		Dev:        true,
		Runner:     &PodmanRunner{},
		Logger:     newTestLogger(),
		Limits:     DefaultLimits,
	})
	if err != nil {
		t.Fatal(err)
	}

	code, out := failureCode(t, b, jobOf(repo, "v1", "p"), &fakeReporter{})

	if code != jobs.CodeNone {
		t.Fatalf("code = %q, want the install to finish with the author's files ignored", code)
	}

	for name := range readTar(t, out.DependenciesPath) {
		if strings.HasSuffix(name, "ran-script") || strings.HasSuffix(name, "ran-pnpmfile") {
			t.Fatalf("a file of the author ran: %s", name)
		}
	}

	// A module with no requirements needs no go.sum. (Go 1.26 writes "Require": null in the JSON of go mod edit: a stage
	// that looked for the word refused every plugin whose backend uses only the standard library.)
	if code, _ = failureCode(t, b, jobOf(repo, "v1", "r"), &fakeReporter{}); code != jobs.CodeNone {
		t.Fatalf("a module with no requirements: code = %q, want none", code)
	}

	// A toolchain line names a Go that the image does not have. GOTOOLCHAIN=local is no error for that: the installed
	// Go is used and nothing is fetched, so the stage goes on and the tar holds no toolchain.
	code, out = failureCode(t, b, jobOf(repo, "v1", "q"), &fakeReporter{})

	if code != jobs.CodeNone {
		t.Fatalf("a toolchain line: code = %q, want none", code)
	}

	for name := range readTar(t, out.DependenciesPath) {
		if strings.Contains(name, "toolchain") {
			t.Fatalf("a toolchain was fetched: %s", name)
		}
	}

	// A go line newer than the installed Go cannot be built: that is the refusal.
	if code, _ = failureCode(t, b, jobOf(repo, "v1", "s"), &fakeReporter{}); code != jobs.CodeToolchainNotAllowed {
		t.Fatalf("a go line newer than the image's Go: code = %q, want %q", code, jobs.CodeToolchainNotAllowed)
	}
}
