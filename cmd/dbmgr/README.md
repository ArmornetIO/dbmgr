# cmd/dbmgr

The standalone `dbmgr` binary. It reads migrations from a directory on disk,
takes its connections from flags or environment variables, and hands
everything else to [`cli`](../../cli), so it has exactly the commands, flags
and exit codes a host gets by mounting `cli.Run`. It adds two commands of its
own: `ui`, which serves the [console](../../ui), and `version`.

```sh
go install github.com/ArmornetIO/dbmgr/cmd/dbmgr@latest
DATABASE_URL=postgres://… dbmgr schema status
```

## What it does at startup

1. Reads `--db-url`, `--shadow-url` and `--migrations` from the command line,
   falling back to `DATABASE_URL`, `SHADOW_DATABASE_URL` and
   `DBMGR_MIGRATIONS` (default `migrations`).
2. Answers `help` and `version` without a database or migrations.
3. Loads every `*.sql` file in the migrations directory into a
   `migration.Registry`. A missing directory stops every command except `erd`
   and `capture`, which only read the live schema, and `ui`, which starts
   with its ledger views empty.
4. Builds the `cli.Config`. `Validate` checks the same directory with
   `migration.ValidateRegistry` before any plan; `DBMGR_ACTOR` (default
   `dbmgr`) is recorded as `applied_by`; the binary's version (the module
   version a `go install …@vX.Y.Z` build carries, else its VCS revision) is
   recorded on each applied migration; `DBMGR_ADVISORY_LOCK_ID` overrides
   the lock id. A lock id that isn't an integer stops the binary rather than
   falling back to the default, which another deployment on the same
   database might be holding.
5. Runs `cli.Run` and exits with its code.

`dbmgr ui` also reads every `DBMGR_ENV_<NAME>=<url>` variable as a read-only
environment for the console's matrix and comparisons, and takes
`--addr HOST:PORT` (default `127.0.0.1:8090`).

No lock writer is installed, so the binary never writes a lock file after an
apply; `dbmgr state pull -out FILE` writes one on request.

## Release builds

The GitHub releases are built from this package for Linux, macOS and Windows
with the console bundle embedded, plus a signed `checksums.txt`. A
`go install` build has no bundle, and `dbmgr ui` serves a page explaining how
to add it; see [`ui`](../../ui#the-bundle).
