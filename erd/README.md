# erd

`erd` is dbmgr's model of a Postgres schema. `Introspect` reads a live
schema into an `ERD`, `Compare` diffs two ERDs and writes the SQL between
them, and captures save an ERD in the database so it can be compared later.
It knows nothing about migrations: `drift` builds the ledger's ERD by
replaying migrations and then hands both sides to this package.

## Reading a schema

`Introspect(ctx, db, schema)` reads one schema from the catalogs into an
`ERD`: every table with its columns in ordinal order (type, nullability,
default, the foreign key a column takes part in), primary keys, unique and
check constraints, indexes, foreign keys and an approximate row count from
Postgres's table statistics (`n_live_tup`). It only reads.

An ERD serializes three ways:

- `json.Marshal`, with fixed lowercase keys (`schema`, `tables`,
  `foreignKeys`, `groups`) that the console and other readers rely on;
- `WriteTypeScript`, a typed TypeScript module for a frontend that draws the
  diagram (`dbmgr erd -out schema.ts`);
- `Table.DDL`, a canonical `CREATE TABLE` plus one `CREATE INDEX` per index
  that no constraint already creates. The same table always renders to the
  same text, so two ERDs can be diffed line by line.

`Grouper` is the host's map of tables to subject areas for the diagram, and
`ApplyGroups` applies it when rendering. Without one every table lands in a
single `other` group. Groups are presentation only: they are never compared
and never stored in a capture.

## Comparing two schemas

`Compare(source, target)` returns a `Diff` with one `ObjectDiff` per table
name found on either side, sorted by name, and a count per class:

| Class | Means |
|---|---|
| `identical` | same columns, keys, indexes and checks |
| `different` | present on both sides, changed |
| `source_only` | only the source has it |
| `target_only` | only the target has it |

Columns match by name, never position, and the row estimate is never
compared. Defaults are normalized first (trailing `::type` casts, extra
parentheses), so the same default written two ways isn't a difference.

Each `ObjectDiff` carries both sides' canonical DDL, the added, removed and
changed columns, and `AlterSQL`: the statements that turn the target into
the source (`CREATE TABLE` for `source_only`, `DROP TABLE` for
`target_only`, `ALTER TABLE …` otherwise). A type change that isn't a known
lossless widening ends in a `/* verify cast */` comment. `AlterSQL` runs through
`sqlutil.Analyze`, and its findings and a `DataLoss` flag come with the
diff, so a dropped column is visible before anyone generates a migration
from it.

The direction is the caller's choice. `drift` passes the live database as
the source and the ledger's replay as the target, so `AlterSQL` is the next
migration.

## Captures

A capture is an ERD saved in the database at a point in time, to compare
with later (`dbmgr capture create`). `CreateCapture` encodes the tables (with
their columns and indexes) and the foreign keys as two Apache Arrow IPC
streams, and writes them in one transaction with a summary row.
`ListCaptures` reads only the summary rows, `LoadCapture` decodes one back
into an `ERD`, and `DeleteCapture` removes it with its payloads.

dbmgr doesn't create the two capture tables: `apply.InitSchema` creates only
the ledger tables, so a database that should hold captures needs this
migration of its own:

```sql
CREATE TABLE IF NOT EXISTS schema_captures (
    id uuid DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
    label text NOT NULL,
    source text NOT NULL CHECK (source IN ('live', 'ledger', 'env')),
    source_detail text,
    schema_name text DEFAULT 'public' NOT NULL,
    schema_version text,
    table_count integer NOT NULL,
    fk_count integer NOT NULL,
    captured_by text,
    captured_at timestamp with time zone DEFAULT now() NOT NULL
);
CREATE TABLE IF NOT EXISTS schema_capture_payloads (
    capture_id uuid NOT NULL REFERENCES schema_captures(id) ON DELETE CASCADE,
    part text NOT NULL CHECK (part IN ('tables', 'foreign_keys')),
    format text DEFAULT 'arrow-ipc-stream' NOT NULL,
    payload bytea NOT NULL,
    PRIMARY KEY (capture_id, part)
);
```

## Files

| File | Holds |
|---|---|
| `introspect.go` | the model types and `Introspect` |
| `diff.go` | `Compare` and the ALTER synthesis |
| `ddl.go` | canonical DDL |
| `capture.go`, `arrow.go` | captures and their Arrow encoding |
| `group.go` | `Grouper` |
| `ts.go` | the TypeScript emitter |
| `telemetry.go` | capture spans and metrics |

The tests run on hand-built ERDs and need no database.
