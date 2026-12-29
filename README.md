# mndw-authors

The authors' service for the [mndw](https://github.com/Eralde/mndw) plugin repository: a small web service where a
plugin author signs up, registers a plugin name with a public source repository, and submits a version of it. The
service builds the plugin in an isolated container, checks the result, and puts it in a review queue. After an
admin approves it, the version goes into an unsigned draft of the repository's index, which the publisher checks and
signs with mndw's own command.

**State: in development.** The service has settings, the SQLite store with its migrations, the web layer (security
headers, request log, error pages, CSRF checks, `/healthz`), the development mail outbox, the English and Russian text
catalog, letters through a mail provider, accounts, plugin registration pages, the build queue with its builder, and
the submission of a tag for a build, the check of the built archives, and the review where an administrator approves
or rejects a version. The publishing does not exist yet, so an approved version is not in any catalog, and there is
nothing to install or deploy; the rest of this page describes the service's current limits.

To try it, run `go run ./cmd/mndw-authors --dev` and open <http://127.0.0.1:8080/>. Development mode uses a temporary
database, opens sign-up and writes letters to files (the link of the sign-up letter is in the `.eml` file; the log names the
folder). Without `--dev` the service needs a data folder, an https address and a config file (`internal/config` lists
the settings), and sign-up stays closed until the mail settings below are set.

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
| a wrong authenticator or enrollment code | account address | 10 per 24 hours |
| a wrong authenticator or enrollment code | client address | 50 per 15 minutes |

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
window must not be longer than the hour the link in a letter works, so that a person who is refused has a live
link in the mailbox, if the letters went out. The counters are kept in the database, so a restart does not clear them.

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

## Plugin registrations

A confirmed, signed-in, unblocked account can hold up to 10 plugin names that have no approved version. An approved
name is for good and takes no place. This is a cap on held names and not a rate: names are what an author can squat,
and a cap needs no counter that a restart or a clock change could reset.
Each registration stores a name, an `https` source address, an optional folder and one SPDX license from the list on
the form. Names follow the manifest's lowercase name syntax and are at most 64 characters. The service refuses names
that are built in, reserved in the settings, already held by another registration, or look like one of those. Names
look alike when they are equal after this fold: lowercase, `0`→`o`, `1` and `i`→`l`, `m`→`rn`, `w`→`vv`, and every
hyphen removed, so `file-browser`, `filebrowser` and `filebrowser-` are one name. A look-alike answer never says whose
name it is. The database decides between two registrations that arrive at the same moment.

The source address is checked without contacting it: `https`, a dotted host that is not an IP address in any
spelling, no port, sign-in details, query or fragment, no `.` or `..` segment in the path, printable ASCII only. It is
saved and shown as one spelling: a lowercase host, no trailing slash, no `.git`. The folder is relative, empty for the
source root, and cannot contain `..`, a leading slash, backslashes, spaces at either end or characters that are not
printable (direction marks, zero-width characters, no-break spaces). Addresses and folders are always shown as text;
only a checked `https` address is a link, with `rel="noopener noreferrer nofollow"`.

Every name that begins with `mndw-`, and `mndw` itself, is reserved too, also in look-alike spellings of the start
(`rnndw-x`, `mndvv-x`, any number of hyphens). `mndwx` and `my-mndw-x` are other names and stay allowed.

The config file can set `reserved_plugin_names` to a list of additional reserved names; they are added to the defaults
(`admin`, `api`, `mndw`, `plugins`, `system`), which always stay reserved. Built-in plugin names always come from the
shared mndw module.

Storage and retention: a row holds the account id, the name, its folded comparison key, the address, folder, license,
creation and update times and the approval time. A name belongs to its author from the registration, and no clock
ends that: it stays when versions are rejected, canceled or failed, and when nobody decides for a year. Until a version
is approved the author can give the name back, or an operator can free it (`plugin free`, below); after the first
approval it stays with the author for good. Authors can change the address, folder and license at any time, and give a
name back at once while it has no approved version and no open submission.
A blocked account keeps its rows. Deleting an account removes its unapproved rows and keeps its approved ones, so a
published name cannot be taken by someone else. `account export` lists the rows that remain.

## Forgotten and changed passwords

