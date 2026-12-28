#!/bin/sh
# Makes the build image for plugins of mndw level 0.8 from the pinned sources of image/toolchains.lock.
#
# Usage: sh image/build.sh [--arch amd64|arm64] [--tag <name>] [--cache <folder>] [--pull-base]
#
#   --arch       the image's architecture (default: this machine's). A build for the other one runs under
#                emulation and is slow.
#   --tag        the image name (default: localhost/mndw-build:0.8-<arch>)
#   --cache      where downloaded archives are kept, named by their checksum (default: ~/.cache/mndw-authors/image)
#   --pull-base  run `podman pull` of the base image by its digest first. Without it a missing base image is
#                refused and the command to pull it is printed.
#
# It refuses, before it downloads or builds anything, when: the architecture is unknown, the lock breaks its rules
# (a missing or malformed checksum, an unpinned base image), the lockfile of the check CLI is missing, does not hold
# the CLI the lock names or holds a package that is not checked by an npm integrity, podman is not installed, or the
# base image for this architecture is not on this machine. Every archive is checked against its checksum (and its
# size, where known) after the download and again each time it is used from the cache; one that does not match is
# removed and never unpacked. The build itself checks them once more, inside the container, before it unpacks any.
#
# The build runs with --no-cache: podman would otherwise reuse the layer of the package install from an earlier
# build, and a rebuild made to get a newer git would keep the old one without a word.
#
# Environment (for tests): MNDW_PODMAN (default podman), MNDW_CURL (default curl).
set -eu

here=$(cd "$(dirname "$0")" && pwd)
lock=$here/toolchains.lock
lib=$here/lock.sh
podman=${MNDW_PODMAN:-podman}
curl=${MNDW_CURL:-curl}

arch=
tag=
cache=
pull_base=

usage() {
	sed -n '2,/^set -eu/p' "$0" | sed -e '$d' -e 's/^# \{0,1\}//' >&2
}

refuse() {
	echo "build: $*" >&2

	exit 1
}

while [ $# -gt 0 ]; do
	case $1 in
	--arch)
		[ $# -ge 2 ] || {
			usage

			exit 2
		}

		arch=$2
		shift 2
		;;
	--tag)
		[ $# -ge 2 ] || {
			usage

			exit 2
		}

		tag=$2
		shift 2
		;;
	--cache)
		[ $# -ge 2 ] || {
			usage

			exit 2
		}

		cache=$2
		shift 2
		;;
	--pull-base)
		pull_base=1
		shift
		;;
	-h | --help)
		usage

		exit 0
		;;
	*)
		echo "build: unknown option $1" >&2
		usage

		exit 2
		;;
	esac
done

if [ -z "$arch" ]; then
	case $(uname -m) in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*)
		echo "build: this machine's architecture $(uname -m) is not one the image is made for; use --arch amd64 or --arch arm64" >&2

		exit 2
		;;
	esac
fi

case $arch in
amd64 | arm64) ;;
*)
	echo "build: unknown architecture $arch (use amd64 or arm64)" >&2

	exit 2
	;;
esac

# 1. The lock must follow its rules: nothing is fetched on a file that does not.
problems=$(sh "$lib" validate "$lock") || {
	echo "$problems" >&2

	refuse "$lock breaks its rules (above); nothing was downloaded"
}

level=$(sh "$lib" level "$lock")
base=$(sh "$lib" base "$lock")

# 2. The check CLI is pinned by a lockfile that only a networked command can make; without it there is nothing to
#    install from.
cli_dir=$here/check-cli/$level
lockfile=$cli_dir/pnpm-lock.yaml

# shellcheck disable=SC2046
set -- $(sh "$lib" npm "$lock" @mndw/cli)

cli_version=$1
cli_integrity=$2

if [ ! -f "$lockfile" ]; then
	refuse "$lockfile is missing, so the check CLI is not pinned. Make it once, with the network, from the folder of its package.json:
  cd $cli_dir && npx --yes pnpm@$(sh "$lib" archive "$lock" pnpm "$arch" | awk '{print $1}') install --lockfile-only --ignore-scripts --config.manage-package-manager-versions=false
