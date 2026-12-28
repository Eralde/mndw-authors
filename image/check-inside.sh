#!/bin/sh
# Runs inside the build image, started by image/check.sh with the flags the builder gives a stage (see
# internal/builder.ContainerArgs). It names every thing that is missing or wrong, one "MISSING:" line each, and does
# not stop at the first. Exit 0 when nothing is missing, 1 otherwise.
#
# What it expects is read from the lock: /mndw/image/toolchains.lock and /mndw/image/lock.sh are mounted read-only.
#
# Environment:
#   MNDW_CHECK_BUILDS=1   also build a hello world with Go (three targets), Zig (C and C++, three targets) and Nim, as a
#                         cold build in /work, and print the time of each step and the size of the caches
#   MNDW_IMAGE_DIR        where the lock and its reader are mounted (default /mndw/image)
#   MNDW_IMAGE_OPT        where the toolchains are (default /opt)
#   MNDW_CHECK_ROOT       where the search for setuid files starts (default /)
#   MNDW_CHECK_WORK       the writable folder (default /work)
set -u

image_dir=${MNDW_IMAGE_DIR:-/mndw/image}
lock=$image_dir/toolchains.lock
lib=$image_dir/lock.sh
opt=${MNDW_IMAGE_OPT:-/opt}
root=${MNDW_CHECK_ROOT:-/}
work=${MNDW_CHECK_WORK:-/work}

problems=0

ok() {
	printf 'ok: %s\n' "$*"
}

missing() {
	printf 'MISSING: %s\n' "$*"

	problems=$((problems + 1))
}

# expect <what> <wanted> <found>
expect() {
	if [ "$2" = "$3" ]; then
		ok "$1 is $3"
	else
		missing "$1 is '$3', the lock says '$2'"
	fi
}

# try <what> <command...>: runs it with its output dropped.
try() {
	what=$1
	shift

	if "$@" >/dev/null 2>&1; then
		ok "$what"
	else
		missing "$what does not work"
	fi
}

# The lock lists the version once per architecture; both lines carry the same version, so the amd64 one is read.
version_of() {
	sh "$lib" archive "$lock" "$1" amd64 | awk '{print $1}'
}

if [ ! -r "$lock" ] || [ ! -r "$lib" ]; then
	missing "the lock and its reader are not mounted at $image_dir"

	exit 1
fi

mkdir -p "$work/home" "$work/tmp" "$work/check" 2>/dev/null

# --- versions --------------------------------------------------------------------------------------------------------
if node_found=$(node --version 2>/dev/null); then
	expect "node" "v$(version_of node)" "$node_found"
else
	missing "node does not run"
fi

if go_found=$(go version 2>/dev/null); then
	expect "go" "go$(version_of go)" "$(echo "$go_found" | awk '{print $3}')"
else
	missing "go does not run"
fi

if pnpm_found=$(pnpm --version 2>/dev/null); then
	expect "pnpm" "$(version_of pnpm)" "$pnpm_found"
else
	missing "pnpm does not run"
fi

if zig_found=$(zig version 2>/dev/null); then
	expect "zig" "$(version_of zig)" "$zig_found"
else
	missing "zig does not run"
fi

if nim --version >/dev/null 2>&1; then
	nim_found=$(nim --version 2>/dev/null | sed -n 's/^Nim Compiler Version \([^ ]*\).*/\1/p')

	expect "nim" "$(version_of nim)" "$nim_found"
else
	missing "nim does not run"
fi

if git_found=$(git --version 2>/dev/null); then
	git_found=${git_found#git version }

	case $git_found in
	2.[3-9][0-9]* | [3-9].*) ok "git is $git_found" ;;
	*) missing "git is $git_found, the builder needs 2.31 or newer (GIT_CONFIG_COUNT)" ;;
	esac
else
	missing "git does not run"
fi

# The settings of the stages: Go never fetches a toolchain or edits go.mod, and the caches are in /work.
for setting in "GOTOOLCHAIN local" "GOFLAGS -mod=readonly" "GOCACHE /work/gocache" "GOROOT $opt/go"; do
	# shellcheck disable=SC2086
	set -- $setting

	expect "go env $1" "$2" "$(go env "$1" 2>/dev/null)"
done

# --- the check CLI ---------------------------------------------------------------------------------------------------
level=$(sh "$lib" level "$lock")
cli_want=$(sh "$lib" npm "$lock" @mndw/cli | awk '{print $1}')
cli_package=$opt/mndw-check/node_modules/@mndw/cli/package.json

if cli_found=$(node -p "require('$cli_package').version" 2>/dev/null); then
	expect "the check CLI" "$cli_want" "$cli_found"
	expect "the level of the check CLI" "$level" "${cli_found%.*}"
