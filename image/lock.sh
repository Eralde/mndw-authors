#!/bin/sh
# Reads image/toolchains.lock. It is run on the host by build.sh and in the image build by unpack.sh and the
# Containerfile, so it uses only POSIX sh, awk, wc and a checksum program.
#
# Usage:
#   lock.sh validate <lock>                         every refusal of the file's rules, one per line; exit 1 if any
#   lock.sh level <lock>                            the level
#   lock.sh base <lock>                             the base image reference
#   lock.sh archive <lock> <name> <arch>            "<version> <arch> <checksum> <size> <url>" (arch all matches both)
#   lock.sh archives <lock>                         the names of the archives, once each
#   lock.sh npm <lock> <package>                    "<version> <integrity>"
#   lock.sh verify <lock> <name> <arch> <file>      checks the file's size (when known) and checksum
#
# Awk here is mawk-compatible: no {n} repetitions in a pattern.
set -eu

validate() {
	[ -f "$1" ] || {
		echo "lock: $1 does not exist"

		return 1
	}

	awk '
	function hex(s, n) {
		return length(s) == n && s ~ /^[0-9a-f]+$/
	}
	function bad(msg) {
		printf "lock: line %d: %s\n", NR, msg
		failed = 1
	}
	/^[ \t]*#/ || /^[ \t]*$/ {next}
	{
		kind = $1
		if (kind == "level") {
			if (NF != 2) bad("level needs one value")
			else if ($2 !~ /^[0-9]+\.[0-9]+$/) bad("level " $2 " is not major.minor")
			levels++
		} else if (kind == "base") {
			if (NF != 3) bad("base needs a name and a reference")
			else if ($3 !~ /@sha256:[0-9a-f]+$/ || !hex(substr($3, index($3, "@sha256:") + 8), 64)) {
				bad("base " $2 " is not pinned by a sha256 digest")
			}
			bases++
		} else if (kind == "archive") {
			if (NF != 7) {
				bad("archive needs a name, version, arch, checksum, size and address (found " NF - 1 " fields)")
				next
			}
			name = $2; arch = $4; sum = $5; size = $6; url = $7
			if (arch != "arm64" && arch != "amd64" && arch != "all") bad(name " has the unknown architecture " arch)
			if (sum ~ /^sha256:/) {
				if (!hex(substr(sum, 8), 64)) bad(name " " arch ": the sha256 checksum is not 64 hex digits")
			} else if (sum ~ /^sha512:/) {
				if (!hex(substr(sum, 8), 128)) bad(name " " arch ": the sha512 checksum is not 128 hex digits")
			} else {
				bad(name " " arch ": there is no checksum (" sum ")")
			}
			if (size != "-" && size !~ /^[0-9]+$/) bad(name " " arch ": the size " size " is not a number or -")
			if (url !~ /^https:\/\/[^\/]+\/[^ ?#]+$/) bad(name " " arch ": the address is not a plain https address")
			key = name " " arch
			if (key in seen) bad(name " " arch " is listed twice")
			seen[key] = 1
			if (!(name in order)) { order[name] = ++count; names[count] = name }
			archs[name] = archs[name] " " arch
		} else if (kind == "npm") {
			if (NF != 4) bad("npm needs a package, a version and an integrity")
			else if ($4 !~ /^sha512-[A-Za-z0-9+\/]+==$/ || length($4) != 95) bad($2 ": the integrity is not a sha512 npm integrity")
			npms[$2] = 1
		} else {
			bad("unknown kind " kind)
		}
	}
	END {
		if (levels != 1) { printf "lock: there must be exactly one level line (found %d)\n", levels; failed = 1 }
		if (bases != 1) { printf "lock: there must be exactly one base line (found %d)\n", bases; failed = 1 }
		for (i = 1; i <= count; i++) {
			n = names[i]
			a = archs[n]
			if (a == " all") continue
			if (a != " arm64 amd64" && a != " amd64 arm64") {
				printf "lock: %s needs one line for arm64 and one for amd64 (or a single all) and has:%s\n", n, a
				failed = 1
			}
		}
		split("node go zig nim pnpm", want, " ")
		for (i = 1; i <= 5; i++) {
			if (!(want[i] in order)) { printf "lock: the archive %s is missing\n", want[i]; failed = 1 }
		}
		if (!("@mndw/cli" in npms)) { print "lock: the npm line of @mndw/cli is missing"; failed = 1 }
		exit failed
	}' "$1"
}

level() {
	awk '$1 == "level" {print $2}' "$1"
}

base() {
	awk '$1 == "base" {print $3}' "$1"
}

archive() {
	awk -v name="$2" -v arch="$3" '
		$1 == "archive" && $2 == name && ($4 == arch || $4 == "all") {print $3, $4, $5, $6, $7; found = 1}
		END {exit !found}' "$1"
}

archives() {
	awk '$1 == "archive" && !($2 in seen) {seen[$2] = 1; print $2}' "$1"
}

npm() {
	awk -v pkg="$2" '$1 == "npm" && $2 == pkg {print $3, $4; found = 1} END {exit !found}' "$1"
}

# Prints the checksum of a file in the form the lock uses, with whatever program the machine has.
checksum_of() {
	algorithm=$1
	file=$2

	if command -v "${algorithm}sum" >/dev/null 2>&1; then
		"${algorithm}sum" "$file" | awk '{print $1}'
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a "${algorithm#sha}" "$file" | awk '{print $1}'
	else
		echo "lock: neither ${algorithm}sum nor shasum is installed" >&2

		return 2
	fi
}

verify() {
	lock=$1
	name=$2
	arch=$3
	file=$4

	record=$(archive "$lock" "$name" "$arch") || {
		echo "lock: $name has no line for $arch"

		return 1
	}

	# The record has no blanks inside a field.
	# shellcheck disable=SC2086
	set -- $record

	version=$1
	recorded_arch=$2
	want=$3
	size=$4

	[ -f "$file" ] || {
		echo "$name $version ($recorded_arch): $file does not exist"

		return 1
	}

	if [ "$size" != "-" ]; then
		have_size=$(wc -c <"$file" | awk '{print $1}')

		if [ "$have_size" != "$size" ]; then
			echo "$name $version ($recorded_arch): the size is $have_size bytes, the lock says $size"

			return 1
		fi
	fi

	algorithm=${want%%:*}
	expected=${want#*:}

	got=$(checksum_of "$algorithm" "$file") || return 2

	if [ "$got" != "$expected" ]; then
		echo "$name $version ($recorded_arch): the $algorithm checksum is $got, the lock says $expected"

		return 1
	fi
}

command=${1:-}

case $command in
validate | level | base | archive | archives | npm | verify)
	shift
	"$command" "$@"
	;;
*)
	echo "usage: lock.sh validate|level|base|archive|archives|npm|verify <lock> [arguments]" >&2
	exit 2
	;;
esac
