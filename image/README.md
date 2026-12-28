# The build image

One container image for plugins of one mndw level (here 0.8). The builder starts a fresh container from it for each
stage of a build job (resolve, fetch, dependencies, build, check) and never pulls it. The image holds the toolchains
that `@mndw/cli` 0.8.1 builds with and the check CLI that the service runs on the finished archives.

| File | What it is |
| --- | --- |
| `toolchains.lock` | The one place that names a version, an address, a size or a checksum. |
| `lock.sh` | Reads and checks the lock: its rules, one archive's record, an archive against its record. |
| `build.sh` | Makes the image from the lock: fetches and checks the archives, then runs `podman build`. |
| `unpack.sh` | A step of the image build: checks every archive again, then unpacks them and drops what no stage uses. |
| `Containerfile.mndw-0.8` | The image. Not meant for a bare `podman build`: it needs the build context `build.sh` makes. |
| `check-cli/0.8/` | `package.json` (and `.npmrc`) that pin `@mndw/cli` 0.8.1; `pnpm-lock.yaml` is made once, see below. |
| `check.sh`, `check-inside.sh` | Check a built image the way the builder runs a stage. |
| `test.sh` | Tests of the scripts, without network, podman or an image (`sh scripts/check.sh` runs them). |

## Making the image

Nothing here downloads anything until you run these, in this order, on a machine for each architecture (`amd64` and
`arm64`; a build for the other architecture runs under emulation and is slow).

```sh
# 1. The base image, by the digest in toolchains.lock. build.sh never pulls it unless told to (--pull-base).
podman pull --platform linux/arm64 docker.io/library/debian@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979

# 2. Once: the lockfile of the check CLI. It needs the registry, so build.sh cannot make it. The .npmrc next to it
#    leaves out any package younger than a week (except @mndw/*). Read the diff, commit it.
cd image/check-cli/0.8
npx --yes pnpm@10.34.10 install --lockfile-only --ignore-scripts --config.manage-package-manager-versions=false
cd ../../..

# 3. The image: fetches five files (below), checks each one, installs Debian's git and CA certificates, installs the
#    check CLI from its lockfile. It builds with --no-cache, so a rebuild takes the packages of that day.
sh image/build.sh

# 4. Check it. --builds also builds a hello world with Go, Zig and Nim from cold caches and prints the times.
sh image/check.sh localhost/mndw-build:0.8-arm64 --builds
MNDW_BUILD_IMAGE=localhost/mndw-build:0.8-arm64 go test -tags 'podman buildimage' -run TestBuildImageDependencies ./internal/builder/

# 5. The real resolve, fetch and diff scripts and the relay, in the finished image (no other step runs them there).
#    Run the commands of steps 4 and 5 one after the other: a test of step 5 fails when it finds a container of the
#    other run still there.
MNDW_TEST_IMAGE=localhost/mndw-build:0.8-arm64 go test -tags podman ./internal/builder/

# 6. Free the disk: the build leaves the layers of its first stage, untagged. This removes EVERY untagged image of this
#    user's podman, also ones that belong to other projects.
podman image prune
```

A build needs about 2.2 GB of free disk at its highest point (an estimate from the sizes below, not measured): the
downloaded files (175 MB, kept in `~/.cache/mndw-authors/image` and copied once into the build context), the layers of
the first stage (the archives and what they unpack to, about 800 MB) and the layers of the image itself (about 1 GB).
After step 6 the image (1 GB) and the download cache remain. Each architecture needs its own.

`build.sh` refuses, before it downloads or builds anything, an unknown architecture, a lock that breaks its rules (a
missing or malformed checksum, a base image not pinned by a digest, one architecture missing), a missing check-CLI
lockfile, a lockfile that does not hold the CLI and the integrity the lock names, that names a package by an address
or holds a package with no npm integrity (a git or directory package), no podman, and a base image that is not on this
machine for the architecture asked (an image of the other architecture does not count). A downloaded file whose size or checksum differs from the lock is removed and refused; a cached file that
differs is removed and fetched again. The container build checks every archive once more before it unpacks the first.

## What comes from where

| What | Pinned by | Fetched from |
| --- | --- | --- |
| Base image `debian:trixie-slim` | the digest of its index (both architectures in one pin) | the registry, by you, once (step 1) |
| Node 22.24.0, Go 1.26.12, Zig 0.17.1, Nim 2.4.2, pnpm 10.34.10 | sha256 (sha512 for pnpm), size where known, address, per architecture | the makers' own sites, by `build.sh` |
| `@mndw/cli` 0.8.1 and everything it needs | `pnpm-lock.yaml` (integrity of every package) and the integrity in the lock | the npm registry, in the image build |
| git, CA certificates, libstdc++ | **not pinned by a checksum** | Debian's archive, through apt, in the image build |

