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
folder). Without `--dev` the service needs a data folder, an https address and a config file (`internal/config` lists
the settings), and sign-up stays closed: the service has no mail provider, so a letter could not leave it.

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
| a reset request | e-mail address | 3 per hour |
| a reset request | client address | 10 per hour, 30 per 24 hours |
| a reset letter that is really sent | the whole service | 100 per 24 hours |
| a sign-in attempt | e-mail address and client address | 10 per 15 minutes |
| a sign-in attempt | client address | 50 per 15 minutes |
| a sign-in attempt | e-mail address | 100 per 24 hours |
| creating an account behind a link | client address | 30 per hour |
| setting a password behind a reset link | client address | 30 per hour |
| a wrong current password when changing the password | the account's address | 10 per 15 minutes |
| changing the password | client address | 50 per 15 minutes |

A refused request gets a 429 page that says when to try again, sends no letter and costs no password hash. Only wrong
passwords are counted: a sign-in or a password change with the right password gives its own count back. A limit that is
full still refuses the right password, so a stranger who guesses wrongly at an address can keep its owner from signing
in until the window ends; a password reset clears the sign-in counters of the address and is the way in.

**What is not limited:** right passwords. A client that holds an account can sign in or change its password as often as
the password hash slots allow, and while it does, other people may get the "busy" page. The "password changed" notice
letter is in no limit either, so changing the password again and again sends a notice each time.

A reset request is counted when it is made, whether or not an account uses the address, so the answer tells nothing
about accounts. The reset letter itself is counted after the answer, when it is really sent, and only for an address
with an account: requests for made-up addresses use none of the 100 a day. When that budget is full the letter is not
sent, the person sees the usual page, and the log names the rule. The reset limit by address has no daily part: a
window must not be longer than the hour the link in a letter works, so that a person who is refused always has a live
link in the mailbox. The counters are kept in the database, so a restart does not clear them.

**Behind a reverse proxy** the service sees every visitor as the proxy's loopback address, so it takes the client
address from the last entry of `X-Forwarded-For`, and only from a loopback peer. The proxy must set that header
itself and must not pass on the header the visitor sent (Caddy's `reverse_proxy` does this unless `trusted_proxies` is
set). A proxy that sets no readable header makes all visitors one client: the limits then stop everybody together, and
the service logs one warning. IPv6 clients count by their /64.

For the two sign-up rules by address, `name+tag@example.org` counts as `name@example.org`, so tagged variants of one
mailbox share its limit; the letter still goes to the address as typed. Sign-in rules count the address as it is.

What is stored for the limits: the e-mail address as typed at sign-up, reset or login (in lower case; at sign-up
without a `+tag` part) and the client address, in the database, until the window ends (at most 24 hours); an expired
row is deleted at the next counted request or at the next start, so it can stay a little longer. An address that is not
valid is not stored.

## Forgotten and changed passwords

The sign-in page links to a form with one field, the address. The answer is the same page for an address that an
account uses and for one that none uses: the same status, the same headers and the same database write. Only a known
address gets a letter, and it goes out after the answer, so the time of the answer tells nothing; a letter that cannot
be sent shows only in the log. The link in the letter works once and for one hour (earlier links stay valid until one
is used, then all end), and the page behind it sets the new password. A reset ends every session of the account and
does not sign anyone in: a sign-in needs the password, and later the second proof that administrators will have. A
signed-in author changes the password on the account page with the current one; the other sessions end and the
reset links end. Both ways send a letter to the address that says the password was changed. It holds no link that
acts. A reset needs a mail sender, which the service has only in development mode for now: without one the page says
that reset is not available.

What is stored for it: a reset link is a SHA-256 of a random token, the account's number and the end of its hour. A
request for an address that no account uses stores the same row with no account and nothing about the address.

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

The checks work offline once the Go module cache holds the dependencies. A step whose tool is not installed is skipped,
and the last line says how many were skipped.

## License

MIT, see `LICENSE`.
