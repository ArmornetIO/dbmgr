# generate

`generate` writes the next migration for you. Change a development database
by hand, compare it with what the migration chain builds, and `FromDiff`
turns the difference into a migration file: the SQL, a header that registers
it, a `@rollback` line derived from the SQL, and the risk findings to review
before the file is written. `dbmgr generate` is the command on top of it.

## From a diff to a file

The input is an `erd.Diff` whose source is the live database and whose
target is the ledger's replay, which is what `drift.AgainstLedger` returns.
Its `AlterSQL` therefore turns the ledger's schema into the live one, and
that SQL is the new migration's body:

```go
report, err := drift.AgainstLedger(context.Background(), liveDB, shadowDB, chain, "public")
if err != nil {
	log.Fatal(err)
}
f, err := generate.FromDiff(chain, report.Diff, nil, "add_widget_color")
if err != nil {
	log.Fatal(err) // a gap in the sequence numbers, or nothing to generate
}
if f.NeedsReview {
	// show f.SQLFile and f.Warnings to a person before writing
	return
}
if _, err := f.Write("migrations"); err != nil {
	log.Fatal(err)
}
```

This is `ExampleFromDiff` in `example_test.go`.

`FromDiff(registry, diff, selected, name)` does this:

1. Picks the sequence: one past the highest registered. If the registered
   range has holes (`RegistryGaps`), it refuses, since the missing
   migration would later collide with the new one. `FromDiffAt` takes an
   explicit sequence instead and only refuses one already in use.
2. Keeps the tables named in `selected`, or every table that differs when it
   is empty. A selected table with no change is an error rather than an
   empty migration.
3. Orders the statements: new tables first, parents before the tables that
   reference them, then changed tables, then dropped tables last. Each
   table's statements go under a `-- <table>: new table` (or `altered`,
   `dropped table`) comment.
4. Derives the rollback by inverting each statement in reverse order with
   `sqlutil.InvertSQL`. If any statement has no inverse (a dropped column
   can't be un-dropped with its data), the rollback is `not-possible`.
5. Runs the statements through `sqlutil.Analyze`, the same analyzer the
   planner uses.
6. Renders the header with every table the migration touches and
   `schema_major=1` (it doesn't read the chain's current major), then parses
   the file back through `migration.ParseHeader` and
   `migration.ParseRollbackAnnotation`, so a file it returns is a file the
   registry will load.

## Reviewing the result

`File` carries what a person needs to decide:

| Field | Set when |
|---|---|
| `NeedsReview` | the rollback isn't derivable, a finding loses data (`DROP COLUMN`, `DROP TABLE`, `TRUNCATE`, or a blocking finding), or the diff marks a table's change as losing data |
| `AllAdditive` | the opposite: the rollback is derivable and nothing loses data |
| `Warnings` | every analyzer finding, with the statement it came from |
| `Rollback` | the derived `@rollback` SQL, or `not-possible` |

The CLI's `--write` refuses a file with `NeedsReview` unless `--force` is
passed. `File.Write(dir)` never overwrites: a file already at that name means
the registry the migration was planned against is out of date.

## Files

| File | Holds |
|---|---|
| `generate.go` | `FromDiff`, `FromDiffAt`, `File`, `RegistryGaps` |

The tests build diffs by hand and need no database.
