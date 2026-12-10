package erd

import (
	"strings"
	"testing"
)

func erdTestStr(s string) *string { return &s }

// erdFixtureWidgets is the golden-test table: PK, FK, default, check, and one
// standalone index plus a constraint-backed one that must be skipped.
func erdFixtureWidgets() Table {
	return Table{
		Name: "widgets",
		Columns: []Column{
			{Name: "id", Type: "uuid", PK: true, Default: erdTestStr("gen_random_uuid()")},
			{Name: "org_id", Type: "text", FK: erdTestStr("organizations.id")},
			{Name: "name", Type: "varchar(120)"},
			{Name: "note", Type: "text", Nullable: true},
		},
		PrimaryKey: []string{"id"},
		Indexes: []Index{
			{Name: "idx_widgets_org_id", Method: "btree", Columns: "org_id"},
			{Name: "widgets_pkey", Unique: true, Method: "btree", Columns: "id"},
		},
		Checks:     []Check{{Name: "widgets_name_check", Expression: "length(name) > 0"}},
		ApproxRows: 42,
	}
}

func TestDDLGolden(t *testing.T) {
	tbl := erdFixtureWidgets()
	want := `CREATE TABLE widgets (
  id      uuid NOT NULL DEFAULT gen_random_uuid(),
  org_id  text NOT NULL REFERENCES organizations (id),
  name    varchar(120) NOT NULL,
  note    text,
  PRIMARY KEY (id),
  CONSTRAINT widgets_name_check CHECK (length(name) > 0)
);
CREATE INDEX idx_widgets_org_id ON widgets USING btree (org_id);`
	if got := tbl.DDL(); got != want {
		t.Errorf("DDL mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func TestDDLDeterministic(t *testing.T) {
	tbl := erdFixtureWidgets()
	if tbl.DDL() != tbl.DDL() {
		t.Fatal("DDL is not deterministic for the same table")
	}
}

func TestDDLLinesRoundTrip(t *testing.T) {
	tbl := erdFixtureWidgets()
	if got := strings.Join(tbl.DDLLines(), "\n"); got != tbl.DDL() {
		t.Errorf("join(DDLLines) != DDL:\n%s", got)
	}
}

func TestDDLUniqueColumn(t *testing.T) {
	tbl := Table{
		Name: "tokens",
		Columns: []Column{
			{Name: "id", Type: "uuid", PK: true},
			{Name: "hash", Type: "text", Unique: true},
		},
		PrimaryKey: []string{"id"},
		Indexes:    []Index{{Name: "tokens_hash_key", Unique: true, Method: "btree", Columns: "hash"}},
	}
	ddl := tbl.DDL()
	if !strings.Contains(ddl, "  UNIQUE (hash)") {
		t.Errorf("expected table-level UNIQUE clause, got:\n%s", ddl)
	}
	if strings.Contains(ddl, "CREATE UNIQUE INDEX tokens_hash_key") {
		t.Errorf("constraint-backed index must not be emitted:\n%s", ddl)
	}
}
