# mndw-authors

The authors' service for the [mndw](https://github.com/Eralde/mndw) plugin repository: a small web service where a
plugin author signs up, registers a plugin name with a public source repository, and submits a version of it. The
service builds the plugin in an isolated container, checks the result, and puts it in a review queue. After an
admin approves it, the version goes into an unsigned draft of the repository's index, which the publisher checks and
signs with mndw's own command.

**State: in development.** The service is not running and this repository holds only its setup: the Go module, the
checks and the CI workflows. There is nothing to install or deploy yet; the rest of this page describes what the
service is meant to be.

## What it is not

- It is not part of mndw and mndw does not depend on it. A Keenetic device never talks to this service; devices read
  the signed plugin repository, as they do today.
- It does not sign anything. Signing keys stay with the person who publishes the repository; the service only
  prepares an unsigned draft that mndw's own command (`mndw repo publish`) checks again before it signs.
- It is not a general build service. It builds mndw plugins, nothing else.

## How it relates to mndw

This repository has its own Go module, `github.com/eralde/mndw-authors`. It will reuse mndw's shared Go code
(`github.com/eralde/mndw/daemon/contracts-go`: manifest validation and, once mndw moves them there, the index format
and its checks) as a normal Go module download, and the `mndw` commands will come from npm (`@mndw/cli`). Nothing is
required in `go.mod` yet. There will be no copied code and no submodule, so the service will judge a plugin by the
same rules a device does.

## Checks

You need Go (the version in `go.mod`). `golangci-lint` and `shellcheck` are used when installed.

```sh
sh scripts/check.sh          # everything CI runs; names each step that failed
sh scripts/fmt.sh <files>    # format Go files (gofmt + go-blanklr)
```

The checks work offline once the Go module cache holds the dependencies. `AGENTS.md` has the details for people and
tools that work on the code.

## License

MIT, see `LICENSE`.
