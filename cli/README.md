# cli

`cli` is every dbmgr command: argument parsing, the calls into the library
packages, the printed output and the exit codes. The standalone `dbmgr`
binary is a thin `main` around `Run`, and a service that embeds dbmgr mounts
the same `Run` under a subcommand of its own binary. Defining the commands
once is what keeps the two from drifting apart.

## Mounting it

`Run(cfg, args)` takes the arguments after the command name and returns an
exit code. It never calls `os.Exit`, so a host can route to it and carry on:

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

`myapp db schema apply` now behaves exactly as `dbmgr schema apply` does, and
`myapp db seed` runs the host's own command. `Extra` commands are listed under
their own heading in `help`. The snippet is `ExampleRun` in
`example_test.go`, so it compiles against the current API. A real host also
sets `Validate`, usually to `migration.ValidateRegistry` over the same
directory, so an apply refuses files that disagree with the registry.

## Config

`cli` reads no flags or environment variables for its connections; the host
decides where those come from and passes them in. Only `Registry` and
`OpenDB` are required.

| Field | What it does |
|---|---|
| `Name` | the command name shown in usage, e.g. `myapp db` |
| `Registry` | the migration chain |
| `OpenDB` | opens the live database; called by every command that needs it |
| `OpenShadowDB`, `ShadowURL` | the throwaway database for `diff`, `drift`, `generate` and `squash`; the URL is needed by `pg_dump` |
| `MigrationsDir` | where `generate --write` and `schema squash` write files; an embedded registry can't say where its files live |
| `Validate` | checks the files on disk against the registry before planning. Optional, but without it a drifted chain plans silently |
| `LockWriter` | receives the lock file after an apply; nil writes none |
| `Build`, `AppliedBy`, `AdvisoryLockID` | recorded on each applied migration, and the lock that serializes applies |
| `Schema` | the schema to introspect, `public` by default |
| `Grouper` | groups the tables in `erd` and `capture show` output |
| `HealthInterval` | how often `health` polls when it runs as a sidecar, 30s by default |
| `Extra` | the host's own subcommands |
| `Help` | appended to the usage text: where the host's binary gets its database and migrations from |
| `Out`, `Err` | stdout and stderr, replaceable in tests |

## Commands

| Command | Does | Package |
|---|---|---|
| `init` | create `schema_migrations` and `schema_migration_events` | `apply` |
| `schema plan [-out FILE]` | write the plan and its findings | `apply` |
| `schema apply [PLANFILE]` | apply pending migrations, or exactly a saved plan | `apply` |
| `schema validate` | check the lock file against the registry | `apply` |
| `schema status` | every migration's state | `ledger` |
| `schema drift [--watch]` | ledger problems; `--watch` keeps polling as a sidecar | `apply` |
| `schema mark-reverted SEQ` | record a revert done by hand | `ledger` |
| `schema squash [--dry-run]` | fold the chain into a proven baseline | `squash` |
| `state list`, `state show ID` | the applied rows | `apply` |
| `state pull [-out FILE]` | write the lock file from the live database | `ledger` |
| `diff [-format text\|json]` | live schema against the replayed chain | `drift`, `erd` |
| `drift` | the same, as an exit code | `drift` |
| `erd [-out FILE]` | the live schema as TypeScript or JSON | `erd` |
| `capture create\|list\|show\|rm` | save and compare schema snapshots | `erd` |
| `generate --name NAME [--write [--force]]` | write the next migration from the diff | `generate` |
| `health [--once]` | readiness; polls without `--once` | `apply` |
| `gate` | fail while migrations are pending | `apply` |
| `events [-limit N]` | the event history | `ledger` |

## Exit codes

| Code | Means |
|---|---|
| `0` | success |
| `1` | the command failed; the error is on stderr |
| `2` | `drift` or `schema drift` found differences, or `Run` was called without a registry |

CI can gate on `dbmgr drift` because "differences found" has its own code,
separate from a command that failed.

## Files

| File | Holds |
|---|---|
| `cli.go` | `Run`, `Config`, `Command`, dispatch and usage |
| `schema.go` | `init`, the `schema` commands, `health`, `gate`, `events` |
| `state.go` | the `state` commands |
| `erd.go` | `diff`, `drift`, `erd`, `generate` |
| `capture.go` | `capture` |
| `squash.go` | `schema squash` |
| `flags.go` | the small flag parser the commands share |

`cli_test.go` runs commands against an in-memory registry; commands that need
a database are covered in their own packages.
