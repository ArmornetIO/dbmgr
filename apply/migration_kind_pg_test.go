package apply

import (
	"context"
	"database/sql"
	"testing"

	"github.com/ArmornetIO/dbmgr/internal/pgtest"

	"github.com/ArmornetIO/dbmgr/migration"

	_ "github.com/lib/pq"
)

// resetLedger clears any schema_migrations/event rows a previous run of this
// test left behind. The ledger is append-only by design, so without this the
// row-count assertions grow by one on every invocation.
func resetLedger(t *testing.T, db *sql.DB, name string) {
	t.Helper()
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `DELETE FROM schema_migration_events WHERE name = $1`, name); err != nil {
		t.Fatalf("reset events: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE name = $1`, name); err != nil {
		t.Fatalf("reset ledger: %v", err)
	}
}

// A kind=index migration must apply successfully outside a transaction. Run
// against the transactional path this same SQL fails with "CREATE INDEX
// CONCURRENTLY cannot run inside a transaction block", so a pass here is
// meaningful evidence the exemption is actually wired.
func TestApplyIndexMigration_Concurrently(t *testing.T) {
	db := pgtest.Open(t)
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `DROP TABLE IF EXISTS kindtest_t; CREATE TABLE kindtest_t (a INT, b INT)`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if err := InitSchema(ctx, db); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	resetLedger(t, db, "kindtest_index")

	r := NewRunner(db, &migration.Registry{}, defaultAdvisoryLockID, "test", nil)
	m := migration.Migration{
		Sequence: 999001,
		Name:     "kindtest_index",
		Type:     migration.TypeSQL,
		Kind:     migration.KindIndex,
		Checksum: "deadbeef",
		SQL:      "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_kindtest_a ON kindtest_t (a);",
	}
	if err := r.applyOne(ctx, m, nil); err != nil {
		t.Fatalf("applyOne(kind=index): %v", err)
	}

	var valid bool
	err := db.QueryRowContext(ctx, `
		SELECT i.indisvalid FROM pg_class c
		JOIN pg_index i ON i.indexrelid = c.oid
		WHERE c.relname = 'idx_kindtest_a'`).Scan(&valid)
	if err != nil {
		t.Fatalf("index not created: %v", err)
	}
	if !valid {
		t.Error("index created but not valid")
	}

	// Bookkeeping must still land, otherwise the migration would re-run forever.
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE name = 'kindtest_index'`).Scan(&n); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if n != 1 {
		t.Errorf("schema_migrations rows = %d, want 1", n)
	}
}

// The default path must be untouched: ordinary DDL still applies atomically
// inside a transaction.
func TestApplySchemaMigration_StillTransactional(t *testing.T) {
	db := pgtest.Open(t)
	ctx := context.Background()

	if err := InitSchema(ctx, db); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DROP TABLE IF EXISTS kindtest_schema_t`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	resetLedger(t, db, "kindtest_schema")

	r := NewRunner(db, &migration.Registry{}, defaultAdvisoryLockID, "test", nil)
	m := migration.Migration{
		Sequence: 999002,
		Name:     "kindtest_schema",
		Type:     migration.TypeSQL, // Kind left zero — must normalize to schema
		Checksum: "cafebabe",
		SQL:      "CREATE TABLE kindtest_schema_t (id INT);",
	}
	if err := r.applyOne(ctx, m, nil); err != nil {
		t.Fatalf("applyOne(kind=schema): %v", err)
	}

	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('kindtest_schema_t') IS NOT NULL`).Scan(&exists); err != nil {
		t.Fatalf("check table: %v", err)
	}
	if !exists {
		t.Error("schema migration did not create its table")
	}
}

// Control: the SAME SQL routed through the default transactional path must
// fail. Without this, the index test above could pass for reasons unrelated to
// the exemption and nobody would notice the branch had stopped working.
func TestConcurrentlyFailsUnderSchemaKind(t *testing.T) {
	db := pgtest.Open(t)
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `DROP TABLE IF EXISTS kindtest_ctl; CREATE TABLE kindtest_ctl (a INT)`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if err := InitSchema(ctx, db); err != nil {
		t.Fatalf("init schema: %v", err)
	}

	r := NewRunner(db, &migration.Registry{}, defaultAdvisoryLockID, "test", nil)
	m := migration.Migration{
		Sequence: 999004,
		Name:     "kindtest_ctl",
		Type:     migration.TypeSQL,
		Kind:     migration.KindSchema, // deliberately wrong for this SQL
		Checksum: "b00m",
		SQL:      "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_kindtest_ctl ON kindtest_ctl (a);",
	}
	err := r.applyOne(ctx, m, nil)
	if err == nil {
		t.Fatal("CONCURRENTLY unexpectedly succeeded inside a transaction — the kind=index exemption is not load-bearing")
	}
	t.Logf("expected failure under kind=schema: %v", err)
}

// A failed concurrent build leaves an INVALID index that CREATE INDEX
// CONCURRENTLY IF NOT EXISTS would treat as already present — so without
// dropIfInvalid, a retry "succeeds" while leaving a dead index behind.
func TestApplyIndexMigration_ClearsInvalidIndex(t *testing.T) {
	db := pgtest.Open(t)
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `DROP TABLE IF EXISTS kindtest_inv; CREATE TABLE kindtest_inv (a INT)`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if err := InitSchema(ctx, db); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	// Manufacture an INVALID index the way an interrupted build leaves one.
	if _, err := db.ExecContext(ctx, `
		CREATE INDEX idx_kindtest_inv ON kindtest_inv (a);
		UPDATE pg_index SET indisvalid = false
		WHERE indexrelid = 'idx_kindtest_inv'::regclass`); err != nil {
		t.Skipf("cannot manufacture invalid index (needs superuser): %v", err)
	}
	resetLedger(t, db, "kindtest_inv")

	r := NewRunner(db, &migration.Registry{}, defaultAdvisoryLockID, "test", nil)
	m := migration.Migration{
		Sequence: 999003,
		Name:     "kindtest_inv",
		Type:     migration.TypeSQL,
		Kind:     migration.KindIndex,
		Checksum: "f00d",
		SQL:      "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_kindtest_inv ON kindtest_inv (a);",
	}
	if err := r.applyOne(ctx, m, nil); err != nil {
		t.Fatalf("applyOne: %v", err)
	}

	var valid bool
	if err := db.QueryRowContext(ctx, `
		SELECT i.indisvalid FROM pg_class c
		JOIN pg_index i ON i.indexrelid = c.oid
		WHERE c.relname = 'idx_kindtest_inv'`).Scan(&valid); err != nil {
		t.Fatalf("index missing after retry: %v", err)
	}
	if !valid {
		t.Error("retry left the index INVALID — dropIfInvalid did not clear it")
	}
}
