package apply

import (
	"strings"
	"testing"

	"github.com/ArmornetIO/dbmgr/migration"
	"github.com/ArmornetIO/dbmgr/sqlutil"
)

// This is the gate that decides whether a migration is allowed to apply, so
// each rule gets both a positive and a negative case. A rule that fires on
// everything is as broken as one that never fires.

func findingTypes(fs []sqlutil.Finding) []string {
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.Type)
	}
	return out
}

func hasFinding(fs []sqlutil.Finding, typ string) bool {
	for _, f := range fs {
		if f.Type == typ {
			return true
		}
	}
	return false
}

func TestAnalyzeSQL_Rules(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want string // finding type expected to fire
	}{
		{"bare update", "UPDATE vendors SET status = 'x';", "bare_mutation"},
		{"bare delete", "DELETE FROM vendors;", "bare_mutation"},
		{"drop column", "ALTER TABLE vendors DROP COLUMN legacy;", "drop_column"},
		{"drop table", "DROP TABLE vendors;", "drop_table"},
		{"alter column type", "ALTER TABLE vendors ALTER COLUMN score TYPE bigint;", "alter_column_type"},
		{"set not null", "ALTER TABLE vendors ALTER COLUMN name SET NOT NULL;", "not_null_no_default"},
		{"index without concurrently", "CREATE INDEX idx_vendors_org ON vendors (org_id);", "missing_concurrently"},
		{"unique index without concurrently", "CREATE UNIQUE INDEX idx_v ON vendors (slug);", "missing_concurrently"},
		{"truncate", "TRUNCATE vendors;", "truncate"},
		{"rename column", "ALTER TABLE vendors RENAME COLUMN a TO b;", "rename"},
		{"rename table", "ALTER TABLE vendors RENAME TO suppliers;", "rename"},
		{"add constraint", "ALTER TABLE vendors ADD CONSTRAINT ck CHECK (score >= 0);", "add_constraint"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := sqlutil.Analyze(1, tc.sql)
			if !hasFinding(got, tc.want) {
				t.Errorf("want %q finding, got %v", tc.want, findingTypes(got))
			}
		})
	}
}

func TestAnalyzeSQL_CleanStatementsProduceNoFindings(t *testing.T) {
	clean := []string{
		"CREATE TABLE IF NOT EXISTS widgets (id uuid primary key);",
		"UPDATE vendors SET status = 'x' WHERE org_id = '1';",
		"DELETE FROM vendors WHERE created_at < now() - interval '1 year';",
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_v ON vendors (org_id);",
		"ALTER TABLE vendors ADD COLUMN website text;",
	}
	for _, sql := range clean {
		if got := sqlutil.Analyze(1, sql); len(got) != 0 {
			t.Errorf("%q: want no findings, got %v", sql, findingTypes(got))
		}
	}
}

// A WHERE clause is what separates a targeted mutation from a full-table one.
func TestAnalyzeSQL_WhereClauseSuppressesBareMutation(t *testing.T) {
	if hasFinding(sqlutil.Analyze(1, "UPDATE vendors SET a = 1 WHERE id = '2';"), "bare_mutation") {
		t.Error("WHERE clause did not suppress bare_mutation")
	}
}

func TestAnalyzeSQL_MissingConcurrentlyCarriesSuggestion(t *testing.T) {
	got := sqlutil.Analyze(1, "CREATE INDEX idx_vendors_org ON vendors (org_id);")
	for _, f := range got {
		if f.Type != "missing_concurrently" {
			continue
		}
		if !strings.Contains(strings.ToUpper(f.Suggestion), "CONCURRENTLY") {
			t.Errorf("suggestion %q does not add CONCURRENTLY", f.Suggestion)
		}
		return
	}
	t.Fatalf("no missing_concurrently finding: %v", findingTypes(got))
}

func TestAnalyzeSQL_CarriesSequence(t *testing.T) {
	got := sqlutil.Analyze(42, "DROP TABLE vendors;")
	if len(got) == 0 {
		t.Fatal("no findings")
	}
	if got[0].Migration != 42 {
		t.Errorf("Migration = %d, want 42", got[0].Migration)
	}
}

