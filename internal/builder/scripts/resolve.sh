#!/bin/sh
# Stage "resolving": ask the repository which commit the tag points at. The one line on stdout is that commit; the
# log goes to stderr. The tag and the address are author text: they only ever follow "--" or sit inside quotes.
#
# Usage: resolve.sh <address> <tag>
#
# Exit codes (the builder reads nothing else of this script's output):
#   0   the commit is on stdout
#   11  the repository has no such tag
#   21  the repository could not be read
#   22  the answer was not a commit
set -eu

url=$1
tag=$2

mkdir -p "$HOME" "$TMPDIR"

refs=$(git ls-remote --tags -- "$url" "refs/tags/$tag" "refs/tags/$tag^{}") || exit 21

tab=$(printf '\t')
direct=
peeled=

# A pattern of ls-remote matches the end of a name, so only exact names count here.
while IFS=$tab read -r sha ref; do
	case $ref in
	"refs/tags/$tag") direct=$sha ;;
	"refs/tags/$tag^{}") peeled=$sha ;;
	esac
done <<EOF2
$refs
EOF2

commit=${peeled:-$direct}

[ -n "$commit" ] || exit 11

case $commit in
*[!0-9a-f]*) exit 22 ;;
esac

[ "${#commit}" -eq 40 ] || exit 22

printf '%s\n' "$commit"
