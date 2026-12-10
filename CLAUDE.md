# DBMGR — Database Migration Generation and Reporting

A library and a CLI. Hosts embed it; nothing about any one host belongs here.

- **One behaviour per package, layered.** `sqlutil` ◀ `migration` ◀ `ledger` ◀
  `apply` ◀ `drift` ◀ `squash`; `generate` sits on `migration` and `erd`; `cli`
  and `ui` sit on top. A package never imports one to its right. Nothing goes in
  the module root: a new behaviour is a new package, or joins the one that owns
  it. Exported names don't repeat their package (`ledger.Entry`, not
  `ledger.LedgerEntry`).
- **Every package has a README.md** that says how it works, in order, with the
  rough edges where they apply. A change that alters behaviour updates it, and
  a code sample in it is also an `Example` in that package's `example_test.go`.
- **Config comes in through parameters, never the environment or a package
  global.** Only `cmd/dbmgr` reads env vars. A host's migration set, ERD grouping
  (`erd.Grouper`, applied at render by `ERD.ApplyGroups`) and lock-file writer live
  on the host's side.
- **`cli` is the whole command surface**, shared verbatim by `cmd/dbmgr` and any
  host that embeds it — add a subcommand there, or the two drift. Host-only
  commands attach through `cli.Config.Extra`.
- **Migration header** — `-- @migration sequence=N name=slug schema_major=1 tables=…`
  plus `-- @rollback: <SQL>` (or `not-possible`) is the only registration; a
  malformed one fails `migration.ValidateRegistry`, which the planner runs before
  every apply.
- **`kind=index` is the one transaction exemption** and accepts only
  `CREATE`/`DROP INDEX … CONCURRENTLY` (`migration.ValidateIndex`). Do not widen it.
- **The ledger is forward-only.** A revert is a new forward migration; events are
  append-only.
- **`ledger.Reconcile` is the only comparison of the registry against the
  ledger.** Status, Pending, Drift, the runner and lock validation read its
  verdicts, and every decision about a state is a `ledger.Rule` in `stateRules`.
  Never compare applied rows to registered migrations anywhere else, or the
  squash rules split again.
- **A squash baseline is generated, never hand-written.** `schema squash` folds the
  whole registry into one file with `replaces=<chain> replaces_hash=<sha>`, and
  writes it only after its shadow proof passes. A baseline is the registry's single,
  lowest migration and covers everything below it; a database that ran exactly the
  chain adopts it without running it (`ledger.ErrBaselineBehind` otherwise).
