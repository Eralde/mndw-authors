#!/bin/sh
# Tests of the image scripts that need no network, no podman and no image: how the lock is read, every refusal of
# build.sh, unpack.sh and what it drops, and check-inside.sh naming what is missing. Local files and two stub programs
# stand in for the downloads and for podman.
#
# Usage: sh image/test.sh
#
# "check && pass || fail" is used throughout: pass never fails, so it is the if-then-else it reads as.
# shellcheck disable=SC2015
set -u

here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)

trap 'rm -r -f "$tmp"' EXIT

# Nothing below may touch the real home folder (pnpm and git write there).
HOME=$tmp/home
export HOME
mkdir -p "$HOME"

lock=$here/toolchains.lock
lib=$here/lock.sh
failures=0
count=0

pass() {
	count=$((count + 1))
}

fail() {
	count=$((count + 1))
	failures=$((failures + 1))

	echo "FAIL: $1" >&2
	[ -z "${2:-}" ] || echo "$2" | sed 's/^/    /' >&2
}

# is <name> <command...>: passes when the command succeeds.
is() {
	name=$1
	shift

	if out=$("$@" 2>&1); then
		pass
	else
		fail "$name" "$out"
	fi
}

# refuses <name> <exit code> <text the output holds> <command...>
refuses() {
	name=$1
	want=$2
	text=$3
	shift 3

	out=$("$@" 2>&1)
	rc=$?

	if [ "$rc" -ne "$want" ]; then
		fail "$name: exit $rc, want $want" "$out"
	elif ! echo "$out" | grep -q -F -- "$text"; then
		fail "$name: the output lacks '$text'" "$out"
	else
		pass
	fi
}

# equals <name> <wanted> <found>
equals() {
	if [ "$2" = "$3" ]; then
		pass
	else
		fail "$1: '$3', want '$2'"
	fi
}

# edit <file> <sed expression>
edit() {
	sed "$2" "$1" >"$1.new" && mv "$1.new" "$1"
}

digest() {
	if command -v "$1sum" >/dev/null 2>&1; then
		"$1sum" "$2"
	else
		shasum -a "${1#sha}" "$2"
	fi | awk '{print $1}'
}

# --- the lock --------------------------------------------------------------------------------------------------------
is "the lock follows its own rules" sh "$lib" validate "$lock"

equals "the level" 0.8 "$(sh "$lib" level "$lock")"
equals "an archive per architecture" "1.26.12 arm64" "$(sh "$lib" archive "$lock" go arm64 | awk '{print $1, $2}')"
equals "an archive for all architectures matches both" all "$(sh "$lib" archive "$lock" pnpm amd64 | awk '{print $2}')"
equals "the archive names, once each" "node go zig nim pnpm" "$(sh "$lib" archives "$lock" | tr '\n' ' ' | sed 's/ $//')"
equals "the base is pinned by its digest" sha256:faa19aad "$(sh "$lib" base "$lock" | sed 's/.*@//' | cut -c1-15)"
equals "the check CLI's integrity" sha512-Kd/lsl "$(sh "$lib" npm "$lock" @mndw/cli | awk '{print $2}' | cut -c1-13)"

# The hex of the pnpm checksum is the npm integrity written in the comment above it: one number, two spellings.
integrity=$(sed -n 's/^#   sha512-\(.*\)$/\1/p' "$lock" | head -n 1)
hex=$(printf '%s' "$integrity" | base64 -d | od -An -tx1 | tr -d ' \n')
equals "pnpm's hex is its integrity" "sha512:$hex" "$(sh "$lib" archive "$lock" pnpm arm64 | awk '{print $3}')"

# Each row breaks one rule of the lock; the file must be refused with a line that names it.
rule() {
	cp "$lock" "$tmp/l.lock"
	edit "$tmp/l.lock" "$2"
	refuses "lock rule: $1" 1 "$3" sh "$lib" validate "$tmp/l.lock"
}

