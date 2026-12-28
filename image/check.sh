#!/bin/sh
# Checks a built build image the way the builder runs a stage: the same flags (internal/builder.ContainerArgs builds
# them: read-only root, no capability, no new privileges, no network, a size-capped /work that cannot run programs),
# once as the image's user and once as a numeric user with no entry in /etc/passwd. Inside, image/check-inside.sh
# names every missing or wrong thing: versions against the lock, the tools of the stages with the options they use,
# the user, setuid files, package managers and download tools, certificates.
#
# Usage: sh image/check.sh <image> [--builds]
#   --builds   also build a hello world with Go, Zig and Nim from cold caches and print the time of each step and the
#              size of the caches (minutes; the numbers the build stage needs to size /work)
#
# It needs Go and the repository's Go modules (it runs one test with the podman and buildimage tags) and podman with
# the image on this machine; it never pulls.
set -eu

here=$(cd "$(dirname "$0")" && pwd)

[ $# -ge 1 ] || {
	sed -n '2,/^set -eu/p' "$0" | sed -e '$d' -e 's/^# \{0,1\}//' >&2

	exit 2
}

image=$1
builds=

if [ "${2:-}" = --builds ]; then
	builds=1
elif [ $# -gt 1 ]; then
	echo "check: unknown option $2" >&2

	exit 2
fi

cd "$here/.."

MNDW_BUILD_IMAGE=$image MNDW_CHECK_BUILDS=$builds exec "${MNDW_GO:-go}" test -tags 'podman buildimage' -count=1 -v \
	-timeout 30m -run '^TestBuildImageCheck$' ./internal/builder/
