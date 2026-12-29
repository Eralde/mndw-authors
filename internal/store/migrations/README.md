# Migrations

One file per schema change, named `NNNN_name.sql` (four digits, lower case, no gap in the numbers). The service
applies the files it has not applied yet when it opens the database, each in its own transaction. A released file is
never edited: a change is a new file.

`0001_accounts.sql` holds accounts, sign-up links and sessions. Link tokens and session ids are stored as their
SHA-256, never as the value. `0004_admin_authentication.sql` adds blocking, encrypted authenticator enrollment and
per-session admin verification; migration `0001` stays unchanged.

`0005_plugin_registrations.sql` stores each author's plugin name, folded uniqueness key, source address, folder,
license, timestamps and optional approval time. A registration never expires: it ends when its author gives the name up,
when an operator frees it, or with the account when it has no approved version. Approved names stay reserved.

`0006_build_jobs.sql` is the queue of build jobs: address, tag, folder, the lease (only its SHA-256), the recorded
commit, the error code and the sizes of the files a finished job left. A job holds no account; the files (snapshot,
patch, log) are outside the database, in a folder named by the job's number.

`0007_build_archives.sql` adds the plugin name and version the builder read from the snapshot's manifest to each job,
and one row per archive of a finished build (target, size, SHA-256). The archives are files in the job's folder; the
service never opens one.

`0008_plugin_submissions.sql` is one row per submitted version: who asked, the registration (cleared when the name is
given back), the address, folder, license and tag as they were at that moment, the letter language, the build job, and
the submission's own end (`outcome` and `closed_at`, empty while it is open). A unique index lets a plugin have one open
submission. Build jobs an operator queued by hand stay as they are and belong to nobody.

`0009_repository_checks.sql` records the check state and, when checks pass, the version and compatibility level of the
entry. The entry and checked archives stay in the job folder; a checking row can be checked again after a restart.

`0010_review_decisions.sql` records who approved or rejected a version (`decided_by`), the reason a rejection gave
(`decision_reason`) and the hash of the archives the decision is for (`decision_hash`). The time is the submission's
`closed_at`.

A rule for the step that publishes: an approved version is published only if the hash of its archive rows (targets and
checksums, as `archivesHash` in `internal/review` computes it) equals `decision_hash`, and the bytes of each archive on
disk give the checksum of its row. A version whose archives changed after the approval is not published.
