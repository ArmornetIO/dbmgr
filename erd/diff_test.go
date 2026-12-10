package erd

import (
	"reflect"
	"strings"
	"testing"
)

// erdDiffFixture builds a two-table ERD (customers, orders) with an FK.
// mutate, when non-nil, edits the ERD before it is returned.
func erdDiffFixture(mutate func(*ERD)) *ERD {
	e := &ERD{
		Schema: "public",
		Tables: []Table{
			{
				Name: "customers",
				Columns: []Column{
					{Name: "id", Type: "uuid", PK: true, Default: erdTestStr("gen_random_uuid()")},
					{Name: "email", Type: "text", Unique: true},
					{Name: "note", Type: "text", Nullable: true},
				},
				PrimaryKey: []string{"id"},
				Indexes:    []Index{{Name: "idx_customers_email", Method: "btree", Columns: "email"}},
				Checks:     []Check{{Name: "customers_email_check", Expression: "email <> ''"}},
			},
			{
				Name: "orders",
				Columns: []Column{
					{Name: "id", Type: "uuid", PK: true},
					{Name: "customer_id", Type: "uuid", FK: erdTestStr("customers.id")},
					{Name: "amount", Type: "integer"},
				},
				PrimaryKey: []string{"id"},
			},
		},
		ForeignKeys: []ForeignKey{{
			ID: "orders_customer_id_fkey", FromTable: "orders", FromColumns: []string{"customer_id"},
			ToTable: "customers", ToColumns: []string{"id"}, OnDelete: "CASCADE",
		}},
	}
	if mutate != nil {
		mutate(e)
	}
	return e
}

func erdDiffObject(t *testing.T, d *Diff, name string) ObjectDiff {
	t.Helper()
	for _, o := range d.Objects {
		if o.Name == name {
			return o
		}
	}
	t.Fatalf("no ObjectDiff for table %q", name)
	return ObjectDiff{}
}

func erdHasStatement(alter []string, substr string) bool {
	for _, s := range alter {
		if strings.Contains(s, substr) {
			return true
		}
	}
	return false
}

func TestDiffIdenticalSchemas(t *testing.T) {
	source := erdDiffFixture(nil)
	// ApproxRows and Group are presentation/volatile fields — never compared.
	target := erdDiffFixture(func(e *ERD) {
		e.Tables[0].ApproxRows = 9999
		e.Tables[0].Group = "somewhere-else"
	})
	d := Compare(source, target)
	if d.Summary[ChangeIdentical] != 2 || len(d.Objects) != 2 {
		t.Fatalf("expected 2 identical objects, got summary %v", d.Summary)
	}
	for _, o := range d.Objects {
		if o.Class != ChangeIdentical || len(o.AlterSQL) != 0 || o.DataLoss {
			t.Errorf("table %s: expected clean identical diff, got %+v", o.Name, o)
		}
	}
}

func TestDiffAddedTable(t *testing.T) {
	source := erdDiffFixture(func(e *ERD) {
		e.Tables = append(e.Tables, Table{
			Name:       "refunds",
			Columns:    []Column{{Name: "id", Type: "uuid", PK: true}},
			PrimaryKey: []string{"id"},
		})
	})
	target := erdDiffFixture(nil)
	d := Compare(source, target)
	o := erdDiffObject(t, d, "refunds")
	if o.Class != ChangeSourceOnly {
		t.Fatalf("expected source_only, got %s", o.Class)
	}
	if o.TargetDDL != "" || o.SourceDDL == "" {
		t.Errorf("source_only DDL sides wrong: source=%q target=%q", o.SourceDDL, o.TargetDDL)
	}
	if len(o.AlterSQL) == 0 || !strings.HasPrefix(o.AlterSQL[0], "CREATE TABLE refunds") {
		t.Errorf("expected CREATE TABLE reconciliation, got %v", o.AlterSQL)
	}
	if o.DataLoss {
		t.Error("creating a table must not flag data loss")
	}
}

