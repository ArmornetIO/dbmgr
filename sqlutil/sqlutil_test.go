package sqlutil

import (
	"strings"
	"testing"
)

func TestSplitStatements(t *testing.T) {
	got := SplitStatements("CREATE TABLE a (id text);\nCREATE TABLE b (id text);")
	if len(got) != 2 {
		t.Fatalf("want 2 statements, got %d: %q", len(got), got)
	}
}

func TestSplitStatements_IgnoresTrailingEmpty(t *testing.T) {
	for _, sql := range []string{"SELECT 1;", "SELECT 1;\n", "SELECT 1;\n\n  \n"} {
		if got := SplitStatements(sql); len(got) != 1 {
			t.Errorf("%q: want 1 statement, got %d (%q)", sql, len(got), got)
		}
	}
}

func TestTruncateStmt(t *testing.T) {
	if got := TruncateStmt("SELECT   1\n\tFROM t"); got != "SELECT 1 FROM t" {
		t.Errorf("whitespace not collapsed: %q", got)
	}
	long := strings.Repeat("x", 200)
	got := TruncateStmt(long)
	if len([]rune(got)) != 81 { // 80 chars + ellipsis
		t.Errorf("want 80 chars plus ellipsis, got %d runes", len([]rune(got)))
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("truncated string has no ellipsis: %q", got)
	}
}

func TestNullableString(t *testing.T) {
	if NullableString("") != nil {
		t.Error(`NullableString("") must be nil so the column stores SQL NULL`)
	}
	if NullableString("x") != "x" {
		t.Error("non-empty string must pass through unchanged")
	}
}

func TestExtractTableName(t *testing.T) {
	tests := map[string]string{
		"CREATE TABLE widgets (id text);":               "widgets",
		"CREATE TABLE IF NOT EXISTS widgets (id text);": "widgets",
		"DROP TABLE widgets;":                           "widgets",
		"DROP TABLE IF EXISTS widgets;":                 "widgets",
		"SELECT 1;":                                     "",
	}
	for stmt, want := range tests {
		if got := ExtractTableName(stmt); got != want {
			t.Errorf("ExtractTableName(%q) = %q, want %q", stmt, got, want)
		}
	}
}

func TestExtractIndexName(t *testing.T) {
	tests := map[string]string{
		"CREATE INDEX idx_w ON widgets (id);":                            "idx_w",
		"CREATE UNIQUE INDEX idx_u ON widgets (id);":                     "idx_u",
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_c ON widgets (id);": "idx_c",
		"SELECT 1;": "",
	}
	for stmt, want := range tests {
		if got := ExtractIndexName(stmt); got != want {
			t.Errorf("ExtractIndexName(%q) = %q, want %q", stmt, got, want)
		}
	}
}

func TestExtractMentionedTables(t *testing.T) {
	got := ExtractMentionedTables(strings.ToUpper("UPDATE vendors SET a = 1; DELETE FROM widgets;"))
	seen := map[string]bool{}
	for _, tbl := range got {
		seen[tbl] = true
	}
	if !seen["VENDORS"] || !seen["WIDGETS"] {
		t.Errorf("got %v, want both VENDORS and WIDGETS", got)
	}
}

// HasFKRelationship is what stops a legitimate parent/child migration from
// tripping the blocking multi_table_mutation rule.
func TestHasFKRelationship(t *testing.T) {
	yes := []string{
		"CREATE TABLE a (b_id uuid REFERENCES b(id));",
		"ALTER TABLE a ADD CONSTRAINT fk FOREIGN KEY (b_id) REFERENCES b(id);",
	}
	no := []string{
		"UPDATE a SET x = 1; UPDATE b SET y = 2;",
		"CREATE TABLE a (id uuid);",
	}
	for _, sql := range yes {
		if !HasFKRelationship(strings.ToUpper(sql)) {
			t.Errorf("%q: want FK detected", sql)
		}
	}
	for _, sql := range no {
		if HasFKRelationship(strings.ToUpper(sql)) {
			t.Errorf("%q: want no FK", sql)
		}
	}
}

func TestRewriteIndexConcurrently(t *testing.T) {
	got := RewriteIndexConcurrently("CREATE INDEX idx_w ON widgets (id);")
	if !strings.Contains(strings.ToUpper(got), "CONCURRENTLY") {
		t.Errorf("rewrite did not add CONCURRENTLY: %q", got)
	}
}

func TestRewriteAddColumnToDropColumn(t *testing.T) {
	got := RewriteAddColumnToDropColumn("ALTER TABLE vendors ADD COLUMN website text;")
	want := "ALTER TABLE vendors DROP COLUMN IF EXISTS website;"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestRewriteAddConstraintToDrop(t *testing.T) {
	got := RewriteAddConstraintToDrop("ALTER TABLE vendors ADD CONSTRAINT ck_score CHECK (score >= 0);")
	want := "ALTER TABLE vendors DROP CONSTRAINT IF EXISTS ck_score;"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// An un-invertible statement must surface for a human, never vanish silently —
// a rollback that quietly does nothing is worse than no rollback.
func TestRewrites_UnparseableBecomeTODO(t *testing.T) {
	for _, got := range []string{
		RewriteAddColumnToDropColumn("SOMETHING ELSE ENTIRELY"),
		RewriteAddConstraintToDrop("NOT A CONSTRAINT"),
	} {
		if !strings.Contains(got, "TODO") {
			t.Errorf("got %q, want a TODO marker", got)
		}
	}
}
