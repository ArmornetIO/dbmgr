# DBMGR

**Database Migration Generation and Reporting: Postgres migrations kept as a ledger. You write plain SQL, every apply is checksummed, and when the database drifts DBMGR writes the migration that closes the gap.**

DBMGR applies a directory of SQL files to Postgres. Applied migrations can't
change: edit one or delete one, and the next apply refuses before it touches
the database. To find drift, DBMGR replays the chain into a scratch database
and compares it with the live one, then writes the next migration from the
difference. A CLI and a read-only web console, both in one binary, report the
state of every database you point it at.

<img src="docs/scenes/dbmgr-generate.gif" width="100%" alt="DBMGR applies two pending migrations to a live database. Someone adds a column by hand; dbmgr drift replays the migration chain into a shadow database, finds the extra column, and dbmgr generate writes migration 0006 with its rollback derived. The next drift check is clean, and the ledger lists each result">

```
migrations/*.sql ─▶ validate ─▶ plan ─▶ apply (advisory lock, one tx each) ─▶ ledger + events
                                              live schema ◀─▶ shadow replay ─▶ drift / diff / generate
```

- **The file registers itself.** Two comment lines at the top of a migration
  are its whole registration. You keep no manifest and no Go file of
  registrations, and a malformed header fails before anything runs.
- **Applied means frozen.** Each applied migration's checksum is stored. If a
  file changes or disappears afterwards, apply refuses and names the
  migration.
- **Drift is measured.** DBMGR builds the schema your migrations describe in a
  real Postgres and compares it with the live one, table by table and column
  by column, instead of parsing your SQL.
- **The next migration writes itself.** Change a development database by hand
  and `generate` writes the SQL file, rollback line included. It won't write
  a destructive one until you have reviewed it.

## Status

Alpha (`0.0.x`): there is no compatibility promise between releases, so pin
an exact version. The code enforces the following whatever the version:

- a malformed migration header fails validation before anything is applied;
- an applied migration's checksum never changes silently;
- `generate` never overwrites a file, and never writes a migration it flagged
  for review without `--force`;
- a squash is written only after the shadow databases prove it equal.

## Install

```sh
go install github.com/ArmornetIO/dbmgr/cmd/dbmgr@latest
```