func TestDiffDroppedTable(t *testing.T) {
	source := erdDiffFixture(nil)
	target := erdDiffFixture(func(e *ERD) {
		e.Tables = append(e.Tables, Table{
			Name:    "legacy_stuff",
			Columns: []Column{{Name: "id", Type: "uuid", PK: true}},
		})
	})
	d := Compare(source, target)
	o := erdDiffObject(t, d, "legacy_stuff")
	if o.Class != ChangeTargetOnly {
		t.Fatalf("expected target_only, got %s", o.Class)
	}
	if o.SourceDDL != "" || o.TargetDDL == "" {
		t.Errorf("target_only DDL sides wrong: source=%q target=%q", o.SourceDDL, o.TargetDDL)
	}
	if !reflect.DeepEqual(o.AlterSQL, []string{"DROP TABLE legacy_stuff;"}) {
		t.Errorf("expected DROP TABLE, got %v", o.AlterSQL)
	}
	if !o.DataLoss {
		t.Error("DROP TABLE must flag data loss")
	}
	if len(o.Warnings) == 0 {
		t.Error("DROP TABLE must carry an analyzeSQL warning")
	}
}

func TestDiffColumnChanges(t *testing.T) {
	source := erdDiffFixture(func(e *ERD) {
		orders := &e.Tables[1]
		orders.Columns = append(orders.Columns, Column{
			Name: "currency", Type: "varchar(3)", Default: erdTestStr("'USD'"),
		})
		orders.Columns[2].Type = "numeric" // amount: integer → numeric (non-trivial)
	})
	target := erdDiffFixture(func(e *ERD) {
		orders := &e.Tables[1]
		orders.Columns = append(orders.Columns, Column{Name: "legacy_flag", Type: "boolean"})
		orders.Columns[2].Nullable = true // amount nullable in target, NOT NULL in source
	})
	d := Compare(source, target)
	o := erdDiffObject(t, d, "orders")
	if o.Class != ChangeDifferent {
		t.Fatalf("expected different, got %s", o.Class)
	}
	if !reflect.DeepEqual(o.ColumnsAdded, []string{"currency"}) {
		t.Errorf("ColumnsAdded = %v", o.ColumnsAdded)
	}
	if !reflect.DeepEqual(o.ColumnsRemoved, []string{"legacy_flag"}) {
		t.Errorf("ColumnsRemoved = %v", o.ColumnsRemoved)
	}
	if !reflect.DeepEqual(o.ColumnsChanged, []string{"amount"}) {
		t.Errorf("ColumnsChanged = %v", o.ColumnsChanged)
	}
	for _, want := range []string{
		"ALTER TABLE orders DROP COLUMN legacy_flag;",
		"ALTER TABLE orders ADD COLUMN currency varchar(3) NOT NULL DEFAULT 'USD';",
		"ALTER TABLE orders ALTER COLUMN amount TYPE numeric /* verify cast */;",
		"ALTER TABLE orders ALTER COLUMN amount SET NOT NULL;",
	} {
		if !erdHasStatement(o.AlterSQL, want) {
			t.Errorf("missing statement %q in %v", want, o.AlterSQL)
		}
	}
	if !o.DataLoss {
		t.Error("DROP COLUMN path must flag data loss")
	}
}

func TestDiffTrivialTypeChangeNoCastComment(t *testing.T) {
	source := erdDiffFixture(func(e *ERD) {
		e.Tables[1].Columns[2].Type = "bigint" // integer → bigint is lossless
	})
	target := erdDiffFixture(nil)
	d := Compare(source, target)
	o := erdDiffObject(t, d, "orders")
	if !erdHasStatement(o.AlterSQL, "ALTER TABLE orders ALTER COLUMN amount TYPE bigint;") {
		t.Errorf("expected plain TYPE change, got %v", o.AlterSQL)
	}
	if erdHasStatement(o.AlterSQL, "verify cast") {
		t.Errorf("trivial widening must not carry cast comment: %v", o.AlterSQL)
	}
}