The sign-in page links to a form with one field, the address. The answer is the same page for an address that an
account uses and for one that none uses: the same status, the same headers and the same database write. Only a known
address gets a letter, and it goes out after the answer, so the time of the answer tells nothing; a letter that cannot
be sent shows only in the log. The link in the letter works once and for one hour (earlier links stay valid until one
is used, then all end), and the page behind it sets the new password. A reset ends every session of the account and
does not sign anyone in: a sign-in needs the password, and an administrator must then enter a current authenticator code. A
signed-in author changes the password on the account page with the current one; the other sessions end and the
reset links end. Both ways send a letter to the address that says the password was changed. It holds no link that
acts. A reset needs letters: when the service has no mail settings (see "Letters" below) the page says that reset is not
available.

What is stored for it: a reset link is a SHA-256 of a random token, the account's number and the end of its hour. A
request for an address that no account uses stores the same row with no account and nothing about the address.

## Administrators and account commands

### Prepare the authenticator key

Generate 32 random bytes and encode them as base64:

```sh
openssl rand -base64 32
```

Put the result in the secrets file as one line: `ADMIN_TOTP_KEY=<base64 value>`. Set `SECRETS_FILE` to the path
passed to the service as `--secrets`. Keep the secrets file at mode `0600`. Back up this key separately from the
database. Restart the service after adding or changing the key. Outside `--dev`, the service refuses the published
development key.

```sh
chmod 600 "$SECRETS_FILE"
```

### Grant an administrator

Run commands in a shell as the operating system user that runs the service. Root and a different user are refused.
Set `DATA_DIR` to the running service's data folder, `ADMIN_ID` and `ACCOUNT_ID` to existing author ids,
`PLUGIN_NAME` to a registered plugin name, and `COMMAND_LOG` to an operator-owned log file. For a normal service,
also set `CONFIG_FILE`, `SECRETS_FILE`, and `BASE_URL` to the exact values used to start it. Keep these values in the
same shell for the commands below. Set the service flags before `admin`, `account` or `plugin`; they must point to the running service's database. Choose one prefix:

```sh
# local service started with --dev --data-dir "$DATA_DIR"
set -- --dev --data-dir "$DATA_DIR"
```

```sh
# normal service
set -- --config "$CONFIG_FILE" --secrets "$SECRETS_FILE" --data-dir "$DATA_DIR" --base-url "$BASE_URL"
```

The command examples use `"$@"` to put those flags first.

Use the account's e-mail address or author id. Keep standard error in the operator log with `2>> "$COMMAND_LOG"`;
standard output carries the one-use enrollment code, so keep it visible to the operator. Do not send that code by
e-mail. Give it to the person through a separate channel.

```sh
mndw-authors "$@" admin grant "$ADMIN_ID" 2>> "$COMMAND_LOG"
```

The administrator signs in with the account password. The enrollment page asks for the one-use code before it shows
the secret and `otpauth://` setup line. Add the account to an authenticator app, then enter its current six-digit
code. The secret is shown only during setup. The next sign-in needs both the password and a current authenticator
code.

### When a code or device is lost

Wrong codes you did not type mean somebody may know the password. Reset the password through its reset letter. That
ends all sessions. Then wait for the account's 24-hour code window to end, or have the operator reset TOTP. If the
mailbox may also be compromised, block the account first.

```sh
mndw-authors "$@" admin reset-totp "$ADMIN_ID" 2>> "$COMMAND_LOG"
```

If the enrollment code was used by somebody else, revoke admin access at once, change the account password after
signing in again, then grant admin access and send the new one-use code through a separate channel.

```sh
mndw-authors "$@" admin revoke "$ADMIN_ID" 2>> "$COMMAND_LOG"
mndw-authors "$@" admin grant "$ADMIN_ID" 2>> "$COMMAND_LOG"
```

If the phone is lost, run `admin reset-totp` and deliver its new enrollment code through a separate channel. If the
key is lost, restore the matching key backup. If that backup is gone, set a new key, restart the service, then run
`admin reset-totp` for each administrator. The stored seeds sealed with the old key cannot be opened.

### Block, delete, and export an account

Blocking ends sessions and deletes reset links. A blocked account cannot sign in or use a reset link. Unblocking
allows a new sign-in, but does not restore old sessions or links.

