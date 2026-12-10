# squash

`squash` folds a long migration chain into one baseline file and proves, with
two real replays, that the baseline builds the same database the chain did.
It writes nothing: `Squash` returns the file and a `Proof`, and the caller
writes the file and deletes the files it replaces only if `Proof.OK()`.
`dbmgr schema squash` is that caller.

## What Squash does

`Squash(ctx, shadow, registry, opts)`:

1. Refuses an empty registry, or one that holds only a baseline already.
2. Checks that `pg_dump` is installed at the shadow server's major version or
   newer. It is only needed here, never when migrations run.
3. With `opts.LiveDB` set, runs `drift.AgainstLedger` and refuses if the live
   database has drifted from its ledger, so the squash can't bake in a schema
   the live database doesn't actually have.
4. Replays the whole chain into the shadow database (`drift.LedgerERD`).
5. Dumps the shadow with `pg_dump --inserts --on-conflict-do-nothing`,
   without dbmgr's own tables, ownership or grants. The dump keeps
   `pg_dump`'s section order (tables, then rows, then keys, indexes and
   constraints), which matters: a seed row written before a later migration
   added a `NOT VALID` check would fail that check if inserted after it.
6. Renders the baseline file. It takes the next unused sequence number, so
   no number ever names two files, and its header lists the chain it
   replaces with `migration.ReplacesHash` over their checksums.
7. Parses the rendered file with `migration.Parse`, the same parser the next
   process will load it with, and calls `Prove`.

```go
res, err := squash.Squash(context.Background(), shadowDB, chain, squash.Options{
	ShadowURL: shadowURL, // pg_dump needs a URL; an *sql.DB doesn't expose one
	LiveDB:    liveDB,    // optional: refuse when live has drifted
})
if err != nil {
	log.Fatal(err)
}
if !res.Proof.OK() {
	log.Fatalf("baseline differs from the chain:\n%s", strings.Join(res.Proof.Differences(), "\n"))
}
// write res.File as NNNN_baseline.sql; delete the files in res.Replaced
```

This is `ExampleSquash` in `example_test.go`.

## The proof

`Prove(ctx, shadow, shadowURL, before, after, schema)` replays `before` into
the shadow database, records what it built, then does the same for `after`.
The shadow marker means replaying a chain the shadow already holds costs
nothing. It compares four things:

| Compared | How |
|---|---|
| Schema | `erd.Compare` of the two introspected ERDs: tables, columns, keys, indexes, checks |
| Rows | for every table, the row count and an MD5 over its rows in sorted order |
| Sequences | each sequence's position, hashed with the rows as `sequence <name>` |
| DDL text | the two schema-only `pg_dump`s, line by line; `SchemaTextLine` is the first that differs |

`Proof.OK()` is true only when all four match, and `Differences()` lists every
mismatch on its own line. The row hash catches what a schema comparison
can't, such as seed data a migration inserted and a later one updated.

## How the baseline is used

The new file is `migration.KindSchema` with `replaces=` and `replaces_hash=`
in its header, and `migration.ValidateRegistry` insists it is the registry's
lowest migration once the replaced files are deleted. On the next apply,
`ledger.Reconcile` decides what each database does with it:

- one that applied exactly the replaced chain adopts it: the runner records
  it with an `adopted` event and runs nothing;
- a fresh database runs it;
- one partway through the chain is refused as `behind`, with the sequence it
  is missing.

So the squash is safe to commit once every environment has applied the head
of the chain it replaces.

## Files

| File | Holds |
|---|---|
| `squash.go` | `Squash`, `Prove`, the baseline renderer, `pg_dump` handling, row hashing |

`squash_test.go` checks the `pg_dump` output filter against recorded dumps in
`testdata/`. `squash_pg_test.go` squashes real chains into a real Postgres and
needs `pg_dump`; it skips unless `DBMGR_TEST_URL` is set.
