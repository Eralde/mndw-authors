# Migrations

One file per schema change, named `NNNN_name.sql` (four digits, lower case, no gap in the numbers). The service
applies the files it has not applied yet when it opens the database, each in its own transaction. A released file is
never edited: a change is a new file.

`0001_accounts.sql` holds accounts, sign-up links and sessions. Link tokens and session ids are stored as their
SHA-256, never as the value. `0004_admin_authentication.sql` adds blocking, encrypted authenticator enrollment and
per-session admin verification; migration `0001` stays unchanged.
