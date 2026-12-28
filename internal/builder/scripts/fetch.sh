#!/bin/sh
# Stage "fetching": fetch the one commit the tag led to and write its sources as a tar on stdout. The log goes to
# stderr. Only the commit is used after the first lines: the tag is read again once, to see that it did not move.
#
# The tar is `git archive` with the attributes of the repository switched off (info/attributes beats the files of
# the tree): export-ignore does not drop a file, export-subst does not rewrite one, and no text conversion happens, so
# the bytes of the tar are the bytes of the commit.
#
# Usage: fetch.sh <address> <tag> <commit>
#
# Exit codes:
#   0   the tar is on stdout
#   12  the tag does not lead straight to a commit
#   13  the tag now leads to another commit
#   14  there was no room: the repository is too large
#   21  the repository could not be read
#   22  the arguments were not what the builder sends
set -eu

work=${MNDW_WORK:-/work}
in=${MNDW_IN:-/mndw/in}

url=$1
tag=$2
commit=$3

case $commit in
*[!0-9a-f]*) exit 22 ;;
esac

[ "${#commit}" -eq 40 ] || exit 22

mkdir -p "$HOME" "$TMPDIR"

repo="$work/repo"

git init -q --bare --template= "$repo" || exit 21

mkdir -p "$repo/info"
printf '%s\n' '* -export-ignore -export-subst -ident -filter -text -eol -working-tree-encoding' >"$repo/info/attributes"

GIT_DIR=$repo
export GIT_DIR

if ! git fetch -q --depth 1 --no-tags --no-recurse-submodules --no-write-fetch-head -- "$url" "+refs/tags/$tag:refs/tags/$tag"; then
	# A full work folder looks like any other failure to git; the free space tells them apart.
	free=$(df -k "$work" | awk 'NR==2 {print $4}')

	if [ "${free:-0}" -lt 1024 ]; then
		exit 14
	fi

	exit 21
fi

kind=$(git cat-file -t "refs/tags/$tag") || exit 21

if [ "$kind" = tag ]; then
	# An annotated tag must name a commit itself: a tag of a tag, a tree or a file is not a version.
	target=$(git cat-file tag "refs/tags/$tag" | sed -n '/^$/q;s/^type //p') || exit 21

	[ "$target" = commit ] || exit 12
elif [ "$kind" != commit ]; then
	exit 12
fi

now=$(git rev-parse --verify -q "refs/tags/$tag^{commit}") || exit 21

[ "$now" = "$commit" ] || exit 13

exec git archive --format=tar "$commit"
