# Migrations

One file per schema change, named `NNNN_name.sql` (four digits, lower case, no gap in the numbers). The service
applies the files it has not applied yet when it opens the database, each in its own transaction. A released file is
never edited: a change is a new file.

There are none yet: the first change that needs a table adds `0001_<name>.sql`.
