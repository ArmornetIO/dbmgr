# sqlutil

`sqlutil` is the SQL text handling the rest of dbmgr shares: splitting a
migration into statements, the risk analyzer behind `schema plan` and
`generate`, and the rules that invert a statement for a rollback. It is the
bottom of the package tree and imports nothing else from dbmgr.

Everything here works on text with string matching and a few regular
expressions. It does not parse SQL. That is enough for findings and rollback
suggestions, which a person reviews before anything runs, and it is why
nothing that decides whether a migration is applied depends on this package.

## Splitting statements

`SplitStatements` splits on every `;` and drops empty pieces. A semicolon
inside a string literal or a `$$`-quoted function body splits there too, so a
migration that defines a function is analyzed and inverted as fragments. The
runner doesn't split ordinary migrations: it sends the whole body in one
transaction. It splits only `kind=index` files, which hold nothing but index
DDL.

## The analyzer

`Analyze(sequence, sql)` checks each statement for ten patterns and returns
a `Finding` per match:

| Finding | Flags |
|---|---|
| `bare_mutation` | `UPDATE` or `DELETE` with no `WHERE` |
| `multi_table_mutation` | one statement naming several tables with no foreign key between them |
| `drop_column` | `DROP COLUMN` |
| `drop_table` | `DROP TABLE` |
| `truncate` | `TRUNCATE` |
| `alter_column_type` | `ALTER COLUMN … TYPE`, which can rewrite a large table |
| `not_null_no_default` | `SET NOT NULL` with no default, which fails if any row is null |
| `missing_concurrently` | `CREATE INDEX` without `CONCURRENTLY`; the finding's `Suggestion` is the same statement with it added |
| `rename` | `RENAME COLUMN` or `RENAME TO`, which breaks a running build that uses the old name |
| `add_constraint` | `ADD CONSTRAINT`, which scans the table |

`Blocking(type)` is true for `bare_mutation` and `multi_table_mutation`. The
planner puts those findings in a plan's `Errors` and the rest in `Warnings`.
`Finding.LosesData` adds `drop_column`, `drop_table` and `truncate`;
`generate` uses it to decide that a migration needs review.

```go
for _, f := range sqlutil.Analyze(7, "CREATE INDEX orders_status ON orders (status);") {
	fmt.Println(f.Type, "→", f.Suggestion)
}
// missing_concurrently → CREATE INDEX CONCURRENTLY orders_status ON orders (status)
```

## Inverting statements

`InvertSQL` returns an inverse for each statement of a migration body, in the
order the statements were given:

| Forward | Inverse |
|---|---|
| `CREATE TABLE t …` | `DROP TABLE IF EXISTS t;` |
| `ALTER TABLE t ADD COLUMN c …` | `ALTER TABLE t DROP COLUMN IF EXISTS c;` |
| `CREATE [UNIQUE] INDEX i …` | `DROP INDEX IF EXISTS i;` |
| `ALTER TABLE t ADD CONSTRAINT k …` | `ALTER TABLE t DROP CONSTRAINT IF EXISTS k;` |
| anything else | `-- TODO: manual rollback for: <statement>` |

An unrecognised statement becomes a `TODO` comment rather than disappearing,
because a rollback that silently does nothing is worse than none. The order
is left to the caller: `generate` inverts the statements last to first and
treats any `TODO` as "no rollback". `ExampleAnalyze` and `ExampleInvertSQL`
in `example_test.go` show the exact output.

## Other helpers

`ExtractTableName`, `ExtractIndexName`, `ExtractMentionedTables` and
`HasFKRelationship` pull names out of a statement for the rules above.
`TruncateStmt` shortens a statement to 80 characters for an error message,
and `NullableString` turns `""` into SQL `NULL` for an insert.

## Files

| File | Holds |
|---|---|
| `analyze.go` | `Analyze`, `Finding`, `Blocking` |
| `sqlutil.go` | splitting, name extraction, the inversion rules |