The [releases page](https://github.com/ArmornetIO/dbmgr/releases) has
binaries for Linux, macOS and Windows with the web console built in, and a
signed `checksums.txt`. A binary from `go install` doesn't include the
console: `dbmgr ui` serves a placeholder until you build the console in (see
[The console](#the-console)).

## Quick start

A migration is one SQL file, and its first two lines register it:

```sql
-- @migration sequence=1 name=create_widgets schema_major=1 tables=widgets
-- @rollback: DROP TABLE IF EXISTS widgets;
CREATE TABLE IF NOT EXISTS widgets (
    id   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name TEXT NOT NULL
);
```

Save it as `migrations/0001_create_widgets.sql`, then:

```sh
export DATABASE_URL=postgres://…
dbmgr init            # create the two bookkeeping tables
dbmgr schema plan     # what would run, with risk findings per statement
dbmgr schema apply    # run it
dbmgr schema status   # every migration and its state
dbmgr gate            # exit non-zero while anything is pending (CI, init containers)
```

## Migration

- **One transaction per migration**, all under one Postgres advisory lock, so
  two deploys racing each other apply each migration once.
- **`@rollback: not-possible`** marks a migration with no inverse. A revert
  is always a new forward migration. `schema mark-reverted` records a revert
  that was done outside DBMGR.
- **`kind=index`** in the header runs the file outside a transaction. Such a
  file may only hold `CREATE INDEX … CONCURRENTLY` or
  `DROP INDEX … CONCURRENTLY`, so building an index never blocks writes. If a
  build is interrupted, the retry drops the INVALID index it left.
- **`schema plan -out FILE`** writes a checksummed plan, and
  `schema apply FILE` refuses it if anyone edited the file in between.

### Squashing

When the chain gets long, fold it into one baseline:

```sh
dbmgr schema squash --dry-run   # prove it, write nothing
dbmgr schema squash             # write NNNN_baseline.sql, delete the files it replaces
```

The command replays the chain into the shadow database and renders a baseline
with `pg_dump`, which must be installed at the server's major version or
newer. It then replays the new chain into a second database and writes files
only if the two match: the schema, the rows of every table, every sequence
and the dumped DDL. Add `--live-url` to also refuse when a real database has
drifted from its ledger.

The baseline takes the next unused sequence number and lists the chain it
replaces. What happens on the next `schema apply` depends on the database:

- one that applied exactly that chain adopts the baseline without running it;
- a fresh one runs it;
- one partway through the chain is refused: apply the previous release first.

Commit the new file and the deletions together, once every environment has
applied the head of the chain.

## Generation

Change a development database by hand, then have DBMGR write the migration:

```sh
export SHADOW_DATABASE_URL=postgres://…/scratch   # emptied and refilled on every run
dbmgr diff                                        # live schema vs. the replayed chain
dbmgr generate --name add_widget_color            # print the migration for review
dbmgr generate --name add_widget_color --write    # write it into migrations/
```

The new file gets the next free sequence number, a header listing every table
it touches, and a `@rollback` line derived by inverting its statements.
`--select t1,t2` limits it to some tables.

Every statement goes through the same analyzer `schema plan` uses, which
checks for ten risks, among them a `DROP COLUMN`, a `NOT NULL` column with no
default, an index built without `CONCURRENTLY` and an `UPDATE` with no
`WHERE`. If the rollback can't be derived or a statement loses data,
`--write` refuses until you have reviewed the migration and pass `--force`.
Generation also refuses when the chain has a gap in its sequence numbers,
since the missing migration would collide with the new one.

## Reporting

```sh
dbmgr schema status        # each migration: applied, pending, reverted, or what blocks it
dbmgr drift                # exit 2 when the live schema differs from the replayed chain
dbmgr diff -format json    # the same comparison, table by table
dbmgr erd -out schema.ts   # the live schema as a typed TypeScript module
dbmgr capture create       # save the schema as it is now (Apache Arrow), to compare later
dbmgr events               # the append-only ledger: who applied or reverted what, when, at which checksum
dbmgr health               # readiness; without --once it keeps polling, for a sidecar
dbmgr ui                   # the read-only console on 127.0.0.1:8090
```

`dbmgr help` lists every command and flag.

### The console

`dbmgr ui` shows the ledger, status, drift, the ERD, captures and events for
the main database and for any number of extra read-only environments
(`DBMGR_ENV_STAGING=postgres://…`). It can also compare one environment's
schema with another's.

The console is read-only: applying and reverting are CLI commands only. It
has no login, which is why it listens on loopback. `--addr` changes that, but
put an authenticating proxy in front first. Anyone who can reach the console
can read every configured database's schema, and opening the drift view
empties and refills the shadow database.

The console's source is [`examples/dbmgr`](https://github.com/ArmornetIO/showcase/tree/main/examples/dbmgr)
in Showcase, and `ui/` embeds the built bundle. Release binaries include it.
To build it into your own checkout, run this before `go build`:

```sh
git clone https://github.com/ArmornetIO/showcase
cd showcase && npm install
cd examples/dbmgr && DBMGR_UI_DIST=/path/to/dbmgr/ui/dist npm run build
```

## What apply refuses

<img src="docs/scenes/dbmgr-tamper.gif" width="100%" alt="An applied migration is edited on disk and dbmgr schema apply refuses it with a checksum mismatch. It is restored, then another applied migration is deleted, and apply refuses again because the ledger names a migration the chain no longer has. The live database is never touched">

Before it runs anything, every apply compares the chain on disk with the
ledger in the database. Apply refuses, and changes nothing, when:

- a migration's header is malformed, or two files claim one sequence number;
- an applied migration's file was edited
  (`checksum mismatch for migration 3 (add_order_status)`);
- an applied migration's file is gone
  (`applied migration 2 (create_orders) not found in registry`);
- a baseline replaces a chain this database never finished;
- the ledger holds a state this version of DBMGR doesn't know.

The last rule means a state DBMGR doesn't recognise blocks the apply instead
of letting it through. The ledger only grows: `schema_migration_events` is
append-only, and a revert is recorded as a new event.

## In your program

The library never reads the environment or a global: a host passes in
everything it needs. There are two ways to embed it, and most services use
both.

**Migrate at boot.** With `//go:embed`, the migrations compile into your
binary, so the code and the schema it expects can't be deployed apart.

```go
//go:embed migrations/*.sql
var migrations embed.FS

// migrate brings db up to date, or refuses and changes nothing.
func migrate(ctx context.Context, db *sql.DB) error {
	chain := new(migration.Registry)
	src := migration.NewFSSource(migrations, "migrations")
	if err := chain.AddSource(src); err != nil {
		return err
	}
	if err := apply.InitSchema(ctx, db); err != nil {
		return err
	}
	runner := apply.NewRunner(db, chain, 0, "widgets-api", nil)
	return runner.Apply(ctx, nil)
}
```

Every replica can call `migrate` at startup. The advisory lock lets one of
them apply while the others wait, and those then find nothing pending.

**Mount the CLI.** `cli.Run` gives your binary the complete DBMGR command
set, with the same flags and exit codes as the standalone CLI, alongside
commands of your own:

```go
if len(os.Args) > 1 && os.Args[1] == "db" {
	os.Exit(cli.Run(cli.Config{
		Name:          "myapp db",
		Registry:      chain,
		OpenDB:        openDB,
		MigrationsDir: "migrations", // where generate and squash write
		Extra: map[string]cli.Command{
			"seed": {Summary: "load the demo widgets", Run: seed},
		},
	}, os.Args[2:]))
}
```

Both snippets are compiled as examples in
[`apply/example_test.go`](apply/example_test.go) and
[`cli/example_test.go`](cli/example_test.go), so they stay in step with the
API. `cli.Config` documents the remaining hooks: a shadow database, a
lock-file writer, ERD grouping, and the build stamped on each applied
migration.

## Packages

Each package has a README that explains how it works.

```
sqlutil ◀── migration ◀── ledger ◀── apply ◀── drift ◀── squash
   ▲            ▲                                  │
   └── erd ◀────┴──── generate                     └──▶ erd
                         cli, ui: on top of all of them
```

| Package | Does |
|---|---|
| [`migration`](migration) | the chain: file headers, sources, the `Registry`, conflict checks |
| [`ledger`](ledger) | what a database ran, the event history, and `Reconcile`'s verdict per migration |
| [`apply`](apply) | plans and applies under an advisory lock; `GateCheck`, `HealthCheck`, telemetry |
| [`drift`](drift) | the shadow replay, live-against-ledger drift, snapshots, environments |
| [`squash`](squash) | folds the chain into one baseline and proves it equal |
| [`generate`](generate) | writes the next migration from a drift diff |
| [`erd`](erd) | introspects, diffs and captures a Postgres schema |
| [`sqlutil`](sqlutil) | statement splitting, the risk analyzer, rollback inversion |
| [`cli`](cli) | every command, shared by the binary and embedding hosts |
| [`ui`](ui) | the read-only console and its API |
| [`cmd/dbmgr`](cmd/dbmgr) | the standalone binary |

## Configuration

| Setting | Flag | Environment |
|---|---|---|
| Database | `--db-url` | `DATABASE_URL` |
| Shadow database (drift, diff, generate, squash) | `--shadow-url` | `SHADOW_DATABASE_URL` |
| Migrations directory | `--migrations` | `DBMGR_MIGRATIONS` (default `migrations`) |
| Actor recorded in the ledger | | `DBMGR_ACTOR` |
| Advisory lock id | | `DBMGR_ADVISORY_LOCK_ID` |
| Extra read-only environments for the console | | `DBMGR_ENV_<NAME>=<url>` |

The shadow database's contents are thrown away: every comparison drops and
recreates its `public` schema, so never point it at data you need.

## In the database

| Table | Holds |
|---|---|
| `schema_migrations` | One row per applied migration: its id, name, checksum, who applied it, how long it took, and the plan it came from |
| `schema_migration_events` | The append-only history: every `apply`, `adopted` and `mark_reverted`, with its actor, reason and checksum |
| `schema_captures`, `schema_capture_payloads` | What `capture create` saves: each capture's label and metadata, and its Arrow payload |

`dbmgr init` creates the first two.

Spans go to the global OpenTelemetry providers under the `dbmgr` tracer, and
metrics are named `dbmgr.*`.

## Develop

```sh
go vet ./...
go test ./...
```

The Postgres suites (squash, `kind=index` and the shadow-wipe guard) skip
unless `DBMGR_TEST_URL` points at a database where they may create and drop
schemas. Squash also needs `pg_dump` at the server's major version:

```sh
docker run -d --rm -p 5432:5432 -e POSTGRES_PASSWORD=postgres postgres:18-alpine
DBMGR_TEST_URL='postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable' go test -race ./...
```

CI runs that on every pull request. [`CLAUDE.md`](CLAUDE.md) lists the rules a
change has to keep.

The GIFs in this README are figures from
[Showcase](https://github.com/ArmornetIO/showcase), filmed frame by frame by
its `npm run record:scenes`. The terminal text in them is what DBMGR prints.

## Security and license

- **Security:** to report a vulnerability privately, see [SECURITY.md](SECURITY.md).
- **License:** [Apache-2.0](LICENSE).