rule "no checksum" 's/sha256:2c80687029b236cb3db838be270e061391b6cee0bf32ac9aa303a3f15c405152/-/' "there is no checksum"
rule "a short checksum" 's/sha256:2c80687029b236cb3db838be270e061391b6cee0bf32ac9aa303a3f15c405152/sha256:2c80/' "64 hex digits"
rule "a short sha512" 's/sha512:d3f54fd8[0-9a-f]*/sha512:d3f54fd8/' "128 hex digits"
rule "an unpinned base" 's#@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979#:trixie-slim#' "not pinned"
rule "a missing architecture" '/^archive zig 0.17.1 amd64/d' "zig needs one line for arm64 and one for amd64"
rule "a plain http address" 's#https://go.dev/dl/go1.26.12.linux-arm64#http://go.dev/dl/go1.26.12.linux-arm64#' "plain https address"
rule "an unknown architecture" 's/^archive nim 2.4.2 arm64/archive nim 2.4.2 riscv64/' "unknown architecture riscv64"
rule "a size that is no number" 's/ 64002990 / big /' "the size big"
rule "an unknown kind" 's/^level 0.8/level 0.8\nmirror x/' "unknown kind mirror"
rule "a missing archive" '/^archive nim /d' "the archive nim is missing"
rule "a broken integrity" 's/sha512-Kd\/lsl/sha512-Kd/' "not a sha512 npm integrity"
rule "two levels" 's/^level 0.8/level 0.8\nlevel 0.9/' "exactly one level"
rule "two bases" 's/^\(base debian-trixie-slim .*\)$/\1\nbase debian-other docker.io\/library\/debian@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979/' "exactly one base"

# --- archives made of local files ------------------------------------------------------------------------------------
# One folder per archive, shaped like the real ones, with something unpack.sh keeps and something it drops.
make_archive() {
	name=$1
	root=$tmp/tree/$name

	rm -r -f "$root"

	case $name in
	node)
		folder=node-v1
		mkdir -p "$root/$folder/bin" "$root/$folder/lib/node_modules/npm" "$root/$folder/include"
		echo node >"$root/$folder/bin/node"
		echo npm >"$root/$folder/bin/npm"
		echo npx >"$root/$folder/bin/npx"
		echo corepack >"$root/$folder/bin/corepack"
		echo npm >"$root/$folder/lib/node_modules/npm/index.js"
		echo h >"$root/$folder/include/node.h"
		;;
	go)
		folder=go
		mkdir -p "$root/$folder/bin" "$root/$folder/test" "$root/$folder/src/a/testdata" "$root/$folder/misc" "$root/$folder/api"
		echo go >"$root/$folder/bin/go"
		echo t >"$root/$folder/test/t.go"
		echo d >"$root/$folder/src/a/testdata/d"
		echo a >"$root/$folder/src/a/a.go"
		;;
	nim)
		folder=nim-1
		mkdir -p "$root/$folder/bin" "$root/$folder/lib" "$root/$folder/config" "$root/$folder/doc" "$root/$folder/tests" \
			"$root/$folder/compiler" "$root/$folder/pkgs"
		echo nim >"$root/$folder/bin/nim"
		echo nimble >"$root/$folder/bin/nimble"
		echo atlas >"$root/$folder/bin/atlas"
		echo nimsuggest >"$root/$folder/bin/nimsuggest"
		echo l >"$root/$folder/lib/system.nim"
		echo c >"$root/$folder/config/nim.cfg"
		echo d >"$root/$folder/doc/d"
		;;
	zig)
		folder=zig-1
		mkdir -p "$root/$folder"
		echo zig >"$root/$folder/zig"
		;;
	pnpm)
		folder=package
		mkdir -p "$root/$folder"
		echo '{}' >"$root/$folder/package.json"
		;;
	esac

	tar -c -z -f "$2" -C "$root" "$folder"
}

# fixture_lock <out> <folder of archives>: the real lock with every archive line changed to describe a local file.
fixture_lock() {
	: >"$1"

	grep -v -e '^#' -e '^$' "$lock" | while read -r kind name version arch sum size url; do
		file=$2/$name-$arch

		if [ "$kind" != archive ]; then
			echo "$kind $name $version $arch $sum $size $url" | sed 's/ *$//' >>"$1"
		elif [ "$name" = pnpm ]; then
			printf 'archive %s %s %s sha512:%s %s https://example.org/%s-%s\n' "$name" "$version" "$arch" \
				"$(digest sha512 "$file")" "$(wc -c <"$file" | awk '{print $1}')" "$name" "$arch" >>"$1"
		else
			printf 'archive %s %s %s sha256:%s %s https://example.org/%s-%s\n' "$name" "$version" "$arch" \
				"$(digest sha256 "$file")" "$(wc -c <"$file" | awk '{print $1}')" "$name" "$arch" >>"$1"
		fi
	done
}

mkdir -p "$tmp/files"

