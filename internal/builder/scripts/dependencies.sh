#!/bin/sh
# Stage "dependencies": unpack the snapshot, install the locked dependencies without running any script of theirs,
# and write the folders to keep (every node_modules, the Go module cache) as a tar on stdout. The log goes to stderr.
# The author's text is only the folder and what is in the files; the folder follows "./" and "--" everywhere.
#
# Usage: dependencies.sh <folder>      ("." for the root of the sources)
#
# Exit codes:
#   0   the tar is on stdout
#   14  there was no room
#   31  the plugin has no pnpm-lock.yaml
#   32  a Go module has requirements and no go.sum
#   41  pnpm could not install the locked dependencies
#   42  go could not download the modules
#   43  a go.mod asks for a newer Go than the image has (its go line; a toolchain line is not an error)
#   44  the sources could not be unpacked
set -eu

work=${MNDW_WORK:-/work}
in=${MNDW_IN:-/mndw/in}

folder=$1

mkdir -p "$HOME" "$TMPDIR" "$work/src"

tar -x -o -f "$in/source.tar" -C "$work/src" || exit 44

cd "$work/src/./$folder" || exit 44

# pnpm: the lockfile is the plugin's own or its workspace's, inside the sources.
if [ -f package.json ]; then
	dir=$PWD
	found=

	while :; do
		if [ -f "$dir/pnpm-lock.yaml" ]; then
			found=1

			break
		fi

		[ "$dir" = "$work/src" ] && break

		dir=$(dirname "$dir")
	done

	[ -n "$found" ] || exit 31

	pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile --registry=https://registry.npmjs.org/ \
		--store-dir="$work/pnpm-store" --package-import-method=copy --config.manage-package-manager-versions=false \
		--reporter=append-only >&2 || {
		free=$(df -k "$work" | awk 'NR==2 {print $4}')

		[ "${free:-0}" -lt 1024 ] && exit 14

		exit 41
	}
fi

# Go: every module below the folder, outside node_modules.
find . -name go.mod -type f -not -path '*/node_modules/*' >"$work/gomods.txt"

while IFS= read -r gomod; do
	moddir=$(dirname "$gomod")

	(
		cd "$moddir"

		# The text form is the canonical one: a line that starts with "require". The JSON form is not a safe thing to
		# read here: Go 1.26 writes "Require": null for a module with no requirements and Go 1.27 leaves the key out.
		if go mod edit -print | grep -q '^require[ (]'; then
			[ -f go.sum ] || exit 32
		fi

		go mod download 2>"$work/go-error.txt" || {
			cat "$work/go-error.txt" >&2

			if grep -q 'GOTOOLCHAIN=local' "$work/go-error.txt"; then
				exit 43
			fi

			exit 42
		}
	) || exit $?
done <"$work/gomods.txt"

# What the offline build needs: the folders, relative to the work folder.
cd "$work"
find src -type d -name node_modules -prune -print >"$work/keep.txt"

if [ -d "$work/gomod" ]; then
	echo gomod >>"$work/keep.txt"
fi

if [ -s "$work/keep.txt" ]; then
	exec tar -c -f - -T "$work/keep.txt"
fi

# An empty tar is two blocks of zeros.
exec head -c 1024 /dev/zero
