# apply

`apply` is the package that changes a database. `Planner` works out what
would run and writes it down as a plan; `Runner` runs it, one migration per
transaction, under a Postgres advisory lock, and records each one in the
ledger. The read-only checks a deploy asks before it serves (`GateCheck`,
`HealthCheck`, `Drift`) live here too, as does dbmgr's OpenTelemetry setup.

## Migrate at boot

The usual embedding runs every replica's migrations at startup:

```go
chain := new(migration.Registry)
if err := chain.AddSource(migration.NewFSSource(files, "migrations")); err != nil {
	return err
}
if err := apply.InitSchema(ctx, db); err != nil {
	return err
}
runner := apply.NewRunner(db, chain, 0, "widgets-api", nil)
return runner.Apply(ctx, nil)
```

`InitSchema` creates `schema_migrations` and `schema_migration_events` if they
don't exist, and widens an older events table to accept `adopted`. They are
created here rather than by a numbered migration because the very first
migration already writes to both. `NewRunner`'s `0` picks dbmgr's default
advisory lock id; pass your own to keep two applications on one database
from waiting on each other. `"widgets-api"` is recorded as `applied_by` on
every row, and `nil` means no metrics. The same code, reading
`testdata/migrations`, is `Example` in `example_test.go`.

## What Apply does

`Apply(ctx, plan)` runs these steps, and stops at the first that fails:

1. Take `pg_advisory_lock(id)`. A second replica blocks here until the first
   finishes, then finds nothing pending.
2. If a plan was passed, check its `plan_sha` (below).
3. Read `schema_migrations`, run `ledger.Reconcile` against the registry and
   refuse on any entry whose rule blocks apply: an edited file, a missing
   file, a baseline the database is behind on, an unknown state. Which
   pending baselines to adopt is decided now, under the lock, not taken from
   a plan that might predate another replica's apply.
4. Take the pending migrations from the plan, or from the ledger when there
   is none. A plan naming a sequence the registry doesn't hold is refused.
5. Run each migration in sequence order:
   - an ordinary migration runs its SQL, inserts its `schema_migrations` row
     and appends its `apply` event in one transaction, so a failure leaves
     nothing behind;
   - a baseline marked for adoption writes only the row and an `adopted`
     event;
   - a `kind=index` migration runs each statement on its own, outside any
     transaction, then records itself in a second transaction. That is not
     atomic: a failure partway leaves earlier statements applied and no row,
     so the next apply runs the file from the top. Before each statement the
     runner drops an `INVALID` index that an interrupted
     `CREATE INDEX CONCURRENTLY` left behind, since `IF NOT EXISTS` would
     otherwise skip it silently.
6. If a `LockWriter` is installed, hand it the lock file.
7. Release the advisory lock.

## Plans

`Planner.Plan(ctx, target)` returns two `migration.PlanArtifact`s, the
forward plan and its rollback, without changing anything. Before planning it
runs the validator the host installed with `WithValidator`, normally
`migration.ValidateRegistry`, so a chain that disagrees with its files can't
be planned. Without a validator nothing checks the files, which is how a
migration gets skipped silently; hosts that own the files should always set
one.

The forward plan lists each pending migration's SQL and runs every statement
through `sqlutil.Analyze`. Findings that `sqlutil.Blocking` marks (an
`UPDATE` or `DELETE` without `WHERE`, several unrelated tables in one
statement) go in `Errors`; the rest go in `Warnings`. `target`, when set,
keeps the migrations whose header lists that table, plus those that list no
tables at all.

`plan_sha` is the SHA-256 of the plan's YAML with that field empty.
`VerifyPlanSignature` recomputes it, so `schema apply FILE` refuses a plan
edited after it was written. It is a checksum, not a signature: there is no
key, so it catches an edit, not a forgery.

The rollback plan lists the pending migrations last to first and inverts
each one's statements with `sqlutil.InvertSQL`. It does not read the files'
`@rollback` lines, and a statement it can't invert becomes a
`-- TODO: manual rollback` comment. Within one migration the inverses keep
the forward order, so a migration that creates a table and then one that
references it rolls back by dropping the referenced table first, which
Postgres refuses: read a rollback plan before running it. A pending
`DROP COLUMN` means no rollback plan at all.

`Planner.DryRun` runs each pending migration's SQL in a transaction that is
always rolled back, which catches syntax errors and broken references against
the real schema without changing it.

## Checks

| Function | Answers | Used by |
|---|---|---|
| `GateCheck` | how many migrations are pending; an error when any are | `dbmgr gate`, CI, init containers |
| `HealthCheck` | is the database reachable with nothing pending | `dbmgr health`, readiness probes |
| `Drift` | every ledger entry that blocks apply or is still pending, as text | `dbmgr schema drift` |
| `StateList` | the `schema_migrations` rows | `dbmgr state list` |
| `ValidateLockFile` | does a lock file's checksums match the registry | `dbmgr schema validate` |

`Drift` here compares the ledger with the registry. The structural
comparison, live schema against a replay of the chain, is the `drift`
package.

## Telemetry

Spans start from `Tracer()`, the global OpenTelemetry provider's `dbmgr`
tracer: `db.model.apply` per apply, a `db.model.migration` child per
migration, and spans for the lock, the checksum check and the gate. Pass
`NewMetrics(provider)` to `NewRunner` to record:

| Metric | Kind |
|---|---|
| `dbmgr.migrations_applied_total`, `dbmgr.migrations_failed_total` | counters |
| `dbmgr.migration_duration_ms`, `dbmgr.lock_wait_duration_ms` | histograms |
| `dbmgr.pending_migrations`, `dbmgr.schema_drift_count`, `dbmgr.health` | gauges |

## Files

| File | Holds |
|---|---|
| `runner.go` | `Runner`, `Apply`, `InitSchema`, `GateCheck`, `Drift`, `StateList`, `ValidateLockFile` |
| `plan.go` | `Planner`, plan checksums, the rollback plan, `DryRun` |
| `health.go` | `HealthCheck` |
| `telemetry.go` | span and attribute names, `Metrics` |

`migration_kind_pg_test.go` applies `kind=index` migrations to a real
Postgres, including the recovery from an `INVALID` index; it skips unless
`DBMGR_TEST_URL` is set.