```sh
mndw-authors "$@" account block "$ACCOUNT_ID" 2>> "$COMMAND_LOG"
mndw-authors "$@" account unblock "$ACCOUNT_ID" 2>> "$COMMAND_LOG"
```

Deletion asks the operator to type the address again; the prompt goes to standard output. `--yes` skips that prompt.
The database row, author id, display name and creation time stay so published plugin records can still name the author. The address, password hash,
sessions, reset and sign-up links, account counters, unapproved plugin registrations and authenticator data are
removed, and so are the account's submissions with their build jobs: rows, logs, snapshots and archives, also those of a
build that is running (the builder stops at its next call). Approved plugin registrations remain to keep their names
reserved. Backups and earlier service logs are not
changed. Mail sent before deletion may remain in the provider's records under its retention policy.

```sh
mndw-authors "$@" account delete "$ACCOUNT_ID" --yes 2>> "$COMMAND_LOG"
```

Export writes the account's service data as JSON to standard output and names omitted credentials with their reasons.
The exported account-pair counters include client IP addresses. Review the output before giving it to the account
owner. Client-only counters are not included.

```sh
mndw-authors "$@" account export "$ACCOUNT_ID" 2>> "$COMMAND_LOG"
```

### Free a plugin name

An administrator may free a name without an approved version when another author asks for it. The command refuses an
unknown name, a name with an approved version, and a name with an open submission (reject or cancel it first). Only the
exact name is freed: for a look-alike it prints the exact name. It asks the operator to type the plugin name again (the prompt names the account id of the holder and goes to
standard output with the other messages); `--yes` skips that prompt. The name and the address of the account that held
it go to standard output, so that the operator can write to the author; the status line on standard error holds the account id and the name, not the address.
The row goes the way it goes when the author gives the name up: the closed submissions of the plugin stay with their
build jobs and files. No author sees them any more; an administrator can still open the page of one by its address.
Anyone can register the name at once.

```sh
mndw-authors "$@" plugin free "$PLUGIN_NAME" --yes 2>> "$COMMAND_LOG"
```

Commands use the running service's database and never start another server. Each command writes one status line to
standard error with the numeric account id. The grant and reset-totp enrollment codes go to standard output.

## Letters

