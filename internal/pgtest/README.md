# internal/pgtest

`pgtest.Open(t)` connects the database-backed tests in `apply`, `drift` and
`squash` to the Postgres named by `DBMGR_TEST_URL`. When the variable is
unset, or the server can't be reached, the test is skipped with the reason,
never passed: a skipped test says so in `go test -v`, where a silent return
would read as green. The connection closes when the test ends.

The tests create and drop schemas and scratch databases, so point it at a
server that holds nothing you need:

```sh
docker run -d --rm -p 5432:5432 -e POSTGRES_PASSWORD=postgres postgres:18-alpine
DBMGR_TEST_URL='postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable' go test ./...
```

`squash` also needs `pg_dump` on the `PATH`, at the server's major version or
newer.
