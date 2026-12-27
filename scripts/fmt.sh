#!/bin/sh
# Formats Go files: gofmt, then go-blanklr (blank lines between statements of different kinds).
#
# Usage: sh scripts/fmt.sh [--check] [path ...]
#   path     a Go file or a directory; with no path the whole repository is used
#   --check  only list the files that would change and exit 1 if there are any
#
# Exit codes: 0 done / nothing to change, 1 --check found files to change, 2 bad use or a tool error,
# 3 go-blanklr is not available (nothing was formatted).
#
# go-blanklr comes from the `tool` line in go.mod. Until that line exists (it needs a pushed mndw commit),
# the script builds it from a local mndw checkout: MNDW_DIR, default ../mndw next to this repository.
set -eu

here=$(pwd)
root=$(cd "$(dirname "$0")/.." && pwd)
mode=-w

if [ "${1:-}" = "--check" ]; then
	mode=--check
	shift
fi

if [ "$#" -eq 0 ]; then
	set -- "$root"
fi

# go-blanklr may run from another directory, so every path becomes absolute here.
paths=""
for p in "$@"; do
	case $p in
	/*) ;;
	*) p=$here/$p ;;
	esac
	if [ ! -e "$p" ]; then
		echo "fmt.sh: no such file or directory: $p" >&2
		exit 2
	fi
	paths="$paths $p"
done

cd "$root"

if grep -q 'tooling/go-blanklr' go.mod; then
	# paths are plain absolute paths without spaces or glob characters in this repository
	# shellcheck disable=SC2086
	exec go tool go-blanklr $mode $paths
fi

mndw_dir=${MNDW_DIR:-$root/../mndw}

if [ -f "$mndw_dir/tooling/go-blanklr/main.go" ]; then
	# Run from its own folder, go-blanklr starts with and without GOWORK=off (the final checks set it).
	cd "$mndw_dir/tooling/go-blanklr"
	# shellcheck disable=SC2086
	exec go run . $mode $paths
fi

echo "fmt.sh: go-blanklr is not available." >&2
echo "  go.mod has no tool line for it yet, and there is no mndw checkout at $mndw_dir." >&2
echo "  Set MNDW_DIR to a local mndw checkout, or add this line to go.mod: tool github.com/eralde/mndw/tooling/go-blanklr" >&2
exit 3