func TestDiffDefaultChange(t *testing.T) {
	source := erdDiffFixture(func(e *ERD) {
		e.Tables[0].Columns[2].Default = erdTestStr("'n/a'")
	})
	target := erdDiffFixture(nil)
	d := Compare(source, target)
	o := erdDiffObject(t, d, "customers")
	if o.Class != ChangeDifferent {
		t.Fatalf("expected different, got %s", o.Class)
	}
	if !erdHasStatement(o.AlterSQL, "ALTER TABLE customers ALTER COLUMN note SET DEFAULT 'n/a';") {
		t.Errorf("expected SET DEFAULT, got %v", o.AlterSQL)
	}
	// Reverse direction drops the default.
	d = Compare(target, source)
	o = erdDiffObject(t, d, "customers")
	if !erdHasStatement(o.AlterSQL, "ALTER TABLE customers ALTER COLUMN note DROP DEFAULT;") {
		t.Errorf("expected DROP DEFAULT, got %v", o.AlterSQL)
	}
}

func TestDiffIndexAddDrop(t *testing.T) {
	source := erdDiffFixture(func(e *ERD) {
		e.Tables[1].Indexes = []Index{{Name: "idx_orders_customer_id", Method: "btree", Columns: "customer_id"}}
	})
	target := erdDiffFixture(func(e *ERD) {
		e.Tables[1].Indexes = []Index{{Name: "idx_orders_amount", Method: "btree", Columns: "amount"}}
	})
	d := Compare(source, target)
	o := erdDiffObject(t, d, "orders")
	if o.Class != ChangeDifferent {
		t.Fatalf("expected different, got %s", o.Class)
	}
	if !erdHasStatement(o.AlterSQL, "DROP INDEX idx_orders_amount;") {
		t.Errorf("expected index drop, got %v", o.AlterSQL)
	}
	if !erdHasStatement(o.AlterSQL, "CREATE INDEX idx_orders_customer_id ON orders USING btree (customer_id);") {
		t.Errorf("expected index create, got %v", o.AlterSQL)
	}
	if o.DataLoss {
		t.Error("index churn must not flag data loss")
	}
}

func TestDiffCheckAdded(t *testing.T) {
	source := erdDiffFixture(func(e *ERD) {
		e.Tables[1].Checks = []Check{{Name: "orders_amount_check", Expression: "amount >= 0"}}
	})
	target := erdDiffFixture(nil)
	d := Compare(source, target)
	o := erdDiffObject(t, d, "orders")
	if !erdHasStatement(o.AlterSQL, "ALTER TABLE orders ADD CONSTRAINT orders_amount_check CHECK (amount >= 0);") {
		t.Errorf("expected check add, got %v", o.AlterSQL)
	}
	if len(o.Warnings) == 0 {
		t.Error("ADD CONSTRAINT should surface the full-table-scan warning")
	}
}

func TestDiffFKChange(t *testing.T) {
	source := erdDiffFixture(nil) // ON DELETE CASCADE
	target := erdDiffFixture(func(e *ERD) {
		e.ForeignKeys[0].OnDelete = "NO ACTION"
	})
	d := Compare(source, target)
	o := erdDiffObject(t, d, "orders")
	if o.Class != ChangeDifferent {
		t.Fatalf("expected different, got %s", o.Class)
	}
	if !erdHasStatement(o.AlterSQL, "DROP CONSTRAINT orders_customer_id_fkey;") {
		t.Errorf("expected FK drop, got %v", o.AlterSQL)
	}
	if !erdHasStatement(o.AlterSQL, "ADD CONSTRAINT orders_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES customers (id) ON DELETE CASCADE;") {
		t.Errorf("expected FK re-add with ON DELETE CASCADE, got %v", o.AlterSQL)
	}
}

func TestDiffDeterminism(t *testing.T) {
	source := erdDiffFixture(func(e *ERD) {
		e.Tables[1].Columns = append(e.Tables[1].Columns, Column{Name: "zz", Type: "text", Nullable: true})
		e.Tables = append(e.Tables, Table{Name: "aaa_new", Columns: []Column{{Name: "id", Type: "uuid", PK: true}}})
	})
	target := erdDiffFixture(func(e *ERD) {
		e.Tables[0].Checks = nil
	})
	a := Compare(source, target)
	b := Compare(source, target)
	if !reflect.DeepEqual(a, b) {
		t.Fatal("Compare is not deterministic for identical inputs")
	}
	for i := 1; i < len(a.Objects); i++ {
		if a.Objects[i-1].Name >= a.Objects[i].Name {
			t.Fatalf("Objects not sorted by name: %s >= %s", a.Objects[i-1].Name, a.Objects[i].Name)
		}
	}
}