The service sends its letters (the sign-up link, the reset link, the "password changed" notice) through the
[Transactional Email API of Scaleway](https://www.scaleway.com/en/docs/transactional-email/): one HTTPS request per
letter, plain text, no HTML, no tracking. The region is fixed (Paris, `fr-par`). In development mode the letters are
files instead and the provider is never contacted.

### Setting it up

At the provider (once):

1. Create a project for the service and note its project id.
2. Add the domain of the sender address to Transactional Email (region Paris), put the DNS records the console shows
   (SPF, DKIM, MX, DMARC) at your DNS host, and wait until the domain shows as verified. The domain of `mail_from` must
   be exactly that domain.
3. Create an IAM application, a policy for it that allows sending e-mail through the API and nothing else, limited to
   this one project, and an API key for the application. Do not use the key of an owner of the organization. Check the
   name of the permission set in the console. The secret key is shown once.

On the server, the config file (JSON, passed as `--config`) gets two settings next to `mail_from`:

```json
{
  "mail_from": "Plugin repository <noreply@your-domain.example>",
  "mail_project_id": "<project id>"
}
```

The secrets file (passed as `--secrets`) holds one `KEY=VALUE` line for each secret: no quotes or spaces around the
equals sign. Its mode must be `0600`, or the service refuses to start:

```text
MAIL_API_KEY=<secret key>
```

```sh
mndw-authors --config <config file> --secrets <secrets file> --data-dir <data folder> --base-url https://<your host>
```

Which settings do what:

| Setting | Where | What |
| --- | --- | --- |
| `mail_from` | config file | the sender, `Name <address>` |
| `mail_project_id` | config file | the provider's project that the letters belong to; not a secret |
| `MAIL_API_KEY` | secrets file | the secret key of the API key; never printed or logged |
| `ADMIN_TOTP_KEY` | secrets file | base64 for 32 random bytes used to encrypt authenticator seeds; never printed or logged |

- With both `mail_project_id` and `MAIL_API_KEY` the service sends letters, and `signup_open: true` is allowed.
- With neither, the service still starts, but sends no letter: `signup_open: true` is refused, so sign-up stays
  closed, the reset page says that it is not available, and the log says so once at the start. Setting only one of the
  two is refused, because it would look like "no letters" later.
- With `--dev`, a project id or a key is refused: development letters are files, and a copied production secrets file
  must not send mail from a laptop.

To rotate the key: create a second key, replace `MAIL_API_KEY`, restart the service, delete the first key.

To send one trial letter with the same key (the key goes in through standard input, so that it does not show in the
process list; fill in the values in `<...>` yourself):

```sh
. <secrets file>
printf 'header = "X-Auth-Token: %s"\n' "$MAIL_API_KEY" | curl --config - --fail-with-body -sS -X POST \
  https://api.scaleway.com/transactional-email/v1alpha1/regions/fr-par/emails \
  -H 'Content-Type: application/json' \
  -d '{"from":{"email":"<mail_from address>"},"to":[{"email":"<your address>"}],"subject":"Trial letter from the service","text":"Trial.","project_id":"<project id>"}'
```

A good answer holds `"emails":[{"id":"...`. An answer "permission denied" means the key, its rights or the project id
are wrong; "invalid arguments" is usually a sender domain that is not verified yet.

### What a visitor sees and what the limits do

Sending waits for the provider's answer. A sign-up sends its letter while the visitor waits, so a slow provider shows as
a slow page. The client gives up after 20 seconds in total and retries once only when no connection could be made (then
surely no letter left); it never retries after a timeout or an answer, because the provider may have taken the letter.

| What happened | Sign-up page | Counts and link | Reset |
| --- | --- | --- | --- |
| the provider took the letter | "A letter is on its way ..." | stay | the same page |
| surely no letter left (no connection, a refused key or message, a quota) | "The sign-up did not work this time and nothing was saved. Try again later." (503) | taken back, the link is removed | the same page as always; only the log says why; the day's count of reset letters is taken back |
| it is not known (a timeout, a server failure, a broken or unreadable answer) | "It is not clear whether the letter left. If none arrives in a few minutes, check your spam folder and try again." (503) | stay, the link works | the same page; the count stays |

A visitor who asks again and again while the provider is slow is stopped by the same limits as always, because the
counts stay. The reset limit by address (3 an hour) is not given back even when no letter left: only known addresses
would get it back, which would show who has an account; the person waits out the hour.

The log names the failure and never the address or the text of a letter. The provider's own words are not printed, only
the status and the error type, for example `the mail provider refused the key, its rights or the project id (HTTP 403,
permissions_denied)`, `the mail provider's quota is used up (HTTP 429)`, `the mail provider refused the message (HTTP
400, invalid_arguments)`; a failure after which the letter may have left says so (`the letter may have been accepted`).

The provider accepts a letter first and delivers it later, so a success only means "a letter is on its way"; the pages
say no more than that. The log line `the mail provider took a letter` carries the provider's id of the letter, with
which a person who has access to the provider's console can find the letter, its address and its delivery status. The
id and the account number are all the log holds; how long the log is kept is up to whoever runs the service.

### What the provider receives and keeps

Per letter the provider receives the sender, the recipient's address, the subject, the text (with the one-time link in
it), the project id and the IP address of the server. By its published privacy page:

- the content of a letter is kept only while it is processed: until the recipient's server accepts it, the first hard
  bounce, or 36 hours of failed tries; a letter marked as spam 72 hours, a letter held by a blocked domain 15 days; an
  encrypted backup 7 days. A link in a letter can therefore live at the provider for up to 15 days after it expired;
- the sending data is kept as long as the sending domain is active at the provider: both addresses, the subject, the IP
  address that sent the letter, the status and times, each delivery try with the other server's answer, the
  provider's own ids, and its logs and bounce and complaint records. The provider plans to shorten this from 2027. A
  person's records can be deleted on request through its support;
- data stays in France and the EU; letters are scanned for spam and malware, not tracked, not changed and not used for
  training or profiling;
- once the recipient's server has accepted a letter, it is out of the provider's hands.

## Builds

A build job takes a repository address, a tag and an optional folder, and ends with the commit the tag pointed at, a
snapshot of that commit's sources and, when there is an earlier approved snapshot, a difference to it. The service keeps
the queue and the files; it never reads a repository itself. A second program, the builder, does that (below).

