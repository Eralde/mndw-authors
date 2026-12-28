#!/bin/sh
# Runs the checks that CI runs, from the repository root, without network access
# (the Go module cache must already hold the dependencies).
#
# Usage: sh scripts/check.sh
#
# Every step runs even when an earlier one failed. The summary at the end names each failed step and
# the exit code is 1 if there was any. A step that cannot run here is "skipped": it is listed, and the
# last line says how many were skipped, so a skip is never taken for a pass. Under GitHub Actions each
# skip also becomes a notice on the run page.
#
# In CI (CI is set) a missing tool (golangci-lint, shellcheck) is a failure, not a skip. The one
# exception is go-blanklr: until go.mod has its `tool` line it is skipped in CI too, because the line
# needs a pushed mndw commit (see scripts/fmt.sh).
#
# Environment:
#   MNDW_DIR   local mndw checkout for go-blanklr until go.mod has its tool line (see scripts/fmt.sh)
set -u

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root" || exit 2

failed=""
skipped=""
skip_count=0
SKIP=77
# Set by skip() only, so a tool that happens to exit 77 is a failure and not a skip.
skip_reason=""

# Prints why a step is skipped and returns the skip code.
skip() {
	skip_reason=$1
	echo "$1"
	return $SKIP
}

# Same, for a tool that is not installed: CI installs every tool, so there it is a failure.
skip_missing_tool() {
	if [ -n "${CI:-}" ]; then
		echo "$1 (CI must have it)" >&2
		return 1
	fi
	skip "$1"
}

# -e keeps a package with a compile error in the list, so a broken package is not mistaken for none.
# A failure of `go list` itself (broken go.mod or go.work) is kept and shown by the steps that need packages.
list_err=$(mktemp) || exit 2
trap 'rm -f "$list_err"' EXIT
list_out=$(go list -e ./... 2>"$list_err")
list_rc=$?

step() {
	name=$1
	shift
	echo
	echo "==> $name"
	skip_reason=""
	"$@"
	rc=$?
	if [ "$rc" -eq 0 ]; then
		echo "ok: $name"
	elif [ "$rc" -eq $SKIP ] && [ -n "$skip_reason" ]; then
		echo "skipped: $name"
		skipped="$skipped
  $name"
		skip_count=$((skip_count + 1))
		if [ "${GITHUB_ACTIONS:-}" = true ]; then
			echo "::notice title=check skipped::$name: $skip_reason"
		fi
	else
		echo "FAILED: $name"
		failed="$failed
  $name"
		if [ "${GITHUB_ACTIONS:-}" = true ]; then
			echo "::error title=check failed::$name"
		fi
	fi
}

# vet, test and lint have nothing to look at in a tree with no Go package yet (they exit non-zero then).
go_step() {
	if [ "$list_rc" -ne 0 ]; then
		echo "go list failed:"
		cat "$list_err"
		return 1
	fi
	if [ -z "$list_out" ]; then
		skip "no Go packages in the tree yet"
		return $?
	fi
	"$@"
}

check_build() {
	go_step go build ./...
}

check_vet() {
	go_step go vet ./...
}

check_test() {
	go_step go test -race ./...
}

check_lint() {
	if ! command -v golangci-lint >/dev/null 2>&1; then
		skip_missing_tool "golangci-lint is not installed"
		return $?
	fi
	go_step golangci-lint run
}

check_format() {
	sh scripts/fmt.sh --check
	rc=$?
	if [ "$rc" -ne 3 ]; then
		return "$rc"
	fi
	# go-blanklr is missing: gofmt still checks what it can, but the step is reported as skipped
	# because the blank-line rule was not checked.
	# -exec keeps gofmt's exit code (a file it cannot parse fails the step) and names with spaces.
	out=$(find . \( -name '.?*' -o -name testdata -o -name vendor \) -prune -o -name '*.go' -exec gofmt -l {} +) || {
		echo "$out"
		return 1
	}
	if [ -n "$out" ]; then
		echo "$out"
		return 1
	fi
	skip "go-blanklr is not available; only gofmt was checked"
	return $?
}

check_mod_verify() {
	go mod verify
}

check_mod_tidy() {
	go mod tidy -diff
}

check_shellcheck() {
	if ! command -v shellcheck >/dev/null 2>&1; then
		skip_missing_tool "shellcheck is not installed"
		return $?
	fi
	files=$(find scripts image deploy internal -name '*.sh' 2>/dev/null)
	# the names are plain and the list is never empty here: scripts/ holds this file
	# shellcheck disable=SC2086
	shellcheck $files
}

# The scripts that make the build image: they parse, and their tests (local files and stubs, no network, no podman) pass.
check_image() {
	for script in image/*.sh; do
		sh -n "$script" || return 1
	done

	sh image/test.sh
}

step "go build" check_build
step "go vet" check_vet
step "go test" check_test
step "golangci-lint" check_lint
step "format (gofmt, go-blanklr)" check_format
step "go mod verify" check_mod_verify
step "go mod tidy" check_mod_tidy
step "shellcheck" check_shellcheck
step "image scripts" check_image

echo
if [ -n "$skipped" ]; then
	echo "Skipped steps:$skipped"
fi
if [ -n "$failed" ]; then
	echo "Failed steps:$failed"
	exit 1
fi
if [ "$skip_count" -gt 0 ]; then
	if [ "$skip_count" -eq 1 ]; then
		echo "No check failed, but 1 step was skipped (see above)."
	else
		echo "No check failed, but $skip_count steps were skipped (see above)."
	fi
else
	echo "All checks passed."
fi
