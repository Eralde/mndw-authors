#!/bin/sh
# Checks every toolchain archive against image/toolchains.lock and only then unpacks them, as one step of the image
# build (the Containerfile runs it). No archive is unpacked until every one has passed, so a wrong or missing file
# stops the build before anything is on the disk. It then drops what no stage uses, to keep the image small.
#
# Usage: unpack.sh <lock> <arch> <folder with the archives> <output folder>
#   The archives are named <name>-<arch as the lock says it> (go-arm64, pnpm-all); the output gets one folder
#   per name (node, go, zig, nim, pnpm).
#
# What is dropped, and why it is safe:
#   node   npm, corepack (a package manager that downloads at run time), the C headers and the docs
#   go     the standard library's test data, the language tests, the API files and the miscellaneous folder
#   nim    only bin/nim, its library and its configuration (no nimble, atlas or other tools)
set -eu

lock=$1
arch=$2
archives=$3
out=$4

here=$(dirname "$0")
lib="$here/lock.sh"

names=$(sh "$lib" archives "$lock")

for name in $names; do
	record=$(sh "$lib" archive "$lock" "$name" "$arch") || {
		echo "unpack: $name has no archive for $arch in the lock" >&2

		exit 1
	}

	# shellcheck disable=SC2086
	set -- $record

	file="$archives/$name-$2"

	sh "$lib" verify "$lock" "$name" "$arch" "$file" >&2 || {
		echo "unpack: $name did not pass its check; nothing was unpacked" >&2

		exit 1
	}
done

mkdir -p "$out"

for name in $names; do
	record=$(sh "$lib" archive "$lock" "$name" "$arch")

	# shellcheck disable=SC2086
	set -- $record

	mkdir -p "$out/$name"

	# Each archive holds one top folder (node-v22…, go, zig-…, nim-…, package).
	tar -x -f "$archives/$name-$2" -C "$out/$name" --strip-components=1 --no-same-owner
done

rm -r -f "$out/node/include" "$out/node/share" "$out/node/lib/node_modules" "$out/node/bin/npm" "$out/node/bin/npx" \
	"$out/node/bin/corepack"
rm -r -f "$out/go/test" "$out/go/misc" "$out/go/api" "$out/go/doc"

if [ -d "$out/go/src" ]; then
	find "$out/go/src" -type d -name testdata -prune -exec rm -r -f {} +
fi

# Nim compiles with bin/nim, lib and config; nimble and atlas would download packages, and the rest is tools.
for entry in "$out/nim"/*; do
	case ${entry##*/} in
	bin | lib | config) ;;
	*) rm -r -f "$entry" ;;
	esac
done

for entry in "$out/nim/bin"/*; do
	[ "${entry##*/}" = nim ] || rm -r -f "$entry"
done
