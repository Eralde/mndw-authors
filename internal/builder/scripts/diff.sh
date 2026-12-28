#!/bin/sh
# Stage "diffing": the difference between the previous approved snapshot and the new one, as two files in a tar on
# stdout: patch.diff (everything but lockfiles) and lockfiles.diff (pnpm-lock.yaml, go.mod, go.sum). Each file is cut at
# its cap, and a cut leaves an empty marker file (patch.truncated, lockfiles.truncated) next to it: a cut diff never
# looks like "no change". The log goes to stderr.
#
# Both trees are unpacked here, and `git diff --no-index` runs outside any repository with no attributes and no
# external program, so what the author's files say (a "-diff" attribute, a diff driver) cannot hide a change.
#
# Usage: diff.sh <patch cap in bytes> <lockfile cap in bytes>
#
# Exit codes:
#   0   the tar is on stdout
#   14  there was no room
#   44  a snapshot could not be unpacked
#   45  git diff failed
set -eu

work=${MNDW_WORK:-/work}
in=${MNDW_IN:-/mndw/in}

patch_cap=$1
lock_cap=$2

mkdir -p "$HOME" "$TMPDIR"

for side in a b; do
	for part in main locks; do
		mkdir -p "$work/$part/$side"
	done
done

tar -x -o -f "$in/old.tar" -C "$work/main/a" || exit 44
tar -x -o -f "$in/new.tar" -C "$work/main/b" || exit 44

# Lockfiles move to a tree of their own, with their folders, so the two diffs are separate.
for side in a b; do
	(
		cd "$work/main/$side"

		find . \( -name pnpm-lock.yaml -o -name go.mod -o -name go.sum \) -type f -not -path '*/node_modules/*' >"$work/locks-$side.txt"

		if [ -s "$work/locks-$side.txt" ]; then
			tar -c -f - -T "$work/locks-$side.txt" | tar -x -o -f - -C "$work/locks/$side"

			while IFS= read -r name; do
				rm -f -- "$name"
			done <"$work/locks-$side.txt"
		fi
	)
done

mkdir -p "$work/out"

make_diff() {
	tree=$1
	cap=$2
	name=$3

	# git exits 1 when the trees differ; 2 and more is a failure.
	rc=0

	(cd "$work/$tree" && git diff --no-index --no-ext-diff --no-textconv --no-color --no-renames --no-prefix -- a b) >"$work/$name.full" || rc=$?

	[ "$rc" -le 1 ] || exit 45

	size=$(wc -c <"$work/$name.full")

	head -c "$cap" "$work/$name.full" >"$work/out/$name"

	if [ "$size" -gt "$cap" ]; then
		: >"$work/out/${name%.diff}.truncated"
	fi

	rm -f "$work/$name.full"
}

make_diff main "$patch_cap" patch.diff || exit $?
make_diff locks "$lock_cap" lockfiles.diff || exit $?

cd "$work/out"
exec tar -c -f - ./*
