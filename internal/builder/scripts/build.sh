#!/bin/sh
# Stage "build": unpack the snapshot and the installed dependencies, run the plugin's own locked `mndw zip --target all`
# in the plugin folder, and write the archives it made as a tar on stdout. The log goes to stderr. Everything the plugin
# builds runs here, so nothing this script prints can be trusted by the caller: the caller reads the tar as hostile.
# The author's text is only the folder, which follows "./" everywhere, and what is in the files.
#
# Usage: build.sh <folder> <archive name>...       ("." for the root of the sources; the names are the ones the
# caller expects, nothing else is handed back and an old file of such a name is removed before the build)
#
# Exit codes:
#   0   the tar is on stdout
#   14  there was no room
#   44  the sources or the dependencies could not be unpacked
#   61  the build failed, or the plugin has no locked CLI
#   62  the kernel stopped something for using too much memory, and the build failed
#   63  the build ended but not every expected archive is a plain file
set -u

work=${MNDW_WORK:-/work}
in=${MNDW_IN:-/mndw/in}

folder=$1

shift

mkdir -p "$HOME" "$TMPDIR" "$work/src"

tar -x -o -f "$in/source.tar" -C "$work/src" || exit 44
tar -x -o -f "$in/deps.tar" -C "$work" || exit 44

cd "$work/src/./$folder" || exit 44

# What a snapshot carried under an archive's name must not pass for what the build made.
rm -f -- "$@"

# The plugin's own CLI: the nearest node_modules/.bin/mndw, from the plugin folder up to the root of the sources.
cli=
dir=$PWD

while :; do
	if [ -f "$dir/node_modules/.bin/mndw" ]; then
		cli=$dir/node_modules/.bin/mndw

		break
	fi

	[ "$dir" = "$work/src" ] && break

	dir=$(dirname "$dir")
done

if [ -z "$cli" ]; then
	echo "the plugin has no locked @mndw/cli: no node_modules/.bin/mndw" >&2

	exit 61
fi

# The build's own output must not reach the tar: stdout is closed for it, and the log is stderr.
"$cli" zip . --target all </dev/null >&2 || {
	free=$(df -k "$work" | awk 'NR==2 {print $4}')

	# No number (df could not start: no process was left) is no proof of a full folder.
	if [ -n "$free" ] && [ "$free" -lt 1024 ]; then
		exit 14
	fi

	# The kernel's own count of what it killed in this container: it cannot be written from inside.
	if grep -q '^oom_kill [1-9]' /sys/fs/cgroup/memory.events 2>/dev/null; then
		exit 62
	fi

	exit 61
}

# A name is handed back only when it is a plain file here: a link, a folder or a device of that name is not.
for name in "$@"; do
	if [ ! -f "$name" ] || [ -L "$name" ]; then
		echo "no archive $name" >&2

		exit 63
	fi
done

exec tar -c -f - -- "$@"