for arch in arm64 amd64; do
	for name in node go zig nim; do
		make_archive "$name" "$tmp/files/$name-$arch"
	done
done

make_archive pnpm "$tmp/files/pnpm-all"
fixture_lock "$tmp/fixture.lock" "$tmp/files"

is "the fixture lock follows the rules" sh "$lib" validate "$tmp/fixture.lock"
is "a file that matches the lock passes (sha256)" sh "$lib" verify "$tmp/fixture.lock" go arm64 "$tmp/files/go-arm64"
is "a file that matches the lock passes (sha512, one file for all)" sh "$lib" verify "$tmp/fixture.lock" pnpm amd64 "$tmp/files/pnpm-all"

cp "$tmp/files/go-arm64" "$tmp/bigger"
printf 'x' >>"$tmp/bigger"
refuses "a changed size" 1 "the size is" sh "$lib" verify "$tmp/fixture.lock" go arm64 "$tmp/bigger"

cp "$tmp/fixture.lock" "$tmp/nosize.lock"
edit "$tmp/nosize.lock" 's/^\(archive go [0-9.]* arm64 sha256:[0-9a-f]*\) [0-9]*/\1 -/'
refuses "a changed byte, size not known" 1 "the sha256 checksum is" sh "$lib" verify "$tmp/nosize.lock" go arm64 "$tmp/bigger"
refuses "a file that is not there" 1 "does not exist" sh "$lib" verify "$tmp/fixture.lock" zig arm64 "$tmp/none"

# --- unpack.sh -------------------------------------------------------------------------------------------------------
sh "$here/unpack.sh" "$tmp/fixture.lock" arm64 "$tmp/files" "$tmp/out" >"$tmp/unpack.log" 2>&1 || fail "unpack.sh on good archives" "$(cat "$tmp/unpack.log")"

for kept in node/bin/node go/bin/go go/src/a/a.go nim/bin/nim nim/lib/system.nim nim/config/nim.cfg zig/zig pnpm/package.json; do
	[ -f "$tmp/out/$kept" ] && pass || fail "unpack.sh keeps $kept"
done

for dropped in node/bin/npm node/bin/npx node/bin/corepack node/lib/node_modules node/include go/test go/misc go/api go/src/a/testdata \
	nim/bin/nimble nim/bin/atlas nim/bin/nimsuggest nim/compiler nim/pkgs nim/doc nim/tests; do
	[ ! -e "$tmp/out/$dropped" ] && pass || fail "unpack.sh drops $dropped"
done

# The last archive is the broken one: nothing may be unpacked before it has been checked.
mkdir -p "$tmp/broken"
cp "$tmp/files"/* "$tmp/broken/"
printf 'x' >>"$tmp/broken/pnpm-all"

refuses "unpack.sh stops on a changed archive" 1 "nothing was unpacked" sh "$here/unpack.sh" "$tmp/fixture.lock" arm64 "$tmp/broken" "$tmp/out2"
[ ! -e "$tmp/out2" ] && pass || fail "unpack.sh unpacked something before every archive was checked"

# --- build.sh --------------------------------------------------------------------------------------------------------
cat >"$tmp/curl" <<'EOF'
#!/bin/sh
# Stands for curl: copies the file that the address names from $MIRROR and records the address.
prev=
out=
for arg in "$@"; do
	[ "$prev" = --output ] && out=$arg
	prev=$arg
done
echo "$arg" >>"$TESTLOG/curl.log"
echo "$*" >>"$TESTLOG/curl.args"
cp "$MIRROR/${arg##*/}" "$out"
EOF
cat >"$tmp/podman" <<'EOF'
#!/bin/sh
# Stands for podman: records the call, says whether the base image is there, and lists the build context.
echo "$*" >>"$TESTLOG/podman.log"
case $1 in
image)
	case $2 in
	exists) [ -f "$TESTLOG/base-present" ] ;;
	inspect) cat "$TESTLOG/base-arch" ;;
	esac
	;;
pull)
	touch "$TESTLOG/base-present"
	echo "${3#linux/}" >"$TESTLOG/base-arch"
	;;
build)
	for last; do :; done
	(cd "$last" && find . | sort) >"$TESTLOG/context.txt"
	;;
esac
EOF
chmod 755 "$tmp/curl" "$tmp/podman"

