package migration

import (
	"errors"
	"testing"
	"testing/fstest"
)

const widgetsMigration = `-- @migration sequence=1 name=create_widgets schema_major=1 tables=widgets
-- @rollback: DROP TABLE widgets;
CREATE TABLE widgets (id text primary key);`

func widgetsFS() fstest.MapFS {
	return fstest.MapFS{
		"migrations/0001_create_widgets.sql": {Data: []byte(widgetsMigration)},
		"migrations/README.md":               {Data: []byte("not a migration")},
	}
}

func TestFSSource_ParsesLikeRegisterFile(t *testing.T) {
	src := NewFSSource(widgetsFS(), "migrations")
	ms, err := src.Migrations()
	if err != nil {
		t.Fatalf("Migrations: %v", err)
	}
	if len(ms) != 1 {
		t.Fatalf("want 1 migration (non-.sql skipped), got %d", len(ms))
	}
	m := ms[0]

	if m.Sequence != 1 {
		t.Errorf("Sequence = %d, want 1", m.Sequence)
	}
	if m.Name != "create_widgets" {
		t.Errorf("Name = %q, want create_widgets", m.Name)
	}
	if m.Type != TypeSQL {
		t.Errorf("Type = %q, want %q", m.Type, TypeSQL)
	}
	if want := []string{"widgets"}; len(m.Tables) != 1 || m.Tables[0] != want[0] {
		t.Errorf("Tables = %v, want %v", m.Tables, want)
	}
	if m.RollbackSQL != "DROP TABLE widgets;" {
		t.Errorf("RollbackSQL = %q, want %q", m.RollbackSQL, "DROP TABLE widgets;")
	}
	if m.SQL != "CREATE TABLE widgets (id text primary key);" {
		t.Errorf("SQL = %q", m.SQL)
	}
	// Checksum over the full file content, SQL body via extractSQL.
	if m.Checksum != ComputeChecksum([]byte(widgetsMigration)) {
		t.Errorf("Checksum should cover the full file content")
	}
	if string(m.Content) != widgetsMigration {
		t.Errorf("Content should be the raw file bytes")
	}
}

func TestFSSource_WithSequenceOffset(t *testing.T) {
	src := NewFSSource(widgetsFS(), "migrations", WithSequenceOffset(30000))
	ms, err := src.Migrations()
	if err != nil {
		t.Fatalf("Migrations: %v", err)
	}
	if ms[0].Sequence != 30001 {
		t.Errorf("Sequence = %d, want 30001 (1 + offset 30000)", ms[0].Sequence)
	}
}

func TestRegistry_AddSource(t *testing.T) {
	r := &Registry{}
	if err := r.AddSource(NewFSSource(widgetsFS(), "migrations", WithSequenceOffset(30000))); err != nil {
		t.Fatalf("AddSource: %v", err)
	}
	if got := r.All(); len(got) != 1 || got[0].Sequence != 30001 {
		t.Fatalf("registry did not ingest the source: %+v", got)
	}
}

func TestRegistry_AddSource_CollisionIsError(t *testing.T) {
	r := &Registry{}
	r.Register(Migration{Sequence: 1, Name: "host_owned"})

	// Same sequence, no offset → collision. Must return an error, never panic
	// (a runtime source collision is recoverable host config, not a build bug).
	err := r.AddSource(NewFSSource(widgetsFS(), "migrations"))
	if err == nil {
		t.Fatal("want collision error, got nil")
	}
	if !errors.Is(err, err) { // sanity: it is a real error value
		t.Fatal("expected a non-nil error")
	}
	if got := r.All(); len(got) != 1 {
		t.Errorf("registry mutated despite collision: %d entries", len(got))
	}
}

const indexMigration = `-- @migration sequence=2 name=idx_widgets_name schema_major=1 tables=widgets kind=index
-- @rollback: DROP INDEX CONCURRENTLY IF EXISTS idx_widgets_name;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_widgets_name ON widgets (name);`

// A kind=index migration loaded through FSSource must keep its Kind. If it
// normalizes to KindSchema the runner wraps it in a transaction and
// Postgres rejects it with "CREATE INDEX CONCURRENTLY cannot run inside a
// transaction block".
func TestFSSource_CarriesIndexKind(t *testing.T) {
	fsys := fstest.MapFS{
		"migrations/0002_idx_widgets_name.sql": {Data: []byte(indexMigration)},
	}
	ms, err := NewFSSource(fsys, "migrations").Migrations()
	if err != nil {
		t.Fatalf("Migrations: %v", err)
	}
	if len(ms) != 1 {
		t.Fatalf("want 1 migration, got %d", len(ms))
	}
	if ms[0].Kind != KindIndex {
		t.Errorf("Kind = %q, want %q", ms[0].Kind, KindIndex)
	}
}

// A migration with no kind= key is a schema migration.
func TestFSSource_DefaultsToSchemaKind(t *testing.T) {
	ms, err := NewFSSource(widgetsFS(), "migrations").Migrations()
	if err != nil {
		t.Fatalf("Migrations: %v", err)
	}
	if ms[0].Kind != KindSchema {
		t.Errorf("Kind = %q, want %q", ms[0].Kind, KindSchema)
	}
}

// An unrecognised kind= must fail the load rather than silently defaulting.
func TestFSSource_RejectsUnknownKind(t *testing.T) {
	fsys := fstest.MapFS{
		"migrations/0003_bogus.sql": {Data: []byte(
			"-- @migration sequence=3 name=bogus schema_major=1 tables=widgets kind=sideways\nSELECT 1;")},
	}
	if _, err := NewFSSource(fsys, "migrations").Migrations(); err == nil {
		t.Fatal("want error for unknown migration kind, got nil")
	}
}
