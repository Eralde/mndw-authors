#!/bin/sh
# Makes a small local container image for trying the builder on this computer, with no network: a static busybox, this
# computer's own git and the libraries it needs. It is not the build image (that one has pnpm and Go as well); it holds
# only what the resolve, fetch and diff stages use, which is enough to run them for real.
#
# Usage: sh scripts/dev-image.sh [image name]       (default: localhost/mndw-dev-fetch:1)
#
# The image is made again each run. Remove it with: podman rmi <name>
set -eu

name=${1:-localhost/mndw-dev-fetch:1}

busybox=$(command -v busybox || true)
git_bin=$(command -v git || true)

if [ -z "$busybox" ] || [ -z "$git_bin" ]; then
	echo "dev-image: busybox and git must be installed" >&2
	exit 1
fi

if ! "$busybox" true 2>/dev/null || ldd "$busybox" >/dev/null 2>&1; then
	echo "dev-image: $busybox is not a static busybox" >&2
	exit 1
fi

root=$(mktemp -d)
trap 'rm -r "$root"' EXIT

mkdir -p "$root/bin" "$root/usr/bin" "$root/usr/lib" "$root/tmp" "$root/etc"

cp "$busybox" "$root/bin/busybox"

for applet in sh tar head df awk sed find grep mkdir dirname wc cat rm env sort printf true false sleep ls; do
	ln -s busybox "$root/bin/$applet"
done

exec_path=$("$git_bin" --exec-path)

cp "$git_bin" "$root/usr/bin/git"
cp -r "$exec_path" "$root/usr/lib/git-core"

# The libraries of git and of its helpers, at the same paths as on this computer.
for program in "$git_bin" "$exec_path"/git-*; do
	[ -f "$program" ] || continue

	ldd "$program" 2>/dev/null | awk '$3 ~ /^\// {print $3} /^[[:space:]]*\// {print $1}'
done | sort -u | while read -r lib; do
	mkdir -p "$root$(dirname "$lib")"
	cp -L "$lib" "$root$lib"
done

echo 'user:x:1000:1000::/work/home:/bin/sh' >"$root/etc/passwd"

tar -c -C "$root" . | podman import --change 'ENV PATH=/bin:/usr/bin' --change "ENTRYPOINT=[]" - "$name"

echo "$name"