// sqlutil.Blocking decides plan generation vs. a warning. Getting a type wrong here
// either blocks safe migrations or lets a full-table mutation through.
func TestIsBlocking(t *testing.T) {
	blocking := []string{"bare_mutation", "multi_table_mutation", "non_transactional"}
	warnings := []string{
		"drop_column", "drop_table", "alter_column_type", "not_null_no_default",
		"missing_concurrently", "truncate", "rename", "add_constraint",
	}
	for _, typ := range blocking {
		if !sqlutil.Blocking(typ) {
			t.Errorf("%q should block", typ)
		}
	}
	for _, typ := range warnings {
		if sqlutil.Blocking(typ) {
			t.Errorf("%q should warn, not block", typ)
		}
	}
	if sqlutil.Blocking("something_new") {
		t.Error("unknown finding types must not block by default")
	}
}

// The signature binds a plan artifact to its content. Apply verifies it before
// executing anything, so a signature that survives tampering is a hole.

func signedPlan() *migration.PlanArtifact {
	p := &migration.PlanArtifact{
		GitSHA:       "abc1234",
		SchemaBefore: "1.0001.x",
		SchemaAfter:  "1.0002.x",
		Migrations: []migration.PlanMigration{
			{Sequence: 2, Name: "add_widgets", Type: migration.TypeSQL, SQL: "CREATE TABLE widgets (id text);"},
		},
	}
	p.PlanSHA = signPlan(p)
	return p
}

func TestVerifyPlanSignature_RoundTrip(t *testing.T) {
	if err := VerifyPlanSignature(signedPlan()); err != nil {
		t.Fatalf("freshly signed plan failed verification: %v", err)
	}
}

func TestVerifyPlanSignature_DetectsTampering(t *testing.T) {
	mutations := map[string]func(*migration.PlanArtifact){
		"sql body":     func(p *migration.PlanArtifact) { p.Migrations[0].SQL = "DROP TABLE widgets;" },
		"sequence":     func(p *migration.PlanArtifact) { p.Migrations[0].Sequence = 99 },
		"name":         func(p *migration.PlanArtifact) { p.Migrations[0].Name = "other" },
		"git sha":      func(p *migration.PlanArtifact) { p.GitSHA = "deadbee" },
		"schema after": func(p *migration.PlanArtifact) { p.SchemaAfter = "1.9999.x" },
		"added migration": func(p *migration.PlanArtifact) {
			p.Migrations = append(p.Migrations, migration.PlanMigration{Sequence: 3, Name: "sneaky"})
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			p := signedPlan()
			mutate(p)
			if err := VerifyPlanSignature(p); err == nil {
				t.Errorf("tampering with %s was not detected", name)
			}
		})
	}
}

func TestVerifyPlanSignature_RejectsEmpty(t *testing.T) {
	p := signedPlan()
	p.PlanSHA = ""
	if err := VerifyPlanSignature(p); err == nil {
		t.Fatal("empty signature accepted")
	}
}

// The signature must not depend on the plan_sha field itself, or signing would
// never converge.
func TestSignPlan_IgnoresExistingSignature(t *testing.T) {
	p := signedPlan()
	first := p.PlanSHA
	p.PlanSHA = "garbage"
	if again := signPlan(p); again != first {
		t.Errorf("signature depends on plan_sha field: %q vs %q", again, first)
	}
}

// ── Rollback generation ──────────────────────────────────────────────────────

func TestInvertSQL(t *testing.T) {
	tests := []struct {
		name    string
		forward string
		want    string
	}{
		{"create table", "CREATE TABLE widgets (id text);", "DROP TABLE IF EXISTS widgets;"},
		{"create index", "CREATE INDEX idx_w ON widgets (id);", "DROP INDEX IF EXISTS idx_w;"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sqlutil.InvertSQL(tc.forward); !strings.Contains(got, tc.want) {
				t.Errorf("sqlutil.InvertSQL(%q) = %q, want it to contain %q", tc.forward, got, tc.want)
			}
		})
	}
}

// An un-invertible statement must be flagged for a human, never silently
// dropped — a rollback that quietly does nothing is worse than none.
func TestInvertSQL_UnknownStatementBecomesTODO(t *testing.T) {
	got := sqlutil.InvertSQL("GRANT SELECT ON widgets TO readonly;")
	if !strings.Contains(got, "TODO") {
		t.Errorf("un-invertible statement produced %q, want a TODO marker", got)
	}
}