- **Queue.** A job is `queued`, `running`, `succeeded` or `failed`; the last two are final and nothing changes them
  later. A builder takes a job with a lease (90 seconds, renewed by every progress call). A lease that runs out puts
  the job back once; the second time it fails with `builder-lost`. An answer that arrives after that changes nothing.
  Time comes from the service's clock only, so a builder cannot make a lease longer.
- **Socket.** The builder talks to the service over a Unix socket (`jobs_socket`, default `/run/mndw-authors/jobs.sock`,
  mode 0660, group `jobs_socket_group`), with the worker token (`BUILDER_TOKEN` in the secrets file, at least 32
  characters, compared in constant time, never logged). There are four calls: take a job, report progress and log, send
  the result, and download the previous snapshot. There is no call that makes a job; jobs come from the service's own
  code and from the operator commands below. Sizes, types and times are bounded; the result is a multipart body in a
  fixed order, and the service writes the snapshot again in its own canonical form (see `internal/snapshot`) instead of
  keeping the builder's bytes. A body that ends early leaves the job running (the builder may send it again); a body that
  breaks the protocol fails the job with `builder-error`. One result upload runs at a time; a second is answered 429
  before its body is read. A snapshot may not hold a `.git` or a `node_modules` folder (in any letter case), so the
  locked packages are always the ones the installer fetches.
- **Failure codes** are the only failure text that is stored or shown: `canceled`, `builder-lost`, `builder-error`,
  `tag-not-found`, `tag-not-commit`, `tag-moved`, `host-not-allowed`, `source-unavailable`, `source-too-large`,
  `source-invalid`, `folder-not-found`, `lockfile-missing`, `go-sum-missing`, `dependencies-failed`,
  `dependencies-too-large`, `toolchain-not-allowed`, `time-limit`, `build-failed`, `build-time-limit`,
  `build-out-of-memory`, `build-no-room`, `build-no-archive`, `archives-too-large`. The list is in `internal/jobs/codes.go`.
- **Operator commands.** `mndw-authors job enqueue [--previous N] <address> <tag> [folder]` and `job show <n>` work on
  the data folder, as the account commands do.
