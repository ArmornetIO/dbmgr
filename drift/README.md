# drift

`drift` answers "does this database have the schema its migrations
describe?" without parsing any SQL. It builds the schema the chain describes
by running the chain in a real Postgres, the shadow database, then compares
that with the live database table by table and column by column. The same
package takes the `Snapshot` the console shows and builds the per-environment
matrix.

## The shadow database

`LedgerERD(ctx, shadow, registry, schema)` returns the schema the chain
produces:

1. Compute `LedgerHash(registry)`, a SHA-256 over every migration's sequence
   and checksum. If the shadow's `dbmgr_shadow_marker` table already holds
   that hash, the shadow was built from this exact chain: skip to step 5.
2. Check the shadow is one dbmgr may wipe (below).
3. `DROP SCHEMA public CASCADE`, recreate it, and apply the whole chain with
   an `apply.Runner` that has no lock writer, so a replay can never write a
   lock file.
4. Write the hash into the marker. It is written only after the chain
   applied cleanly, so a failed replay leaves no marker and the next call
   replays again.
5. Introspect the shadow with `erd.Introspect` and remove the bookkeeping
   tables (`schema_migrations`, `schema_migration_events`, the marker and a
   legacy `goose_db_version`), which are never schema drift.

Step 2 is what stops a wrong URL from destroying a real database. dbmgr only
wipes a database whose comment is `dbmgr:shadow` (`ShadowClaim`), or one that
holds no tables yet, which it claims by setting that comment. Anything else
is refused with `ErrNotShadow` and the command that would claim it, if it
really is throwaway:

```
shadow: refusing to wipe a database that is not a dbmgr shadow: "orders" holds
12 relation(s) in public and has no "dbmgr:shadow" comment (if it really is
throwaway: COMMENT ON DATABASE orders IS 'dbmgr:shadow')
```

The claim is a database comment rather than a row because it has to survive
the `DROP SCHEMA` it authorizes. Replay always targets `public`; `schema`
only chooses what is introspected afterwards.

## Comparing with the live database

`AgainstLedger(ctx, live, shadow, registry, schema)` introspects the live
database, builds the ledger's schema as above, and returns a `Report`:

- `Diff` is `erd.Compare(live, ledger)`, so its `AlterSQL` reads as "what
  would make the ledger match the live database", and a table only the live
  database has is `source_only`. That direction is what `generate` turns into
  the next migration.
- `Ledger` is every migration's `ledger.Entry`.
- `HasDrift` is set when any table differs, or when any entry's rule says
  drift (`checksum_drift`, `orphan_applied`, `reverted`, `behind`). A pending
  migration doesn't set it through the ledger, but the tables it would
  create already show as ledger-only differences.

## Snapshots

`TakeSnapshot(ctx, sources)` reads everything the console shows in one pass:
the live ERD, the ledger and its replay, the drift report, captures, events
and each environment. Only the live database is required. Every other section
needs its source, and a section that couldn't be taken is nil and named in
`Missing` with the reason:

```go
snap, err := drift.TakeSnapshot(context.Background(), drift.SnapshotSources{
	Live:     liveDB,
	Shadow:   shadowDB, // nil: Missing["drift"] is "no shadow database configured"
	Registry: chain,
	Envs:     map[string]*sql.DB{"staging": stagingDB},
})
```

`ExampleTakeSnapshot` in `example_test.go` is this call. The distinction
matters: a drift section absent because no shadow database
was configured must never look like a drift check that found nothing. A
snapshot is plain JSON, so a process beside the database can take it and a
process that holds no database credentials can serve the console from it
(`ui.SnapshotHandler`).

## Environments

`BuildEnvironments(ctx, envs, registry)` reads each named database's ledger
and returns an `EnvironmentsReport`: a row per registered migration and a
column per environment saying whether it ran there, plus each environment's
highest applied sequence. An environment it can't reach is reported with its
error, never fatal. It only reads.

## Files

| File | Holds |
|---|---|
| `shadow.go` | the shadow claim, the marker, `LedgerERD`, `AgainstLedger`, `StripBookkeeping` |
| `snapshot.go` | `Snapshot`, `SnapshotSources`, `TakeSnapshot` |
| `environments.go` | `BuildEnvironments` and its report |

`shadow_pg_test.go` and `snapshot_pg_test.go` run against a real Postgres,
including the refusal to wipe an unclaimed database that holds tables; they
skip unless `DBMGR_TEST_URL` is set.
