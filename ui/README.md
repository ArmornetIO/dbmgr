# ui

`ui` serves the dbmgr console: a single-page app embedded in the binary, and
the read-only JSON API it calls. `dbmgr ui` runs it on `127.0.0.1:8090`. The
console shows the ledger, each migration's state, drift against the replayed
chain, the schema diagram, captures, events and an environment matrix, and
it can diff any two schema sources. Nothing in it changes a database:
applying, reverting and generating stay in the CLI, where the command itself
is the confirmation.

## Serving it

```go
err := ui.Serve("127.0.0.1:8090", ui.Config{
	DBURL:     os.Getenv("DATABASE_URL"),
	ShadowURL: os.Getenv("SHADOW_DATABASE_URL"),
	Registry:  chain,
	Envs:      map[string]string{"staging": os.Getenv("STAGING_DATABASE_URL")},
})
```

`ExampleServe` in `example_test.go` compiles this call.

Every field is optional. A missing one doesn't stop the server: the console
loads, `/api/capabilities` says what is configured, and each view that needs
the missing piece says so. Each API request opens its own connection and
closes it when it is done, so the console holds no pool between requests.
`APIHandler(cfg)` and `SPAHandler()` are the two halves of `Serve` for a host
that mounts them on its own mux.

## The API

| Route | Returns |
|---|---|
| `/api/health` | `{"status":"ok"}` |
| `/api/capabilities` | which sources are configured, the environment names and the schema |
| `/api/erd?schema=…` | the live schema (`erd.ERD`) |
| `/api/captures` | capture summaries, newest first |
| `/api/events` | the event history |
| `/api/status` | every migration's `ledger.Entry` |
| `/api/drift` | `drift.Report`; needs the shadow database |
| `/api/compare?source=…&target=…` | an `erd.Diff` between any two of `live`, `ledger`, `env:<name>` and `capture:<id>`; `live` against `ledger` by default |
| `/api/environments` | `drift.EnvironmentsReport` |

Opening the drift view, or comparing against `ledger`, replays the chain into
the shadow database, which empties and refills it. The comparison routes
strip dbmgr's own bookkeeping tables from both sides first, so they never
show as differences.

## Serving a snapshot

A process that must not hold database credentials can serve the same console
from a `drift.Snapshot` taken somewhere else:

```go
h := ui.SnapshotHandler(func(ctx context.Context) (*drift.Snapshot, error) {
	return latestSnapshot(ctx) // the last snapshot reported from beside the database
}, nil)
```

That is `ExampleSnapshotHandler`.

The routes and response shapes match `APIHandler`, so the bundle can't tell
the difference. `load` runs on every request, which leaves freshness to the
host. A view the snapshot doesn't hold answers with the reason it was
missing, never with an empty result that would read as "no drift".

## Security

The console has no login, which is why `dbmgr ui` listens on loopback.
Anyone who can reach it can read every configured database's schema and
cause the shadow database to be rebuilt. Before binding it anywhere else
with `--addr`, put an authenticating proxy in front of it. `Serve` limits
the request header phase to 10 seconds, so a client that sends headers
slowly can't hold connections open.

## The bundle

The app's source is `examples/dbmgr` in
[Showcase](https://github.com/ArmornetIO/showcase). Its build writes into
`ui/dist`, which `//go:embed all:dist` compiles into the binary. A source
checkout holds only `dist/.gitkeep`; `Serve` still starts and its root page
explains how to build the console in. Release binaries include it.

## Files

| File | Holds |
|---|---|
| `ui.go` | `Serve`, `Config`, `APIHandler`, `SPAHandler` |
| `snapshot.go` | `SnapshotHandler` |
| `dist/` | the built bundle (empty in source checkouts) |
