//go:build podman && buildimage

package builder

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// buildImage names the build image of image/build.sh. Like TestBuildImageDependencies it fails, never skips, without
// one: a green run means the image was checked.
func buildImage(t *testing.T) string {
	t.Helper()

	image := os.Getenv("MNDW_BUILD_IMAGE")

	if image == "" {
		t.Fatal("MNDW_BUILD_IMAGE is not set: this test needs the build image made by image/build.sh, and the tests never pull one")
	}

	if err := exec.Command("podman", "image", "exists", image).Run(); err != nil {
		t.Fatalf("image %q is not on this computer", image)
	}

	return image
}

// TestBuildImageCheck runs image/check-inside.sh in the image with the flags the builder gives a stage (ContainerArgs
// builds them), once as the image's user and once as a numeric user that has no entry in /etc/passwd. image/check.sh
// starts it. MNDW_CHECK_BUILDS=1 adds the cold builds of Go, Zig and Nim, which take minutes.
func TestBuildImageCheck(t *testing.T) {
	image := buildImage(t)

	imageDir, err := filepath.Abs("../../image")
	if err != nil {
		t.Fatal(err)
	}

	out, err := exec.Command(
		"podman",
		"image",
		"inspect",
		"--format",
		"{{json .Config.Entrypoint}} {{.Config.User}}",
		image,
	).Output()
	if err != nil {
		t.Fatalf("podman image inspect: %v", err)
	}

	if got := strings.TrimSpace(string(out)); got != "null 1000:1000" && got != "[] 1000:1000" {
		t.Errorf("entrypoint and user = %q, want no entrypoint and 1000:1000", got)
	}

	for _, user := range []string{"1000:1000", "54321:54321"} {
		t.Run(user, func(t *testing.T) {
			spec := podmanSpec(image, "mndw-build-check-"+randomName(), "/bin/sh", "/mndw/image/check-inside.sh")

			spec.User = user
			spec.Env = map[string]string{
				"HOME":              "/work/home",
				"TMPDIR":            "/work/tmp",
				"LC_ALL":            "C",
				"MNDW_CHECK_BUILDS": os.Getenv("MNDW_CHECK_BUILDS"),
			}
			spec.Mounts = []Mount{{Source: imageDir, Target: "/mndw/image"}}
			spec.Limits = ContainerLimits{
				Timeout:   15 * time.Minute,
				MemoryMiB: 4096,
				CPUs:      4,
				Pids:      1024,
				WorkMiB:   2048,
				MaxStdout: 1 << 20,
				MaxStderr: 1 << 20,
			}

			var log bytes.Buffer

			spec.Stdout = &log
			spec.Stderr = &log

			code, err := (&PodmanRunner{}).Run(context.Background(), spec)
			if err != nil {
				t.Fatalf("run: %v\n%s", err, log.String())
			}

			t.Log("\n" + log.String())

			if code != 0 {
				t.Fatalf("the check exited %d; the MISSING lines above say what is wrong", code)
			}
		})
	}

	if left := containerLeftovers(t); left != "" {
		t.Errorf("containers left: %s", left)
	}
}
