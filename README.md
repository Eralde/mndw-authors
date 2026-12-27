# mndw-authors

The authors' service for the [mndw](https://github.com/Eralde/mndw) plugin repository: a small web service where a
plugin author signs up, registers a plugin name with a public source repository, and submits a version of it. The
service builds the plugin in an isolated container, checks the result, and puts it in a review queue. After an
admin approves it, the version goes into an unsigned draft of the repository's index, which the publisher checks and
signs with mndw's own command.

**State: in development.** The service has settings, the SQLite store with its migrations, the web layer (security
headers, request log, error pages, CSRF checks, `/healthz`), the development mail outbox, the English and Russian text
catalog, and accounts: sign-up, login and sessions. There are no plugins or builds yet, and
nothing to install or deploy; the rest of this page describes what the service is meant to be.

To try it, run `go run ./cmd/mndw-authors --dev` and open <http://127.0.0.1:8080/>. Development mode uses a temporary
database, opens sign-up and writes letters to files (the link of the sign-up letter is in the `.eml` file; the log names the
folder). Without `--dev` the service needs a data folder, an https address and a config file (see `AGENTS.md`), and
sign-up stays closed: the service has no mail provider, so a letter could not leave it.

The session cookie is `__Host-session` with `Secure`, also in development. By the browsers' documentation,
Chromium and Firefox take a `Secure` cookie from a loopback address over plain http and Safari does not send it
back; this has been checked with curl only and not yet in a browser, so sign-in over plain http in Safari is
expected not to work and in Chromium and Firefox expected to work.

## Limits on letters and sign-in attempts

So that the service cannot be used to flood a mailbox, to guess passwords or to keep every password hash busy, these
are limited. Each limit counts in a fixed window that starts with the first request; the table is in
`internal/accounts/limits.go`.

| What | Counted by | Limit |
| --- | --- | --- |
| a sign-up letter | e-mail address | 3 per hour, 6 per 24 hours |
| a sign-up letter | client address | 10 per hour, 30 per 24 hours |
| a sign-up letter | the whole service | 200 per 24 hours |
| a sign-in attempt | e-mail address and client address | 10 per 15 minutes |
| a sign-in attempt | client address | 50 per 15 minutes |
| a sign-in attempt | e-mail address | 100 per 24 hours |
| creating an account behind a link | client address | 30 per hour |

A refused request gets a 429 page that says when to try again, sends no letter and costs no password hash. Only wrong
passwords are counted: a sign-in with the right password gives its own count back. A limit that is full still refuses
the right password, so a stranger who guesses wrongly at an address can keep its owner from signing in until the
window ends. The counters are kept in the database, so a restart does not clear them.

**What is not limited:** right passwords. A client that holds an account can sign in as often as the password hash
slots allow, and while it does, other people may get the "busy" page.

**Behind a reverse proxy** the service sees every visitor as the proxy's loopback address, so it takes the client
address from the last entry of `X-Forwarded-For`, and only from a loopback peer. The proxy must set that header
itself and must not pass on the header the visitor sent (Caddy's `reverse_proxy` does this unless `trusted_proxies` is
set). A proxy that sets no readable header makes all visitors one client: the limits then stop everybody together, and
the service logs one warning. IPv6 clients count by their /64.

For the two sign-up rules by address, `name+tag@example.org` counts as `name@example.org`, so tagged variants of one
mailbox share its limit; the letter still goes to the address as typed. Sign-in rules count the address as it is.

What is stored for the limits: the e-mail address as typed at sign-up or at login (in lower case; at sign-up without a
`+tag` part) and the client address, in the database, until the window ends (at most 24 hours); an expired row is
deleted at the next counted request or at the next start, so it can stay a little longer. An address that is not valid
is not stored.

## What it is not

- It is not part of mndw and mndw does not depend on it. A Keenetic device never talks to this service; devices read
  the signed plugin repository, as they do today.
- It does not sign anything. Signing keys stay with the person who publishes the repository; the service only
  prepares an unsigned draft that mndw's own command (`mndw repo publish`) checks again before it signs.
- It is not a general build service. It builds mndw plugins, nothing else.

## How it relates to mndw

This repository has its own Go module, `github.com/eralde/mndw-authors`. It will reuse mndw's shared Go code
(`github.com/eralde/mndw/daemon/contracts-go`: manifest validation and, once mndw moves them there, the index format
and its checks) as a normal Go module download, and the `mndw` commands will come from npm (`@mndw/cli`). `go.mod` does
not require them yet. There will be no copied code and no submodule, so the service will judge a plugin by the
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