then read the diff and commit it."
fi

grep -q -F "integrity: $cli_integrity" "$lockfile" ||
	refuse "$lockfile does not hold @mndw/cli $cli_version with the integrity of $lock ($cli_integrity)"

grep -q "^lockfileVersion: '9.0'" "$lockfile" ||
	refuse "$lockfile is not a lockfile of version 9.0, the one pnpm 10 writes"

if grep -q 'tarball:' "$lockfile"; then
	refuse "$lockfile names a package by an address (tarball:) instead of the npm registry"
fi

# Every package comes with the integrity the registry published; a git or directory package has none.
if grep '^ *resolution:' "$lockfile" | grep -q -v 'integrity: sha512-'; then
	refuse "$lockfile holds a package without an npm integrity (sha512) in its resolution; a git or directory package is not accepted"
fi

# 3. The tools of the build and the base image for this architecture, before anything is downloaded. `podman image
#    exists` takes no platform and both architectures share one index digest, so the architecture is read too.
command -v "$podman" >/dev/null 2>&1 || refuse "$podman is not installed"

base_here() {
	"$podman" image exists "$base" && [ "$("$podman" image inspect --format '{{.Architecture}}' "$base")" = "$arch" ]
}

if ! base_here; then
	if [ -n "$pull_base" ]; then
		"$podman" pull --platform "linux/$arch" "$base" || refuse "could not pull $base"

		base_here || refuse "after the pull, the image $base on this machine is not for $arch"
	else
		refuse "the base image for $arch is not on this machine. Pull it once, with the network, then run this again:
  podman pull --platform linux/$arch $base"
	fi
fi

# 4. The archives, checked.
[ -n "$cache" ] || cache=${XDG_CACHE_HOME:-$HOME/.cache}/mndw-authors/image
[ -n "$tag" ] || tag=localhost/mndw-build:$level-$arch

mkdir -p "$cache"

ctx=$(mktemp -d)

trap 'rm -r -f "$ctx"' EXIT

mkdir -p "$ctx/archives"

for name in $(sh "$lib" archives "$lock"); do
	record=$(sh "$lib" archive "$lock" "$name" "$arch")

	# shellcheck disable=SC2086
	set -- $record

	version=$1
	recorded_arch=$2
	checksum=$3
	url=$5

	file=$cache/${checksum#*:}

	if [ -f "$file" ] && ! sh "$lib" verify "$lock" "$name" "$arch" "$file" >/dev/null; then
		echo "build: the cached $name file does not match the lock; fetching it again" >&2

		rm -f "$file"
	fi

	if [ ! -f "$file" ]; then
		command -v "$curl" >/dev/null 2>&1 || refuse "$curl is needed to fetch $name and is not installed"

		echo "build: fetching $name $version ($recorded_arch) from $url" >&2

		"$curl" --fail --location --proto '=https' --proto-redir '=https' --tlsv1.2 --retry 3 --silent --show-error \
			--output "$file.part" "$url" || {
			rm -f "$file.part"

			refuse "could not fetch $url"
		}

		if ! sh "$lib" verify "$lock" "$name" "$arch" "$file.part" >&2; then
			rm -f "$file.part"

			refuse "$name was fetched from $url and does not match the lock; it was removed and nothing was unpacked"
		fi

		mv "$file.part" "$file"
	fi

	ln "$file" "$ctx/archives/$name-$recorded_arch" 2>/dev/null || cp "$file" "$ctx/archives/$name-$recorded_arch"
done

# 5. The build context holds exactly what the Containerfile copies.
cp "$here/Containerfile.mndw-$level" "$here/lock.sh" "$here/unpack.sh" "$lock" "$ctx/"
mkdir -p "$ctx/check-cli"
cp -R "$cli_dir/." "$ctx/check-cli/"

"$podman" build \
	--pull=never \
	--no-cache \
	--platform "linux/$arch" \
	--build-arg "BASE=$base" \
	--build-arg "ARCH=$arch" \
	--file "$ctx/Containerfile.mndw-$level" \
	--tag "$tag" \
	"$ctx"

echo "build: made $tag. Check it:  sh image/check.sh $tag"
