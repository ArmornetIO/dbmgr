package erd

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"
)

func strPtr(s string) *string { return &s }

// captureFixtureERD builds a three-table ERD exercising composite PKs,
// composite FKs, nullable defaults, and unicode content.
func captureFixtureERD() *ERD {
	e := &ERD{
		Schema: "public",
		Tables: []Table{
			{
				Name:       "organizations",
				ApproxRows: 42,
				PrimaryKey: []string{"id"},
				Columns: []Column{
					{Name: "id", Type: "text", PK: true, Nullable: false},
					{Name: "name", Type: "text", Nullable: false, Default: strPtr("'Ünïcode — 组织 ✓'")},
					{Name: "parent_id", Type: "text", Nullable: true, FK: strPtr("organizations.id")},
				},
				Indexes: []Index{
					{Name: "organizations_pkey", Unique: true, Method: "btree", Columns: "id"},
					{Name: "idx_orgs_parent", Unique: false, Method: "hash", Columns: "parent_id"},
				},
				Checks: []Check{
					{Name: "organizations_name_nonempty", Expression: "length(name) > 0"},
				},
			},
			{
				// Composite PK, no indexes beyond none, nullable default column.
				Name:       "org_domain_allowlist",
				ApproxRows: 0,
				PrimaryKey: []string{"org_id", "domain"},
				Columns: []Column{
					{Name: "org_id", Type: "text", PK: true, FK: strPtr("organizations.id")},
					{Name: "domain", Type: "varchar(255)", PK: true},
					{Name: "note", Type: "text", Nullable: true, Default: nil},
					{Name: "added_at", Type: "timestamptz", Default: strPtr("now()")},
				},
				Indexes: []Index{},
				Checks:  []Check{},
			},
			{
				// Composite FK back to the composite PK above.
				Name:       "vendors",
				ApproxRows: 7,
				PrimaryKey: []string{"id"},
				Columns: []Column{
					{Name: "id", Type: "uuid", PK: true, Default: strPtr("gen_random_uuid()")},
					{Name: "org_id", Type: "text", FK: strPtr("org_domain_allowlist.org_id"), Unique: true},
					{Name: "domain", Type: "varchar(255)", FK: strPtr("org_domain_allowlist.domain"), Nullable: true},
				},
				Indexes: []Index{
					{Name: "idx_vendors_org", Unique: false, Method: "btree", Columns: "org_id, domain"},
				},
				Checks: []Check{},
			},
		},
		ForeignKeys: []ForeignKey{
			{
				ID:          "organizations_parent_id_fkey",
				FromTable:   "organizations",
				FromColumns: []string{"parent_id"},
				ToTable:     "organizations",
				ToColumns:   []string{"id"},
				OnDelete:    "SET NULL",
			},
			{
				ID:          "vendors_org_domain_fkey",
				FromTable:   "vendors",
				FromColumns: []string{"org_id", "domain"},
				ToTable:     "org_domain_allowlist",
				ToColumns:   []string{"org_id", "domain"},
				OnDelete:    "CASCADE",
			},
		},
		Groups: map[string]Group{},
	}
	return e
}

func TestCaptureArrowRoundTrip(t *testing.T) {
	in := captureFixtureERD()

	tablesIPC, fksIPC, err := encodeERDArrow(in)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if len(tablesIPC) == 0 || len(fksIPC) == 0 {
		t.Fatal("encode produced an empty stream")
	}

	out, err := decodeERDArrow(tablesIPC, fksIPC)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	if out.Schema != in.Schema {
		t.Errorf("schema: got %q, want %q", out.Schema, in.Schema)
	}
	if !reflect.DeepEqual(out.Tables, in.Tables) {
		t.Errorf("tables mismatch:\n got: %+v\nwant: %+v", out.Tables, in.Tables)
	}
	if !reflect.DeepEqual(out.ForeignKeys, in.ForeignKeys) {
		t.Errorf("foreign keys mismatch:\n got: %+v\nwant: %+v", out.ForeignKeys, in.ForeignKeys)
	}
	// Groups are rebuilt on decode — must match the derived map, entry for
	// entry (never compared by map identity).
	if !reflect.DeepEqual(out.Groups, in.Groups) {
		t.Errorf("groups mismatch:\n got: %+v\nwant: %+v", out.Groups, in.Groups)
	}

	// Pointer fields must be copies, not aliases into the input.
	if out.Tables[0].Columns[1].Default == in.Tables[0].Columns[1].Default {
		t.Error("decoded Default aliases the input pointer")
	}
	if got := *out.Tables[0].Columns[1].Default; got != "'Ünïcode — 组织 ✓'" {
		t.Errorf("unicode default corrupted: %q", got)
	}
}

// Captures stored before extraction carry the old metadata key and must still
// decode with their schema name.
func TestCaptureArrowLegacySchemaKey(t *testing.T) {
	in := captureFixtureERD()
	in.Schema = "tenant_a"
	tablesIPC, fksIPC, err := encodeERDArrow(in)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	var legacy bytes.Buffer
	if err := captureReadIPC(tablesIPC, func(s *arrow.Schema, rec arrow.RecordBatch) error {
		md := arrow.NewMetadata([]string{legacyCaptureSchemaNameKey}, []string{in.Schema})
		ls := arrow.NewSchema(s.Fields(), &md)
		w := ipc.NewWriter(&legacy, ipc.WithSchema(ls))
		if err := w.Write(array.NewRecordBatch(ls, rec.Columns(), rec.NumRows())); err != nil {
			return err
		}
		return w.Close()
	}); err != nil {
		t.Fatalf("rewrite with legacy key: %v", err)
	}

	out, err := decodeERDArrow(legacy.Bytes(), fksIPC)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Schema != "tenant_a" {
		t.Errorf("schema: got %q, want tenant_a", out.Schema)
	}
}

func TestCaptureArrowDeterministic(t *testing.T) {
	in := captureFixtureERD()
	t1, f1, err := encodeERDArrow(in)
	if err != nil {
		t.Fatalf("encode 1: %v", err)
	}
	t2, f2, err := encodeERDArrow(in)
	if err != nil {
		t.Fatalf("encode 2: %v", err)
	}
	if !bytes.Equal(t1, t2) {
		t.Error("tables stream is not deterministic")
	}
	if !bytes.Equal(f1, f2) {
		t.Error("foreign-keys stream is not deterministic")
	}
}

func TestCaptureArrowEmptyERD(t *testing.T) {
	in := &ERD{Schema: "public", Groups: map[string]Group{}}

	tablesIPC, fksIPC, err := encodeERDArrow(in)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	out, err := decodeERDArrow(tablesIPC, fksIPC)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Schema != "public" {
		t.Errorf("schema: got %q, want public", out.Schema)
	}
	if len(out.Tables) != 0 || len(out.ForeignKeys) != 0 {
		t.Errorf("empty ERD decoded to %d tables, %d fks", len(out.Tables), len(out.ForeignKeys))
	}
	if len(out.Groups) != 0 {
		t.Errorf("empty ERD decoded to %d groups", len(out.Groups))
	}
}

func TestCaptureArrowNilERD(t *testing.T) {
	if _, _, err := encodeERDArrow(nil); err == nil {
		t.Fatal("encode of nil ERD did not error")
	}
}