- **Egress proxy** (`internal/builder/egress`). A build container has no network. The builder runs one small proxy per
  stage on a Unix socket that is mounted into the container; the proxy tunnels `CONNECT host:443` for the hosts of that
  stage only, looks the name up itself, refuses every loopback, private, link-local, shared (CGNAT), multicast,
  unspecified, documentation and special address (also inside IPv4-in-IPv6 forms and the server's own addresses), and
  connects to the address it checked, not to the name. `internal/builder/egress/policy_test.go` has the table of ranges.
- **Development.** With `--dev` the service takes `file://` sources and uses a fixed, public worker token, so the two
  programs can be tried on a local repository; a server without `--dev` refuses that token in its secrets file. `--dev` is a command-line flag only: no setting, secret, job or socket
  call turns it on, and a server without it refuses `file://` addresses at the queue and in the builder.

Settings: `jobs_socket`, `jobs_socket_group` (config file); `BUILDER_TOKEN` (secrets file). Without a token the socket
is not opened and no job runs.

### The builder

`mndw-authors-builder` runs as its own Unix user. It asks the service for a job and runs five stages, each in a new
rootless podman container made from one image that is never pulled. The build image is the only one that has pnpm, Go and the
plugin toolchains, so the dependencies stage (3) and the build stage (5) need it; the other three need only Git and a few
standard tools:

1. **resolve** reads the tag with `git ls-remote` and prints the commit (40 hex digits). The commit is recorded at the
   service before anything is fetched. A missing tag is `tag-not-found`; a tag that leads to a tag, a tree or a file is
   `tag-not-commit`.
2. **fetch** fetches that one commit (depth 1, the exact `refs/tags/<tag>` name, so a branch with the tag's name is never
   used), reads the tag again (`tag-moved` if it changed), and writes `git archive` as a tar. The repository's own
   attributes are switched off (`export-ignore`, `export-subst`, line-ending and filter settings do nothing), so the tar
   holds the bytes of the commit. Git runs with no system or user configuration, no hooks, no submodules, no LFS, no
   credentials, no terminal prompt, only the https protocol, and `--` before every address and name.
3. **dependencies** installs with `pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile` and
   `go mod download`. The two flags are what stop the author's scripts and `.pnpmfile.cjs`; the environment alone does
   not (tried with pnpm 10.34.10, 11.29.1 and 12.23.0: with only `npm_config_ignore_scripts=true`, versions 11 and 12
   ran a script and a pnpmfile; with the flags nothing ran in any of the three). Which host pnpm asks is stopped by the
   proxy, not by a setting: in pnpm 10.34.10 a `registries.default` in the project's `pnpm-workspace.yaml` beats even
   `--registry`. For Go the environment holds (`GOENV=off`, `GOWORK=off`, `GOTOOLCHAIN=local`, `GOFLAGS=-mod=readonly`,
   fixed module proxy and checksum database). No `pnpm-lock.yaml` is `lockfile-missing`; Go requirements without `go.sum` is
   `go-sum-missing` (a module with no requirements needs none). A `go` line in a `go.mod` that is newer than the Go of the
   image is `toolchain-not-allowed`; a `toolchain` line is not an error, because `GOTOOLCHAIN=local` makes Go use the
   installed one. This stage needs the build image (pnpm and Go); the stages before it need only Git and a few
   standard tools.
4. **diff** compares the earlier snapshot with the new one with `git diff --no-index` outside any repository, with no
   attributes, no external program and no text conversion. Lockfiles (`pnpm-lock.yaml`, `go.mod`, `go.sum`) go into a
   difference of their own. Both are cut at their caps, and a cut is marked, so a cut difference never reads as "no
   change". Control characters, bad UTF-8 and lines over 8 KiB are cleaned or cut.
5. **build** unpacks the stored snapshot and the installed dependencies read only inputs (`source.tar`, `deps.tar`) and
   runs the plugin's own locked `@mndw/cli`, `mndw zip --target all`, in the plugin folder: no proxy, no relay, no
   network at all. The environment holds nothing of the server: Go gets `GOPROXY=off`, `GOFLAGS=-mod=readonly`,
   `GOTOOLCHAIN=local`, `GOWORK=off`, `CGO_ENABLED=0` and every cache in `/work`. This is the one stage whose `/work` may
   run programs (no `noexec`): the bundlers' native modules are loaded from there. `/work` is memory, so the cap of the
   container (4 GiB) holds the 2 GiB of `/work` and the processes together; the time limit is 15 minutes. The plugin's
   own code runs here on purpose, so the container and everything it writes is hostile. It hands back one tar on
   stdout, and the builder reads it as hostile: only plain files, only the names the manifest gives (`<name>.zip`, or
   `<name>-aarch64.zip`, `-mips.zip`, `-mipsel.zip` when `package.json` has `mndw.backendBuildScript`), each once, each at
   most 10 MiB, 30 MiB in all, and every file is written under a name the builder chooses. The name and the version of
   the plugin are read from the snapshot's own `manifest.json`, not from the container. The service stores the archives
   (`archive.zip` or `archive-<target>.zip` in the job's folder, a size and a digest in `build_archives`) and never opens
   one. What is in an archive is wholly the author's: a replaced `mndw` can write any zip that has the right name, so
   the contents are judged later, by the checks of the plugin repository, not here. The log of every stage keeps its start (16 KiB, sent as it is written) and its end (the last 32 KiB, sent when the
   stage ends), with one line between them that says how many bytes are missing; the service keeps the end of the
   whole log as a second line, behind a first line that says that its start is missing.

An exit of the container becomes a code of its own: a build that fails is `build-failed`, one that runs over its time
limit `build-time-limit`, one that the kernel kills for memory `build-out-of-memory`, a full `/work` `build-no-room`,
a build that ends without every archive it should have made `build-no-archive`, and archives or output over the caps
`archives-too-large`.

A stage that reaches the network (resolve and fetch of an https source, and dependencies) runs the builder's own program
inside the container as a small relay to the proxy socket, so build the builder with `CGO_ENABLED=0`.

A container that outlives the builder (the builder was killed while one ran) would hold up to 4 GiB beside the next
job's. Every container the builder starts carries a label with the identity of its work folder, a random number written
once into `builder.lock` in that folder (so it stays with the folder when the folder is moved or reached through a
link). The builder removes the containers with its own label before it takes its first job and refuses to start when one
cannot be removed (the message says to remove it with podman by hand). After a container that is still there at the end of a run, no further
job is taken until it is gone. Another builder's containers and containers with a similar name are never touched. A
builder holds a lock on its work folder, so a second builder on the same folder refuses to start.

The host never unpacks an author's archive; every unpacking happens inside a container. What the builder keeps of a
job (the snapshot, the installed dependencies for the later build stage) is in `--work-dir`, removed when the job ends.

```sh
sh scripts/dev-image.sh                      # a small local image with git and busybox, built with no network
# That image runs the first three stages. A plugin with a package.json also needs pnpm and the build stage: use the
# build image (image/build.sh) as --image then.
go run ./cmd/mndw-authors --dev --data-dir "$DATA_DIR" &
go run ./cmd/mndw-authors --dev --data-dir "$DATA_DIR" job enqueue file:///path/to/repo v1 plugin
go run ./cmd/mndw-authors-builder --dev --socket "$DATA_DIR/jobs.sock" --work-dir "$WORK_DIR" \
  --image localhost/mndw-dev-fetch:1 --once
go run ./cmd/mndw-authors --dev --data-dir "$DATA_DIR" job show 1
```

Tests that run real containers are behind a tag and fail, never skip, when the image is missing:
`go test -tags podman ./internal/builder/` (image from `MNDW_TEST_IMAGE`, default the one `dev-image.sh` makes).
The build image is made by `image/build.sh` (see `image/README.md`). The install test needs it and has its own tag:
`MNDW_BUILD_IMAGE=<image> go test -tags 'podman buildimage' -run TestBuildImageDependencies ./internal/builder/`. The
hostile-build tests (a build that reaches for the network, fills memory, `/work`, the process table, the log, leaves a
process behind, ignores signals, hands back links, ten thousand files, an oversize archive, or is no CLI at all) are
`TestBuildImageHostileBuilds` under the same tags; each leaves no container behind and is followed by an honest job.

## Submitting a version

The owner of a held name enters a git tag on the plugin's page and the service queues a build of it. The page of the
submission says where the build is (queued, fetching, building), what came out (commit, log, and for a good build the
archives) and, for a failure, why and what to do. After a good build the archives are checked and then an administrator
reviews the version; the page says where it is.

- **One open submission per plugin**, decided by the database, so two requests at once cannot both pass. A submission
  is open until its build fails or the author cancels it; a good build stays open until a later step closes it or the
  author cancels it. The address, folder and license registered at that moment are copied into it.
- **The tag** is checked with the queue's own rules, and a refused tag says which rule it broke. After a failure that
  was not the commit's (build server, network, a tag that was not there yet) the same tag may be submitted again; after
  one that only a change in the repository cures (the build, a missing lock file, a size limit) a new tag is needed,
  unless the author has corrected the address or folder since. `internal/plugins/submit.go` has the table, one row
  per failure code.
- **Limits.** `submissions_per_day` (config file, 1 to 1000, default 10) per account in 24 hours, and the queue's own
  100 waiting jobs. A submission refused because the queue is full is not counted.
- **Cancel** works on a queued, running or built submission. The job's lease is taken at once; the builder learns of it
  at its next call (within 30 seconds) and removes its container. A new tag can be submitted at once.
- **The name.** An open submission holds its name: it cannot be given back, and an operator cannot free it, until the
  submission is closed (canceled, rejected or ended by a failure). A version waits until an administrator decides or the
  author cancels; no time limit closes it.
- **The end of a build** reaches the submission when its page is read, when the plugin is submitted again, and in a
  check every 15 seconds and at start. The closing is one statement of the database, so a submission ends once and
  sends one letter.
- **Letters.** One on every submission (a notice, for a taken-over account: it says to choose a new password first),
  one when a build fails. They hold texts of the service and values it checked, never a line of the log.
- **The page** is plain HTML without script. While a build runs it reloads itself every 30 seconds and shows no log; an
  ended build's page does not reload and shows the log as text, cleaned of control and direction characters. Only the
  account that holds the name sees a submission: another account's and a missing one give the same 404.
- **Without a builder** (no `BUILDER_TOKEN`) nothing is queued and the plugin page says so.

The first build has no earlier approved snapshot, so no difference is made; the review step will pass one.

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
