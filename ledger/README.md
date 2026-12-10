# ledger

`ledger` is the record of what a database has run, and the one place that
compares that record with a `migration.Registry`. It reads two tables,
`schema_migrations` (one row per applied migration) and
`schema_migration_events` (the append-only history), and `Reconcile` turns
them plus the registry into one verdict per sequence. `apply`, `drift`, the
CLI and the console all act on those verdicts; none of them compares applied
rows with registered migrations on its own.

## Reconcile

`Reconcile(registered, applied, events)` does no I/O. It returns one `Entry`
per sequence that appears in the registry or in the applied rows, sorted,
each with a `State`:

| State | Means | Pending | Adopt | Blocks apply | Drift |
|---|---|:-:|:-:|:-:|:-:|
| `applied` | registered, applied, checksums match | | | | |
| `pending` | registered, not applied | ✓ | | | |
| `adoptable` | a squash baseline this database can record without running | ✓ | ✓ | | |
| `behind` | a baseline this database can neither adopt nor run | ✓ | | ✓ | ✓ |
| `superseded` | applied below the baseline, and the baseline replaced it | | | | |
| `checksum_drift` | applied, but the file has changed since | | | ✓ | ✓ |
| `orphan_applied` | applied, but no longer registered and not below a baseline | | | ✓ | ✓ |
| `reverted` | applied, then marked reverted in the event history | | | | ✓ |

The four columns are a `Rule`, and `RuleFor(state)` is how every caller
decides what to do: `Pending` counts toward `GateCheck` and the plan, `Adopt`
makes the runner record the migration without running its SQL,
`BlocksApply` stops `apply` until someone resolves it, and `Drift` puts it in
a drift report. A state this version of dbmgr doesn't know gets a rule that
blocks apply and reports drift, together with an error naming it, so an
older binary refuses a newer database instead of running over it.

A baseline's verdict depends on what the database ran below it. A fresh
database has nothing below it, so the baseline is `pending` and runs. One
that applied exactly the chain the baseline replaced, with the same
checksums (`migration.ReplacesHash` over its applied rows matches the
header), is `adoptable`. Anything in between is `behind`, and
`BehindError` explains what to apply on the previous release first:

```
dbmgr: database is behind the baseline: baseline 58 (baseline):
migration 41 is not applied; apply through 57 on the previous release first
```

`Pending(registry, applied)` returns the migrations whose rule says
`Pending`, and `Verify(entries)` returns the first entry that blocks apply.
`Summarize` prints the per-state counts every surface shows, in a fixed
order.

## Events

Each event is a `MigrationEvent` row in `schema_migration_events`. Rows are
inserted and never updated or deleted. There are three kinds:

- `apply`: the runner applied the migration. It is written in the same
  transaction as the `schema_migrations` row, so a migration is never
  recorded without its event.
- `adopted`: the runner recorded a baseline without running it. `Reason`
  names the chain and its hash.
- `mark_reverted`: someone undid the migration outside dbmgr and recorded
  it with `MarkReverted`, with an actor and a reason. The applied row stays,
  and `Reconcile` reports the migration `reverted` once any such event
  exists for it. Only `Status` passes events in: the runner and `Pending`
  call `Reconcile` without them, since a reverted migration neither blocks
  an apply nor runs again.

A revert in dbmgr is always a new forward migration. `MarkReverted` exists
for the revert that already happened by hand, so the history says so.

`AppendEvent` takes a `Queryer`, satisfied by both `*sql.DB` and `*sql.Tx`,
so the runner can append inside its migration's transaction. `QueryEvents`
reads one sequence's events, or all of them for a negative sequence.
`Status(ctx, db, registry)` reads both tables and the events and returns the
reconciled entries with their history attached; it backs `schema status`.

## The lock file

After a successful apply the runner renders `LockFileFrom(applied)`, a YAML
list of every applied row, and hands it to a `LockWriter`. dbmgr installs no
writer by default. Writing a file and committing it is a developer
workflow; a migration job in a cluster has no repository to write into, and
a test applying to a scratch database would only leave files behind. A host
that wants the file passes its own writer to `apply.Runner.WithLockWriter`
and `cli.Config.LockWriter`.

`BuildInfo` is the build that ran a migration. Its `Revision` goes into every
applied ID and the plan; `RevisionOrUnknown` returns `unknown` when the host
set none. It is passed in, not discovered, because `git rev-parse` means
nothing inside a container built from the source it migrates.

## Files

| File | Holds |
|---|---|
| `reconcile.go` | `State`, `Rule`, `RuleFor`, `Reconcile`, `Pending`, `Verify`, `Summarize` |
| `event.go` | `MigrationEvent`, `AppendEvent`, `QueryEvents`, `MarkReverted`, `Status`, `QueryApplied` |
| `lockfile.go` | `LockFile`, `LockWriter`, `BuildInfo` |

`reconcile_test.go` covers every state, including each way a baseline can be
behind, with no database.
