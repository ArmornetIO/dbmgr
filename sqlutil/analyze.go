package sqlutil

import "strings"

// Finding is one risky pattern found in migration SQL.
type Finding struct {
	Type       string `yaml:"type"`
	Migration  int    `yaml:"migration"`
	Statement  string `yaml:"statement"`
	Message    string `yaml:"message"`
	Suggestion string `yaml:"suggestion,omitempty"`
}

// Blocking reports whether a finding type blocks plan generation unless --force.
func Blocking(findingType string) bool {
	switch findingType {
	case "bare_mutation", "multi_table_mutation", "non_transactional":
		return true
	}
	return false
}

// LosesData reports whether the finding blocks or destroys rows.
func (f Finding) LosesData() bool {
	switch f.Type {
	case "drop_column", "drop_table", "truncate":
		return true
	}
	return Blocking(f.Type)
}

// Analyze walks sql statement by statement for risky patterns; seq tags each
// finding with its migration.
func Analyze(seq int, sql string) []Finding {
	var findings []Finding
	add := func(typ, stmt, msg string) {
		findings = append(findings, Finding{Type: typ, Migration: seq, Statement: strings.TrimSpace(stmt), Message: msg})
	}

	for _, stmt := range SplitStatements(sql) {
		u := strings.ToUpper(strings.TrimSpace(stmt))

		if (strings.HasPrefix(u, "UPDATE ") || strings.HasPrefix(u, "DELETE ")) && !strings.Contains(u, "WHERE") {
			add("bare_mutation", stmt, "UPDATE/DELETE without WHERE clause — full-table mutation is almost always unintentional")
		}
		if tables := ExtractMentionedTables(u); len(tables) > 1 && !HasFKRelationship(u) {
			add("multi_table_mutation", stmt, "Multiple unrelated tables mutated in one migration — atomicity is unclear")
		}
		if strings.Contains(u, "DROP COLUMN") {
			add("drop_column", stmt, "DROP COLUMN is backward-incompatible with the currently deployed image")
		}
		if strings.HasPrefix(u, "DROP TABLE") {
			add("drop_table", stmt, "DROP TABLE is backward-incompatible with the currently deployed image")
		}
		if strings.Contains(u, "ALTER COLUMN") && strings.Contains(u, "TYPE") {
			add("alter_column_type", stmt, "ALTER COLUMN TYPE may require a table rewrite on large tables")
		}
		if strings.Contains(u, "SET NOT NULL") && !strings.Contains(u, "DEFAULT") {
			add("not_null_no_default", stmt, "NOT NULL on existing column without DEFAULT — will fail if any row has a null value")
		}
		if (strings.HasPrefix(u, "CREATE INDEX") || strings.HasPrefix(u, "CREATE UNIQUE INDEX")) && !strings.Contains(u, "CONCURRENTLY") {
			add("missing_concurrently", stmt, "CREATE INDEX without CONCURRENTLY will lock the table during index build")
			findings[len(findings)-1].Suggestion = RewriteIndexConcurrently(strings.TrimSpace(stmt))
		}
		if strings.HasPrefix(u, "TRUNCATE") {
			add("truncate", stmt, "TRUNCATE removes all rows — confirm this is intentional")
		}
		if strings.Contains(u, "RENAME COLUMN") || strings.Contains(u, "RENAME TO") {
			add("rename", stmt, "RENAME breaks any running image that references the old name")
		}
		if strings.Contains(u, "ADD CONSTRAINT") {
			add("add_constraint", stmt, "ADD CONSTRAINT scans the full table — may lock on large tables")
		}
	}
	return findings
}