func TestGenerateRollback_BlocksOnDropColumn(t *testing.T) {
	fwd := &migration.PlanArtifact{}
	migrations := []migration.Migration{
		{Sequence: 1, Name: "drop_legacy", SQL: "ALTER TABLE vendors DROP COLUMN legacy;"},
	}
	if _, err := generateRollback(fwd, migrations); err == nil {
		t.Fatal("DROP COLUMN must block rollback generation — the data is gone")
	}
}

func TestGenerateRollback_ReversesOrder(t *testing.T) {
	fwd := &migration.PlanArtifact{SchemaBefore: "before", SchemaAfter: "after"}
	migrations := []migration.Migration{
		{Sequence: 1, Name: "first", SQL: "CREATE TABLE a (id text);"},
		{Sequence: 2, Name: "second", SQL: "CREATE TABLE b (id text);"},
	}
	rb, err := generateRollback(fwd, migrations)
	if err != nil {
		t.Fatalf("generateRollback: %v", err)
	}
	if len(rb.Migrations) != 2 {
		t.Fatalf("want 2 rollback migrations, got %d", len(rb.Migrations))
	}
	if rb.Migrations[0].Sequence != 2 || rb.Migrations[1].Sequence != 1 {
		t.Errorf("rollback not reversed: %d then %d",
			rb.Migrations[0].Sequence, rb.Migrations[1].Sequence)
	}
	if rb.SchemaBefore != "after" || rb.SchemaAfter != "before" {
		t.Errorf("schema endpoints not swapped: %q -> %q", rb.SchemaBefore, rb.SchemaAfter)
	}
	if err := VerifyPlanSignature(rb); err != nil {
		t.Errorf("generated rollback is not self-consistently signed: %v", err)
	}
}

// ── sqlutil.Analyze multi-table scope ─────────────────────────────────────────────

// Two unrelated tables in ONE STATEMENT is blocking; an FK-linked pair is not.
func TestAnalyzeSQL_MultiTableRespectsFK(t *testing.T) {
	unrelated := "UPDATE vendors SET a = (SELECT b FROM widgets WHERE id = '2') WHERE id = '1';"
	if !hasFinding(sqlutil.Analyze(1, unrelated), "multi_table_mutation") {
		t.Error("unrelated multi-table statement was not flagged")
	}

	linked := "CREATE TABLE children (id uuid, parent_id uuid REFERENCES parents(id));"
	if hasFinding(sqlutil.Analyze(1, linked), "multi_table_mutation") {
		t.Error("FK-linked tables should not trip multi_table_mutation")
	}
}

// KNOWN GAP, pinned deliberately rather than fixed here.
//
// The multi_table_mutation message reads "Multiple unrelated tables mutated in
// one migration", but the check runs per STATEMENT (sqlutil.Analyze splits first,
// then counts tables within each statement). So two separate full-table
// mutations on unrelated tables — the literal case the message describes — are
// NOT blocked.
//
// Widening it to migration scope changes what a blocking rule rejects and could
// stop migrations that apply cleanly today, so it is a deliberate decision, not
// a refactor side effect. This test documents current behaviour; delete it when
// the scope is widened on purpose.
func TestAnalyzeSQL_MultiTableIsPerStatementNotPerMigration(t *testing.T) {
	twoStatements := "UPDATE vendors SET a = 1 WHERE id = '1'; UPDATE widgets SET b = 2 WHERE id = '2';"
	if hasFinding(sqlutil.Analyze(1, twoStatements), "multi_table_mutation") {
		t.Fatal("multi_table_mutation now spans statements — the known gap is fixed; " +
			"delete this test and update the rule's message")
	}
}

func TestFilterByTable(t *testing.T) {
	migrations := []migration.Migration{
		{Sequence: 1, Tables: []string{"vendors"}},
		{Sequence: 2, Tables: []string{"widgets"}},
		{Sequence: 3, Tables: []string{"vendors", "widgets"}},
	}
	got := filterByTable(migrations, "vendors")
	if len(got) != 2 || got[0].Sequence != 1 || got[1].Sequence != 3 {
		t.Errorf("filterByTable(vendors) returned %d migrations, want seq 1 and 3", len(got))
	}
}

// A migration that declares no tables is unfiltered — dropping it would let a
// targeted plan silently skip work.
func TestFilterByTable_KeepsUndeclared(t *testing.T) {
	migrations := []migration.Migration{{Sequence: 1, Tables: nil}}
	if got := filterByTable(migrations, "vendors"); len(got) != 1 {
		t.Errorf("migration with no declared tables was filtered out")
	}
}
