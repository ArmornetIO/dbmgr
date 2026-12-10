# migration

`migration` is the chain of migrations, before any database is involved. It
parses a migration file's header, loads a directory of files through a
`Source`, and keeps them in a `Registry` sorted by sequence number. Every
other package in dbmgr starts from a `Registry`; this one does no database
I/O at all.

```
sqlutil ◀── migration ◀── ledger ◀── apply ◀── drift ◀── squash
                 ▲
                 └── generate
```

## A migration file

A migration is one `.sql` file whose first lines register it:

```sql
-- @migration sequence=3 name=add_order_status schema_major=1 tables=orders
-- @rollback: ALTER TABLE orders DROP COLUMN IF EXISTS status;
ALTER TABLE orders ADD COLUMN status TEXT NOT NULL DEFAULT 'new';
```

`ParseHeader` reads the `@migration` line. `sequence` is the migration's
place in the chain and must be unique across everything in a registry. `name`
is a slug for people. `schema_major` is recorded in the applied row's ID.
`tables` lists what the file touches, which `Registry.ByTable` and the
planner's `target` filter use; a file without it counts as touching every
table. Two optional fields change how the file runs:

- `kind=index` (`ParseKind`) moves it out of the transaction every other
  migration runs in, so it can build an index `CONCURRENTLY`.
  `ValidateIndex` then accepts only `CREATE INDEX … CONCURRENTLY` and
  `DROP INDEX … CONCURRENTLY` statements, nothing else, because a
  non-transactional migration that fails halfway has no rollback.
- `replaces=1-2,4-57 replaces_hash=<sha256>` (`ParseReplaces`) marks a
  squash baseline: the file stands in for that chain. Both fields or neither;
  a list without its hash could be adopted by any database holding those
  sequence numbers.

`ParseRollbackAnnotation` reads the `@rollback:` line, which is either the
inverse SQL or `not-possible`. The SQL below the header is the body `apply`
runs.

## Checksums and versions

`ComputeChecksum` is the SHA-256 of the whole file, header included, so
editing a comment changes it. Once a migration is applied its checksum is
stored, and the ledger refuses the chain if the file later differs.

Two strings derive from that:

- the applied row's ID, `EncodeID(schemaMajor, sequence, ulid, revision)`:
  `1.0003.01JF…Q.a3f8c1d`. The ULID makes every apply unique and the
  revision is the build that ran it (`ledger.BuildInfo`).
- the schema version shown in plans, `VersionString`: `1.0003.xa3f8c1`, the
  last migration's sequence and the first six characters of its checksum.

`ReplacesHash` is the digest a baseline records over the chain it replaces:
one `sequence:checksum` line per migration, sorted. The ledger recomputes it
from a database's applied rows to decide whether that database may adopt the
baseline without running it.

## Loading a chain

Migrations usually ship inside the binary with `//go:embed`, so the code and
the schema it expects can't be deployed apart. `NewFSSource` reads every
`*.sql` file in a directory of any `fs.FS` and parses it with `Parse`, the
only parser in dbmgr:

```go
//go:embed migrations/*.sql
var files embed.FS

chain := new(migration.Registry)
if err := chain.AddSource(migration.NewFSSource(files, "migrations")); err != nil {
	log.Fatal(err) // a malformed header or a duplicate sequence
}
```

That is `ExampleNewFSSource` in `example_test.go`, minus the embed directive
the test has no files for.

`AddSource` returns an error for a duplicate sequence; `Register`, for
migrations built in code, panics on one instead, since that is a programming
error caught at startup. A module that ships its own tables can hand the host
a `Source` of its own. `WithSequenceOffset(30000)` moves every sequence in it
into a reserved band so a module numbered from 1 can't collide with the
host's migrations. The offset is part of every applied ID, so it can never
change once the source has run against a database.

## Checking a chain

A registry built from embedded files can disagree with the files in the
repository: a file added after the build, two files claiming one sequence, a
header that doesn't parse. `DetectConflicts` diffs a directory against the
registry and returns every problem as a `RegistryConflict`:

| Kind | Means |
|---|---|
| `sequence_collision` | two files claim one sequence |
| `orphan` | a file whose content isn't registered, so it would never run |
| `malformed_header` | a header that doesn't parse |
| `baseline` | a squash baseline that isn't the registry's single, lowest migration, or that replaces itself or a later one |

`ValidateRegistry` turns any conflict into an error. Hosts pass it to
`apply.Planner.WithValidator`, so every apply refuses a chain that has
drifted from its files. dbmgr can't run the check itself because `//go:embed`
can't reach outside the package that declares it, so the files live with the
host.

## Other helpers

- `Registry.All`, `Get`, `ByTable` and `Through(n)` read the chain;
  `Through` copies the migrations at or below `n`, which squash uses to
  replay part of a chain.
- `FormatSequenceList` and `ParseSequenceList` write and read the
  `1-2,4-57` lists in a baseline header. There is one spelling, so a parsed
  list always formats back to the same text.
- `PlanArtifact` and `PlanMigration` are the plan file's schema. `apply`
  produces and checks them; they live here because a plan is a description
  of migrations, not of a database.
- `AppliedRecord` is one `schema_migrations` row as `ledger` reads it.

## Files

| File | Holds |
|---|---|
| `types.go` | `Migration`, `Kind`, `Type`, `AppliedRecord`, the plan types, IDs and versions |
| `registry.go` | `Registry` and the header parsers |
| `source.go` | `Source`, `FSSource`, `Parse` |
| `validate.go` | `DetectConflicts`, `ValidateRegistry`, `ValidateIndex` |

The tests need no database.
