#!/bin/sh
# Stage "check": ask the pinned CLI to read each untrusted archive and print one catalog version entry.
set -eu

work=${MNDW_WORK:-/work}
check_cli=${MNDW_CHECK_CLI:-/opt/mndw-check/mndw}

if [ "$#" -eq 0 ]; then
	exit 22
fi

if "$check_cli" repo entry "$@" 2>"$work/check.err"; then
	cat "$work/check.err" >&2
	exit 0
else
	status=$?
fi

cat "$work/check.err" >&2

if [ "$status" -eq 126 ] || [ "$status" -eq 127 ] || [ "$status" -ge 128 ]; then
	exit "$status"
fi

if grep -Fq 'missing mndw.lock.json' "$work/check.err"; then
	exit 71
fi

exit 72