build() {
	TESTLOG=$tmp/log MIRROR=$tmp/mirror MNDW_CURL=$tmp/curl MNDW_PODMAN=$tmp/podman sh "$tmp/img/build.sh" --cache "$tmp/cache" "$@"
}

# A copy of the image folder (without a lockfile for the check CLI) and empty logs, cache and mirror.
fresh() {
	rm -r -f "$tmp/img" "$tmp/log" "$tmp/cache" "$tmp/mirror"
	mkdir -p "$tmp/img" "$tmp/log" "$tmp/mirror"
	cp -R "$here/." "$tmp/img/"
	rm -f "$tmp/img/check-cli/0.8/pnpm-lock.yaml"
}

good_lockfile() {
	printf "lockfileVersion: '9.0'\n\npackages:\n  '@mndw/cli@0.8.1':\n    resolution: {integrity: %s}\n" \
		"$(sh "$lib" npm "$lock" @mndw/cli | awk '{print $2}')" >"$tmp/img/check-cli/0.8/pnpm-lock.yaml"
}

# The base image is on the machine, for the architecture given.
with_base() {
	touch "$tmp/log/base-present"
	echo "$1" >"$tmp/log/base-arch"
}

# Everything in place: the lock describes the local files, which the stub curl serves, and the arm64 base is there.
prepare() {
	fresh
	good_lockfile
	cp "$tmp/fixture.lock" "$tmp/img/toolchains.lock"
	cp "$tmp/files"/* "$tmp/mirror/"
	with_base arm64
}

fresh
refuses "build.sh: an unknown architecture" 2 "unknown architecture riscv64" build --arch riscv64

fresh
good_lockfile
edit "$tmp/img/toolchains.lock" 's/sha256:2c80687029b236cb3db838be270e061391b6cee0bf32ac9aa303a3f15c405152/-/'
refuses "build.sh: a missing checksum" 1 "nothing was downloaded" build --arch arm64
[ ! -e "$tmp/log/curl.log" ] && pass || fail "build.sh fetched something although the lock had no checksum"

fresh
refuses "build.sh: no lockfile for the check CLI" 1 "install --lockfile-only" build --arch arm64
[ ! -e "$tmp/log/curl.log" ] && pass || fail "build.sh fetched something although the check CLI was not pinned"

fresh
good_lockfile
edit "$tmp/img/check-cli/0.8/pnpm-lock.yaml" 's/sha512-Kd/sha512-Xx/'
refuses "build.sh: a lockfile that holds another CLI" 1 "does not hold @mndw/cli 0.8.1" build --arch arm64

fresh
good_lockfile
echo "    tarball: https://example.org/x.tgz" >>"$tmp/img/check-cli/0.8/pnpm-lock.yaml"
refuses "build.sh: a package named by an address" 1 "tarball:" build --arch arm64

fresh
good_lockfile
echo "    resolution: {commit: 0123abc, repo: https://example.org/x.git, type: git}" >>"$tmp/img/check-cli/0.8/pnpm-lock.yaml"
refuses "build.sh: a git package in the lockfile" 1 "without an npm integrity" build --arch arm64
[ ! -e "$tmp/log/curl.log" ] && pass || fail "build.sh fetched something although the lockfile had a git package"

fresh
good_lockfile
edit "$tmp/img/check-cli/0.8/pnpm-lock.yaml" "s/9.0/6.0/"
refuses "build.sh: a lockfile of another version" 1 "version 9.0" build --arch arm64

fresh
good_lockfile
refuses "build.sh: podman is not installed" 1 "is not installed" env TESTLOG="$tmp/log" MNDW_PODMAN="$tmp/none" MNDW_CURL="$tmp/curl" sh "$tmp/img/build.sh" --arch arm64 --cache "$tmp/cache"
[ ! -e "$tmp/log/curl.log" ] && pass || fail "build.sh fetched something although podman was missing"

prepare
printf 'not the archive' >"$tmp/mirror/go-arm64"
refuses "build.sh: a download that does not match the lock" 1 "does not match the lock" build --arch arm64
[ -z "$(find "$tmp/cache" -name '*.part')" ] && pass || fail "build.sh left a half file"
grep -q '^build ' "$tmp/log/podman.log" && fail "build.sh built after a wrong download" || pass

prepare
mkdir -p "$tmp/cache"
printf 'a stale file' >"$tmp/cache/$(sh "$lib" archive "$tmp/img/toolchains.lock" node arm64 | awk '{print $3}' | sed 's/^sha256://')"
is "build.sh: a cached file that does not match is fetched again and the build goes on" build --arch arm64
grep -q 'node-arm64' "$tmp/log/curl.log" && pass || fail "build.sh used a cached file that did not match"

prepare
rm "$tmp/log/base-present"
refuses "build.sh: a missing base image names the command to pull it" 1 "podman pull --platform linux/arm64 docker.io/library/debian@sha256:" build --arch arm64
[ ! -e "$tmp/log/curl.log" ] && pass || fail "build.sh fetched something although the base image was missing"

# The base image of the other architecture is the one on the machine: the same index digest, so only its architecture
# says that it is the wrong one.
prepare
refuses "build.sh: a base image of the other architecture" 1 "podman pull --platform linux/amd64" build --arch amd64
[ ! -e "$tmp/log/curl.log" ] && pass || fail "build.sh fetched something although the base image was for another architecture"

prepare
build --arch amd64 --pull-base --tag localhost/test:2 >"$tmp/build.out" 2>&1 || fail "build.sh --pull-base for the other architecture" "$(cat "$tmp/build.out")"
grep -q '^pull --platform linux/amd64 ' "$tmp/log/podman.log" && pass || fail "build.sh pulls the base of the other architecture on request" "$(cat "$tmp/log/podman.log")"

prepare
build --arch arm64 >"$tmp/build.out" 2>&1 || fail "build.sh with the base image in place" "$(cat "$tmp/build.out")"
grep -q '^pull' "$tmp/log/podman.log" && fail "build.sh pulled without being asked" || pass
grep -q -- '--proto =https --proto-redir =https' "$tmp/log/curl.args" && pass || fail "build.sh fetches over https only" "$(cat "$tmp/log/curl.args")"

prepare
rm "$tmp/log/base-present"
build --arch arm64 --pull-base --tag localhost/test:1 >"$tmp/build.out" 2>&1 || fail "build.sh with every file in place" "$(cat "$tmp/build.out")"
grep -q '^pull --platform linux/arm64 docker.io/library/debian@sha256:' "$tmp/log/podman.log" && pass || fail "build.sh pulls the base on request"

for want in '--pull=never' '--no-cache' '--platform linux/arm64' '--build-arg BASE=docker.io/library/debian@sha256:' '--build-arg ARCH=arm64' '--tag localhost/test:1'; do
	grep '^build ' "$tmp/log/podman.log" | grep -q -F -- "$want" && pass || fail "the build call has $want" "$(cat "$tmp/log/podman.log")"
done

for want in ./Containerfile.mndw-0.8 ./lock.sh ./unpack.sh ./toolchains.lock ./archives/node-arm64 ./archives/pnpm-all ./check-cli/pnpm-lock.yaml ./check-cli/package.json ./check-cli/.npmrc; do
	grep -q -x -F "$want" "$tmp/log/context.txt" && pass || fail "the build context holds $want" "$(cat "$tmp/log/context.txt")"
done

grep -q 'amd64' "$tmp/log/context.txt" && fail "the build context holds a file of the other architecture" || pass

# The install of the check CLI must not run package scripts or the plugin's own pnpm hooks, and the launcher of pnpm
# must switch off the download of another pnpm.
grep -q -F -- '--frozen-lockfile --ignore-scripts --ignore-pnpmfile' "$here/Containerfile.mndw-0.8" && pass || fail "the Containerfile installs the check CLI with --ignore-scripts and --ignore-pnpmfile"
grep -q -F -- 'exec /opt/node/bin/node /opt/pnpm/%s --config.manage-package-manager-versions=false' "$here/Containerfile.mndw-0.8" && pass || fail "the launcher of pnpm switches off the download of another pnpm"

# --- check-inside.sh -------------------------------------------------------------------------------------------------
mkdir -p "$tmp/empty-opt" "$tmp/empty-root" "$tmp/work"

out=$(MNDW_IMAGE_DIR=$here MNDW_IMAGE_OPT=$tmp/empty-opt MNDW_CHECK_ROOT=$tmp/empty-root MNDW_CHECK_WORK=$tmp/work sh "$here/check-inside.sh" 2>&1)
rc=$?

equals "check-inside.sh exits 1 when things are missing" 1 "$rc"
echo "$out" | grep -q '^MISSING: the check CLI is not installed' && pass || fail "check-inside.sh names the missing check CLI" "$out"
echo "$out" | grep -q "^MISSING: $tmp/empty-opt/mndw-check/mndw repo entry" && pass || fail "check-inside.sh names the missing launcher" "$out"
[ "$(echo "$out" | grep -c '^MISSING:')" -ge 2 ] && pass || fail "check-inside.sh names each thing on its own line" "$out"
echo "$out" | tail -n 1 | grep -q 'thing(s) missing' && pass || fail "check-inside.sh ends with the count" "$out"

touch "$tmp/empty-root/su"
chmod 4755 "$tmp/empty-root/su"

out=$(MNDW_IMAGE_DIR=$here MNDW_IMAGE_OPT=$tmp/empty-opt MNDW_CHECK_ROOT=$tmp/empty-root MNDW_CHECK_WORK=$tmp/work sh "$here/check-inside.sh" 2>&1)
echo "$out" | grep -q "^MISSING: setuid or setgid file $tmp/empty-root/su" && pass || fail "check-inside.sh names a setuid file" "$out"

# Tools that must not be in the image: stubs of every one on the path make each be named.
mkdir -p "$tmp/stubs"

for tool in apt apt-get dpkg curl wget ssh openssl nimble atlas npm npx corepack; do
	printf '#!/bin/sh\n' >"$tmp/stubs/$tool"
	chmod 755 "$tmp/stubs/$tool"
done

out=$(PATH=$tmp/stubs:$PATH MNDW_IMAGE_DIR=$here MNDW_IMAGE_OPT=$tmp/empty-opt MNDW_CHECK_ROOT=$tmp/empty-root MNDW_CHECK_WORK=$tmp/work sh "$here/check-inside.sh" 2>&1)

for tool in apt apt-get dpkg curl wget ssh openssl nimble atlas npm npx corepack; do
	echo "$out" | grep -q "^MISSING: $tool is installed" && pass || fail "check-inside.sh names the forbidden tool $tool" "$out"
done

# The install scripts of the check CLI: what a script leaves behind says whether it ran.
command -v node >/dev/null 2>&1 || fail "these tests need node, which check-inside.sh runs to read the installed packages"

package() {
	dir=$tmp/opt/mndw-check/node_modules/.pnpm/$(echo "$1" | tr / +)@0.0.1/node_modules/$1
	mkdir -p "$dir"
	printf '{"name":"%s","scripts":{"postinstall":"node x.js"}}\n' "$1" >"$dir/package.json"
}

inside_opt() {
	MNDW_IMAGE_DIR=$here MNDW_IMAGE_OPT=$tmp/opt MNDW_CHECK_ROOT=$tmp/empty-root MNDW_CHECK_WORK=$tmp/work sh "$here/check-inside.sh" 2>&1
}

rm -r -f "$tmp/opt"
package esbuild
mkdir -p "$tmp/opt/mndw-check/node_modules/.pnpm/esbuild@0.0.1/node_modules/esbuild/bin"
printf '#!/usr/bin/env node\n' >"$tmp/opt/mndw-check/node_modules/.pnpm/esbuild@0.0.1/node_modules/esbuild/bin/esbuild"
inside_opt | grep -q '^ok: esbuild has an install script and it has not run' && pass || fail "check-inside.sh accepts esbuild whose launcher is still there"

printf '\177ELF binary' >"$tmp/opt/mndw-check/node_modules/.pnpm/esbuild@0.0.1/node_modules/esbuild/bin/esbuild"
inside_opt | grep -q '^MISSING: the install script of esbuild has run' && pass || fail "check-inside.sh names an esbuild whose script ran"

package @parcel/watcher
inside_opt | grep -q '^ok: @parcel/watcher has an install script and it has not run' && pass || fail "check-inside.sh accepts @parcel/watcher with no build folder"

mkdir -p "$tmp/opt/mndw-check/node_modules/.pnpm/@parcel+watcher@0.0.1/node_modules/@parcel/watcher/build"
inside_opt | grep -q '^MISSING: the install script of @parcel/watcher has run' && pass || fail "check-inside.sh names a @parcel/watcher whose script ran"

package something-new
inside_opt | grep -q '^MISSING: something-new has an install script and is not on the known list' && pass || fail "check-inside.sh names an install script that is not on the known list"

refuses "check-inside.sh: the lock is not mounted" 1 "not mounted" env MNDW_IMAGE_DIR="$tmp/none" sh "$here/check-inside.sh"

echo "image tests: $count checks, $failures failed"

[ "$failures" -eq 0 ]