else
	missing "the check CLI is not installed ($cli_package)"
fi

if [ -x "$opt/mndw-check/mndw" ] && "$opt/mndw-check/mndw" repo entry --help >/dev/null 2>&1; then
	ok "mndw repo entry runs"
else
	missing "$opt/mndw-check/mndw repo entry does not run"
fi

# Install scripts: only the two known ones may exist, so a CLI bump that brings a third is seen. The install is run
# with --ignore-scripts; what a script would have left behind says whether it ran: esbuild's script replaces its
# launcher (a text file that starts with #!) by the binary, @parcel/watcher's builds a build folder.
scripts=$(
	node -e "
const {readdirSync, readFileSync, existsSync} = require('node:fs');
const base = '$opt/mndw-check/node_modules/.pnpm';
const found = new Map();
for (const entry of existsSync(base) ? readdirSync(base) : []) {
  const modules = base + '/' + entry + '/node_modules';
  if (!existsSync(modules)) continue;
  for (const name of readdirSync(modules)) {
    const dirs = name.startsWith('@') ? readdirSync(modules + '/' + name).map((x) => name + '/' + x) : [name];
    for (const dir of dirs) {
      try {
        const scripts = JSON.parse(readFileSync(modules + '/' + dir + '/package.json', 'utf8')).scripts ?? {};
        if (['preinstall', 'install', 'postinstall'].some((k) => scripts[k])) found.set(dir, modules + '/' + dir);
      } catch {}
    }
  }
}
for (const [dir, path] of [...found].sort()) console.log(dir + ' ' + path);
" 2>/dev/null
)

while read -r name path; do
	[ -n "$name" ] || continue

	case $name in
	esbuild)
		if [ "$(head -c 2 "$path/bin/esbuild" 2>/dev/null)" = '#!' ]; then
			ok "esbuild has an install script and it has not run (bin/esbuild is still its launcher)"
		else
			missing "the install script of esbuild has run: bin/esbuild is not its launcher"
		fi
		;;
	@parcel/watcher)
		if [ -e "$path/build" ]; then
			missing "the install script of @parcel/watcher has run: $path/build exists"
		else
			ok "@parcel/watcher has an install script and it has not run (no build folder)"
		fi
		;;
	*) missing "$name has an install script and is not on the known list" ;;
	esac
done <<EOF
$scripts
EOF

# --- what is not there, and what is ----------------------------------------------------------------------------------
present=

for tool in apt apt-get dpkg curl wget ssh openssl nimble atlas npm npx corepack; do
	if command -v "$tool" >/dev/null 2>&1; then
		missing "$tool is installed and must not be"

		present=1
	fi
done

[ -n "$present" ] || ok "no package manager or download tool was found"

setuid=$(find "$root" -xdev -type f \( -perm -4000 -o -perm -2000 \) -print 2>/dev/null)

if [ -n "$setuid" ]; then
	for file in $setuid; do
		missing "setuid or setgid file $file"
	done
else
	ok "no setuid or setgid file"
fi

certs=$(grep -c 'BEGIN CERTIFICATE' /etc/ssl/certs/ca-certificates.crt 2>/dev/null || true)

if [ "${certs:-0}" -ge 100 ]; then
	ok "the CA bundle holds $certs certificates"
else
	missing "/etc/ssl/certs/ca-certificates.crt holds ${certs:-0} certificates, fewer than 100"
fi

if [ -x "$(git --exec-path 2>/dev/null)/git-remote-https" ]; then
	ok "git has its https helper"
else
	missing "git has no git-remote-https"
fi

# --- the tools of the stages, with the options they use --------------------------------------------------------------
cd "$work/check" 2>/dev/null || {
	missing "cannot use $work/check"

	exit 1
}

mkdir -p t/a t/b d/a d/b
printf 'one\n' >t/a/f
printf 'f\n' >t/list
printf 'one\n' >d/a/f
printf 'two\n' >d/b/f

try "tar -c -f - -T and tar -x -o -f - -C" sh -c 'cd t/a && tar -c -f - -T ../list | tar -x -o -f - -C ../b && test -f ../b/f'
try "find -name -type -not -path -print" sh -c 'find t -name f -type f -not -path "*/node_modules/*" -print | grep -q .'
# shellcheck disable=SC2016
try "df -k with awk" sh -c 'test "$(df -k . | awk "NR==2 {print \$4}")" -ge 0'
# shellcheck disable=SC2016
try "head -c with wc -c" sh -c 'test "$(head -c 2 t/a/f | wc -c)" -eq 2 && test "$(head -c 1024 /dev/zero | wc -c)" -eq 1024'
try "sed with a quit address" sh -c 'printf "type commit\n\nbody\n" | sed -n "/^\$/q;s/^type //p" | grep -q commit'
# shellcheck disable=SC2016
try "dirname, mkdir -p, rm -f --" sh -c 'test "$(dirname t/a/f)" = t/a && mkdir -p t/c && rm -f -- t/c/none'

