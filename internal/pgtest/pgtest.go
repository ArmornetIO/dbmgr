// Package pgtest opens the Postgres the database-backed tests run against.
package pgtest

import (
	"context"
	"database/sql"
	"os"
	"testing"

	_ "github.com/lib/pq"
)

// Open connects to a throwaway Postgres. Skips when one is not available, in
// the same spirit as an integration test: these assertions need a real
// server because the whole point is behavior Postgres enforces (CONCURRENTLY
// outside a transaction), which no in-memory fake reproduces.
func Open(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("DBMGR_TEST_URL")
	if dsn == "" {
		t.Skip("DBMGR_TEST_URL not set — skipping Postgres-backed dbmgr tests")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Skipf("postgres not reachable at %s: %v", dsn, err)
	}
	if err := db.PingContext(context.Background()); err != nil {
		t.Skipf("postgres not reachable at %s: %v", dsn, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}
