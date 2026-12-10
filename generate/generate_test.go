package generate

import (
	"os"
	"strings"
	"testing"

	"github.com/ArmornetIO/dbmgr/drift"
	"github.com/ArmornetIO/dbmgr/erd"
	"github.com/ArmornetIO/dbmgr/migration"
)

// genTable builds an erd.Table for diff/generate fixtures.
func genTable(name string, cols ...erd.Column) erd.Table {
	return erd.Table{
		Name:       name,
		Columns:    cols,
		PrimaryKey: []string{},
		Indexes:    []erd.Index{},
		Checks:     []erd.Check{},
	}
}

func col(name, typ string) erd.Column { return erd.Column{Name: name, Type: typ, Nullable: true} }

// genRegistry builds a Registry with the given sequence numbers registered, so
// gap/next-sequence logic can be tested in isolation.
func genRegistry(t *testing.T, seqs ...int) *migration.Registry {
	t.Helper()
	reg := &migration.Registry{}
	for _, s := range seqs {
		reg.Register(migration.Migration{Sequence: s, Name: "m", Type: migration.TypeSQL, Checksum: "x"})
	}
	return reg
}

func TestGenerateAdditiveMigration(t *testing.T) {
	// Live has a table the ledger lacks → pure CREATE, fully reversible.
	live := &erd.ERD{Schema: "public", Tables: []erd.Table{
		genTable("widgets",
			erd.Column{Name: "id", Type: "uuid", PK: true},
			col("label", "text"),
		),
	}}
	ledger := &erd.ERD{Schema: "public"}
	diff := erd.Compare(live, ledger)

	reg := genRegistry(t, 1, 2, 3)
	g, err := FromDiff(reg, diff, nil, "add_widgets")
	if err != nil {
		t.Fatalf("FromDiff: %v", err)
	}
	if g.Sequence != 4 {
		t.Errorf("sequence = %d, want 4 (max registered + 1)", g.Sequence)
	}
	if !g.AllAdditive || g.NeedsReview {
		t.Errorf("additive CREATE should be AllAdditive and not NeedsReview: %+v", g)
	}
	if g.Rollback == rollbackNotPossible || g.Rollback == "" {
		t.Errorf("CREATE TABLE should invert to a DROP rollback, got %q", g.Rollback)
	}
	// Header must round-trip through the real parser (the self-check already
	// enforces this, but assert the seq/name/tables explicitly).
	seq, name, _, tables, err := migration.ParseHeader([]byte(g.SQLFile))
	if err != nil {
		t.Fatalf("emitted header does not parse: %v", err)
	}
	if seq != 4 || name != "add_widgets" {
		t.Errorf("parsed header seq=%d name=%s, want 4/add_widgets", seq, name)
	}
	if len(tables) != 1 || tables[0] != "widgets" {
		t.Errorf("parsed tables = %v, want [widgets]", tables)
	}
	if migration.ComputeChecksum([]byte(g.SQLFile)) != g.Checksum {
		t.Error("checksum does not match emitted SQL file")
	}
	if g.FileName != "0004_add_widgets.sql" {
		t.Errorf("FileName = %q, want 0004_add_widgets.sql", g.FileName)
	}
}

// The written file is the whole registration: a directory source loads it as
// the migration that was generated, and a second write refuses to clobber it.
func TestGenerateWriteLoadsAsMigration(t *testing.T) {
	live := &erd.ERD{Schema: "public", Tables: []erd.Table{genTable("widgets", erd.Column{Name: "id", Type: "uuid", PK: true})}}
	g, err := FromDiff(&migration.Registry{}, erd.Compare(live, &erd.ERD{Schema: "public"}), nil, "add_widgets")
	if err != nil {
		t.Fatalf("FromDiff: %v", err)
	}
	dir := t.TempDir()
	if _, err := g.Write(dir); err != nil {
		t.Fatalf("Write: %v", err)
	}
	reg := &migration.Registry{}
	if err := reg.AddSource(migration.NewFSSource(os.DirFS(dir), ".")); err != nil {
		t.Fatalf("AddSource: %v", err)
	}
	m, ok := reg.Get(1)
	if !ok || m.Name != "add_widgets" || m.Checksum != g.Checksum || m.RollbackSQL != g.Rollback {
		t.Errorf("loaded migration = %+v, want sequence 1 add_widgets with the generated checksum and rollback", m)
	}
	if _, err := g.Write(dir); err == nil {
		t.Error("second Write should refuse to overwrite")
	}
}

func TestGenerateDropNeedsReview(t *testing.T) {
	// Ledger has a table live dropped → target_only → DROP TABLE, irreversible.
	live := &erd.ERD{Schema: "public"}
	ledger := &erd.ERD{Schema: "public", Tables: []erd.Table{
		genTable("legacy", erd.Column{Name: "id", Type: "uuid", PK: true}),
	}}
	diff := erd.Compare(live, ledger)

	reg := genRegistry(t, 1)
	g, err := FromDiff(reg, diff, nil, "drop_legacy")
	if err != nil {
		t.Fatalf("FromDiff: %v", err)
	}
	if !g.NeedsReview {
		t.Error("a DROP TABLE migration must flag NeedsReview")
	}
	if g.Rollback != rollbackNotPossible {
		t.Errorf("DROP TABLE rollback = %q, want %q", g.Rollback, rollbackNotPossible)
	}
	if g.AllAdditive {
		t.Error("DROP TABLE is not additive")
	}
}