**The Debian packages.** apt verifies the signatures of Debian's archive, but the versions are whatever the archive holds
on the day: two builds on different days can differ in git, libcurl or the certificate bundle. The cost is a build
that is not byte-for-byte repeatable, and a git or certificate update that arrives without a line in a commit. What is
done about it: the base is pinned by digest, so only these few packages move; no recommended packages are installed;
each image keeps the list of what it holds in `/opt/mndw/packages.txt`; and an image that passed `check.sh` is kept by
its digest. A stricter way, not used here, is to point apt at a dated snapshot of the archive; the date must not be
earlier than the base image's packages, which only a first build can show.

**Why these versions.** All are the ones `@mndw/cli` 0.8.1 itself names: Zig 0.17.1 and Nim 2.4.2 exactly (it refuses
any other), Node 22 (`engines`), Go 1.26 at 1.26.2 or later (the `go` line of every 0.8 template and example, and the
CLI's own rule for the mips targets). Go 1.27 is not in the image: `GOTOOLCHAIN=local` makes a plugin with a `go 1.27`
line fail with `toolchain-not-allowed`, and a device build for level 0.8 does not promise that.

**pnpm 10.34.10, not 12.** Both read the same lockfile format (9.0). The image takes 10 because it is one JavaScript
tarball whose npm integrity is known; pnpm 12 is a native program per architecture, in a second package that is not
pinned yet, and its wrapper downloads the program at first use when it is missing, which no stage may do. The lockfile
of mndw's own repository, written by pnpm 12 locally, is installed with `--frozen-lockfile` by pnpm 10 in mndw's CI.
A plugin's `packageManager` field does not choose the pnpm: the launcher in the image puts
`--config.manage-package-manager-versions=false` in front of every call, because the build stage and the CLI start
`pnpm run` and `pnpm exec` themselves, and neither an environment variable nor the plugin's own settings file stops a
download of another pnpm. There is no corepack in the image (npm and corepack are removed from Node).

Two things a plugin author can meet: `engines.pnpm: ">=11"` stops pnpm 10 whatever the flag ("Expected version: >=11"),
and a lockfile written by pnpm 11 or 12 that uses `patchedDependencies` may fail under `--frozen-lockfile`, because
10 and 11 store them differently (read in pnpm's code, not run).

**Install scripts of the check CLI.** The packages are installed with `--ignore-scripts` (also in `.npmrc`). Of the
CLI's dependencies two have an install script: `esbuild` (`postinstall` only swaps its launcher for the binary it
already finds in `@esbuild/<platform>`) and `@parcel/watcher` (`install` builds from source only when
`npm_config_build_from_source=true`). Neither is needed to run `mndw repo entry`. `check-inside.sh` looks at every
package of the installed tree with an install script: for these two it looks for what the script would have left
behind (esbuild's launcher replaced by a binary, a `build` folder in `@parcel/watcher`) and says so when the script has
run; any other package with such a script is named, so a CLI update that brings a third is seen.

## What the image is

Read-only root, user `1000:1000` (an entry in `/etc/passwd`; any other numeric user works as well), no entrypoint, no
setuid or setgid file, no `apt`, `dpkg`, `curl`, `wget`, `ssh` or `openssl`, no network at start, nothing that runs at
start. `HOME` and `TMPDIR` point into `/work`, which the builder mounts as the one writable folder.

| Where | What |
| --- | --- |
| `/opt/node`, `/opt/go`, `/opt/zig`, `/opt/nim` | the toolchains (Node without npm, corepack and headers; Go without its tests, API files and test data; Nim as `bin/nim`, `lib` and `config` only: no `nimble` or `atlas`, which download packages) |
| `/usr/local/bin/pnpm` | a launcher for `/opt/pnpm` |
| `/opt/mndw-check/mndw` | the check CLI's launcher. It is not on `PATH`, so it never stands in for the plugin's own locked `mndw`. The check stage runs `/opt/mndw-check/mndw repo entry <archives>` |
| `/opt/mndw/packages.txt` | the Debian packages and their versions |

The environment of the image: `GOENV=off`, `GOTOOLCHAIN=local`, `GOFLAGS=-mod=readonly`, `GOCACHE`, `GOPATH` and
`GOMODCACHE` in `/work`, `ZIG_GLOBAL_CACHE_DIR=/work/zigcache`, `XDG_CACHE_HOME=/work/cache`. The builder sets its
own values on top for each stage.

### What a stage can run from `/work`

The builder mounts `/work` as a tmpfs with `noexec,nosuid,nodev`. That is right for resolve, fetch, dependencies, diff
and check, which run only what the image holds. It is **not** right for the build stage. Tried with rootless podman and
the flags `ContainerArgs` builds:

| What | In `/work` with `noexec` |
| --- | --- |
| `go build` for arm64, mips and mipsle (no cgo), with the Go cache in `/work` | works |
| `go run` (`go test` and a `go:generate` that runs a Go program start a built program the same way; not tried) | fails: `fork/exec …/b001/exe/hello: permission denied` |
| `zig cc` and `zig c++` for the three targets, Zig's caches in `/work` | works |
| `nim c` through Zig, the nimcache in `/work` | works |
| a native binary in `node_modules` (esbuild) | fails: `Permission denied` |
| a native Node module (`.node`: rollup, `@parcel/watcher`) | fails: `failed to map segment from shared object` |

So `mndw zip` of a plugin with a frontend cannot run with `noexec`: esbuild and the bundlers' native modules are in the
plugin's own `node_modules` under `/work`. A shell script in `/work` (the CLI's `zig-cc-wrapper.sh` for Nim, when the CLI
is installed in `/work`) fails by the same kernel rule, not tried. The build stage therefore needs `/work` **without**
`noexec` (still `nosuid,nodev`, still no network, no capability, a read-only root). What that gives up is small: the stage
runs the author's build scripts anyway, and the image holds Go and Zig to build anything an author wants to run; the
containment is the missing network, the dropped capabilities and the user namespace, not `noexec`. `ContainerArgs` has
`noexec` fixed today; the build stage needs a switch for it. The tool that `go build` needs and `go run` does not is the
one that matters: the CLI only ever calls `go build`.

### What a cold build needs

For a hello world with `net/http`, from empty caches (Go 1.27.4, Zig 0.17.1 and Nim 2.4.2 on arm64 with four CPUs):

| | Time | Cache in `/work` |
| --- | --- | --- |
| `go build`, per target (standard library compiled the first time) | 4 to 6 s | about 85 MB per target, 250 MB for three |
| `zig cc`, per target (musl built the first time) | 13 to 15 s | 57 MB for the first target, 13 MB for each more |
| `zig c++`, per target (libc++ built too) | 18 to 19 s | 8 MB per target more: 107 MB for C and C++ on three targets |
| `nim c` through Zig (one target) | 22 to 25 s | the Zig cache reached 172 MB after two Nim targets as well; the nimcache itself is small |

A plugin with dependencies needs more. A work folder of 2 GiB and 2 to 4 GiB of memory for the build stage is a start;
`check.sh --builds` prints the same numbers for the image as built (Go 1.26.12, any architecture), and they should be
read before the limits are fixed. Nothing in the image is a pre-warmed cache: Go and Zig write to their caches, so a
copy would have to go to `/work` first, which costs the same time as building.

## Size

Per architecture, uncompressed, in MB. The Go, Zig, Nim and Node figures were measured on arm64 here (Zig is the figure
of another build of the same release); the others are estimates.

| Part | MB |
| --- | --- |
| Debian trixie-slim | 80 (estimate) |
| git, CA certificates, libstdc++ | 60 (estimate) |
| Node 22 (the binary only) | 117 |
| Go 1.27.4, trimmed (1.26.12 is close) | 209 |
| Zig 0.17.1 | 256 |
| Nim 2.4.2, trimmed to `bin/nim`, `lib`, `config` | 18 |
| pnpm 10 | 25 (estimate) |
| `@mndw/cli` and its dependencies | 200 (estimate; its direct dependencies alone are 140) |
| **Total** | **about 940** |

Could be left out: Zig and Nim together are 330 MB, if C, C++ and Nim backends were not offered. The Angular, Vue and
Svelte compilers are about 60 MB of the CLI, and `mndw repo entry` probably never loads them, but that has to be tried on
the finished image before they are removed. The CLI's `@mndw/mndwd-*` packages (the daemon for `mndw dev`) are about
40 MB and are not used by a check; dropping them is a `pnpm` override in `check-cli/0.8/package.json`, also to be tried.

## Changing a version

Change the line in `toolchains.lock` after reading the new file's checksum from its maker's own page (never from the
file you downloaded), build, and run `check.sh`. A new level gets its own `Containerfile.mndw-<level>`, `check-cli/<level>/`
and lock; the CLI's `major.minor` must equal the level (`check.sh` asserts it).

## Tests

`sh scripts/check.sh` runs `sh -n` on every script here and `sh image/test.sh`: the rules of the lock (one row per
rule), a file against its record, what `unpack.sh` keeps and drops and that it unpacks nothing when one archive is
wrong, every refusal of `build.sh` and its call of podman and curl (with stubs for both), the text of the Containerfile
lines that must not change (`--ignore-scripts`, the launcher's flag), and that `check-inside.sh` names what is missing,
every forbidden tool and an install script that has run. `image/test.sh` needs `node`. Nothing builds the image in CI.
