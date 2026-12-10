package drift

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/ArmornetIO/dbmgr/internal/pgtest"

	"github.com/ArmornetIO/dbmgr/migration"
	"github.com/lib/pq"
)

// scratchDB creates a database of its own, so the wipe under test can only ever
// reach something this test made.
func scratchDB(t *testing.T, admin *sql.DB) *sql.DB {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("dbmgr_claim_%d", time.Now().UnixNano())
	if _, err := admin.ExecContext(ctx, `CREATE DATABASE `+pq.QuoteIdentifier(name)); err != nil {
		t.Skipf("cannot create a scratch database: %v", err)
	}
	t.Cleanup(func() {
		admin.ExecContext(ctx, `DROP DATABASE IF EXISTS `+pq.QuoteIdentifier(name)+` WITH (FORCE)`)
	})
	u, err := url.Parse(os.Getenv("DBMGR_TEST_URL"))
	if err != nil {
		t.Fatalf("parse DBMGR_TEST_URL: %v", err)
	}
	u.Path = "/" + name
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestWipeRefusesAnUnclaimedDatabaseThatHoldsTables(t *testing.T) {
	db := scratchDB(t, pgtest.Open(t))
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE customers (id int)`); err != nil {
		t.Fatal(err)
	}

	_, err := LedgerERD(ctx, db, &migration.Registry{}, "public")
	if !errors.Is(err, ErrNotShadow) {
		t.Fatalf("LedgerERD on a database with data: err = %v, want ErrNotShadow", err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM customers`).Scan(&n); err != nil {
		t.Fatalf("the table is gone — the wipe ran: %v", err)
	}
}

func TestAnEmptyDatabaseIsClaimedAndThenWipeable(t *testing.T) {
	db := scratchDB(t, pgtest.Open(t))
	ctx := context.Background()

	if err := claimShadow(ctx, db); err != nil {
		t.Fatalf("claim an empty database: %v", err)
	}
	// Once claimed it stays wipeable with tables in it — which is the state
	// every shadow is in after its first replay.
	if _, err := db.ExecContext(ctx, `CREATE TABLE replayed (id int)`); err != nil {
		t.Fatal(err)
	}
	if err := claimShadow(ctx, db); err != nil {
		t.Fatalf("a claimed database with tables was refused: %v", err)
	}
}