# git diff --no-index is the diff stage; no other test runs that stage in a container.
diff_status=0

GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null sh -c 'cd d && git diff --no-index --no-ext-diff --no-textconv --no-color --no-renames --no-prefix -- a b' \
	>/dev/null 2>&1 || diff_status=$?

if [ "$diff_status" = 1 ]; then
	ok "git diff --no-index ... exits 1 for trees that differ"
else
	missing "git diff --no-index exited $diff_status for trees that differ, not 1"
fi

# A plugin that names another pnpm in its packageManager field, and whose settings file asks for the version switch,
# must still run its scripts: the pnpm in the image never fetches another pnpm. A download attempt fails here (no
# network) or hangs, hence the time limit.
mkdir -p p
printf '{"name":"p","version":"1.0.0","packageManager":"pnpm@12.31.0","scripts":{"b":"echo ran"}}\n' >p/package.json
printf 'managePackageManagerVersions: true\n' >p/pnpm-workspace.yaml

try "pnpm run in a project whose packageManager names pnpm 12" sh -c 'cd p && timeout 60 pnpm run b | grep -q "^ran$"'

# --- builds (only on request) ----------------------------------------------------------------------------------------
if [ "${MNDW_CHECK_BUILDS:-}" = 1 ]; then
	mkdir -p b && cd b || exit 1

	printf 'module example.org/hello\n\ngo 1.26\n' >go.mod
	printf 'package main\n\nimport (\n\t"fmt"\n\t"net/http"\n)\n\nfunc main() { fmt.Println("hello", http.StatusOK) }\n' >main.go
	printf '#include <stdio.h>\nint main(void) { puts("hello"); return 0; }\n' >hello.c
	printf '#include <iostream>\nint main() { std::cout << "hello\\n"; return 0; }\n' >hello.cc
	printf 'echo "hello"\n' >hello.nim

	timed() {
		what=$1
		shift
		started=$(date +%s)

		if "$@" >/dev/null 2>&1; then
			ok "$what: $(($(date +%s) - started)) s"
		else
			missing "$what failed"
		fi
	}

	cache_kib() {
		du -sk "$1" 2>/dev/null | awk '{print $1}'
	}

	for arch in arm64 mips mipsle; do
		timed "go build GOARCH=$arch" env GOOS=linux GOARCH="$arch" GOMIPS=softfloat CGO_ENABLED=0 \
			go build -buildvcs=false -ldflags '-s -w' -o "out-go-$arch" .
	done

	echo "go cache: $(cache_kib "$(go env GOCACHE)") KiB"

	for target in aarch64-linux-musl "mips-linux.4.9-musleabi -mcpu=mips32r2" "mipsel-linux.4.9-musleabi -mcpu=mips32r2"; do
		# shellcheck disable=SC2086
		set -- $target

		timed "zig cc -target $1" zig cc -target "$@" -Os -o "out-c-$1" hello.c
		timed "zig c++ -target $1" zig c++ -target "$@" -Os -static -o "out-cc-$1" hello.cc
	done

	echo "zig cache: $(cache_kib "${ZIG_GLOBAL_CACHE_DIR:-$HOME/.cache/zig}") KiB"

	# The CLI's own wrapper (it ships in the package): Nim runs it as a program, so it must be on an executable
	# folder, which /work is not.
	wrapper=$opt/mndw-check/node_modules/@mndw/cli/scripts/zig-cc-wrapper.sh

	if [ -f "$wrapper" ]; then
		timed "nim c through the CLI's zig wrapper (mipsel)" env MNDW_ZIG=zig MNDW_ZIG_TARGET=mipsel \
			nim c --cc:clang --clang.exe:"$wrapper" --clang.linkerexe:"$wrapper" --os:linux --cpu:mipsel -d:release \
			--opt:size --mm:orc --threads:off --passL:-static --nimcache:"$PWD/nimcache" --out:out-nim hello.nim
	else
		missing "the CLI does not ship scripts/zig-cc-wrapper.sh ($wrapper)"
	fi
fi

if [ "$problems" -eq 0 ]; then
	echo "all checks passed"

	exit 0
fi

echo "$problems thing(s) missing"

exit 1