func TestGenerateFKOrdering(t *testing.T) {
	// Two new tables: child references parent. The parent's CREATE must precede
	// the child's in the emitted SQL regardless of diff object ordering.
	parent := genTable("parent", erd.Column{Name: "id", Type: "uuid", PK: true})
	childID := "parent.id"
	child := erd.Table{
		Name: "child",
		Columns: []erd.Column{
			{Name: "id", Type: "uuid", PK: true},
			{Name: "parent_id", Type: "uuid", FK: &childID},
		},
		PrimaryKey: []string{"id"},
		Indexes:    []erd.Index{},
		Checks:     []erd.Check{},
	}
	live := &erd.ERD{Schema: "public", Tables: []erd.Table{child, parent}, ForeignKeys: []erd.ForeignKey{
		{ID: "child_parent_fk", FromTable: "child", FromColumns: []string{"parent_id"}, ToTable: "parent", ToColumns: []string{"id"}, OnDelete: "CASCADE"},
	}}
	ledger := &erd.ERD{Schema: "public"}
	diff := erd.Compare(live, ledger)

	g, err := FromDiff(genRegistry(t, 1), diff, nil, "add_parent_child")
	if err != nil {
		t.Fatalf("FromDiff: %v", err)
	}
	pi := strings.Index(g.SQLFile, "parent")
	ci := strings.Index(g.SQLFile, "child")
	if pi < 0 || ci < 0 || pi > ci {
		t.Errorf("parent (idx %d) must be created before child (idx %d)", pi, ci)
	}
}

func TestGenerateSelectSubset(t *testing.T) {
	live := &erd.ERD{Schema: "public", Tables: []erd.Table{
		genTable("keep", erd.Column{Name: "id", Type: "uuid", PK: true}),
		genTable("skip", erd.Column{Name: "id", Type: "uuid", PK: true}),
	}}
	ledger := &erd.ERD{Schema: "public"}
	diff := erd.Compare(live, ledger)

	g, err := FromDiff(genRegistry(t, 1), diff, []string{"keep"}, "add_keep")
	if err != nil {
		t.Fatalf("FromDiff: %v", err)
	}
	if len(g.Tables) != 1 || g.Tables[0] != "keep" {
		t.Errorf("selected subset tables = %v, want [keep]", g.Tables)
	}
	if strings.Contains(g.SQLFile, "skip") {
		t.Error("unselected table 'skip' leaked into the migration")
	}
}

func TestGenerateGapRefusal(t *testing.T) {
	// Registry with a hole at 2 (1,3 registered).
	reg := genRegistry(t, 1, 3)
	if gaps := RegistryGaps(reg); len(gaps) != 1 || gaps[0] != 2 {
		t.Fatalf("RegistryGaps = %v, want [2]", gaps)
	}
	live := &erd.ERD{Schema: "public", Tables: []erd.Table{genTable("t", erd.Column{Name: "id", Type: "uuid", PK: true})}}
	diff := erd.Compare(live, &erd.ERD{Schema: "public"})
	_, err := FromDiff(reg, diff, nil, "whatever")
	if err == nil || !strings.Contains(err.Error(), "gap") {
		t.Errorf("expected gap-refusal error, got %v", err)
	}
	// Explicit sequence overrides the refusal.
	if _, err := FromDiffAt(reg, diff, nil, "whatever", 4); err != nil {
		t.Errorf("FromDiffAt with explicit seq should bypass gap check: %v", err)
	}
}

func TestGenerateSlugValidation(t *testing.T) {
	live := &erd.ERD{Schema: "public", Tables: []erd.Table{genTable("t", erd.Column{Name: "id", Type: "uuid", PK: true})}}
	diff := erd.Compare(live, &erd.ERD{Schema: "public"})
	for _, bad := range []string{"", "Bad", "9leading", "has-dash", "has space"} {
		if _, err := FromDiff(genRegistry(t, 1), diff, nil, bad); err == nil {
			t.Errorf("slug %q should be rejected", bad)
		}
	}
}

func TestGenerateEmptyDiff(t *testing.T) {
	same := &erd.ERD{Schema: "public", Tables: []erd.Table{genTable("t", erd.Column{Name: "id", Type: "uuid", PK: true})}}
	diff := erd.Compare(same, same)
	if _, err := FromDiff(genRegistry(t, 1), diff, nil, "noop"); err == nil {
		t.Error("generating from an identical diff should error (nothing to do)")
	}
}

func TestLedgerHashDeterministic(t *testing.T) {
	a := genRegistry(t, 1, 2, 3)
	b := genRegistry(t, 1, 2, 3)
	if drift.LedgerHash(a) != drift.LedgerHash(b) {
		t.Error("ledgerHash must be identical for identically-registered registries")
	}
	c := genRegistry(t, 1, 2, 3, 4)
	if drift.LedgerHash(a) == drift.LedgerHash(c) {
		t.Error("ledgerHash must change when a migration is added")
	}
}
