// Package sqlutil holds the SQL-text helpers shared across dbmgr.
//
// It is the dependency leaf of the package tree and imports nothing. It exists
// because the planner, the registry, the runner and the event ledger all need
// the same handful of string operations: without a common home they would have
// to import each other, and registry↔plan is a genuine import cycle.
//
// Everything here is best-effort text manipulation, not SQL parsing. The
// functions are good enough to drive lint findings and generated rollback
// suggestions, both of which a human reviews before anything is applied. Do not
// build correctness-critical behaviour on them.
package sqlutil

import (
	"fmt"
	"regexp"
	"strings"
)

// SplitStatements splits a SQL body on semicolons and drops empty fragments.
func SplitStatements(sql string) []string {
	var out []string
	for _, s := range strings.Split(sql, ";") {
		s = strings.TrimSpace(s)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// TruncateStmt collapses whitespace and caps a statement at 80 characters for
// display in errors and findings.
func TruncateStmt(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 80 {
		return s[:80] + "…"
	}
	return s
}

// NullableString maps the empty string to a SQL NULL.
func NullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

var (
	reTableName     = regexp.MustCompile(`(?i)(?:CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?|DROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?)(\w+)`)
	reCreateIndex   = regexp.MustCompile(`(?i)CREATE\s+(?:UNIQUE\s+)?INDEX\s+(?:CONCURRENTLY\s+)?(?:IF\s+NOT\s+EXISTS\s+)?(\w+)`)
	reAlterTable    = regexp.MustCompile(`(?i)ALTER\s+TABLE\s+(\w+)\s+ADD\s+COLUMN\s+(\w+)`)
	reAddConstraint = regexp.MustCompile(`(?i)ALTER\s+TABLE\s+(\w+)\s+ADD\s+CONSTRAINT\s+(\w+)`)
	reIndexPrefix   = regexp.MustCompile(`(?i)(CREATE\s+(?:UNIQUE\s+)?INDEX\s+)`)
	reMentioned     = regexp.MustCompile(`(?:TABLE|INTO|FROM|UPDATE|JOIN)\s+(\w+)`)
)

// ExtractTableName returns the table named by a CREATE TABLE or DROP TABLE
// statement, or "".
func ExtractTableName(stmt string) string {
	if m := reTableName.FindStringSubmatch(stmt); len(m) >= 2 {
		return m[1]
	}
	return ""
}

// ExtractIndexName returns the index created by a CREATE INDEX statement, or "".
func ExtractIndexName(stmt string) string {
	if m := reCreateIndex.FindStringSubmatch(stmt); len(m) >= 2 {
		return m[1]
	}
	return ""
}

// ExtractMentionedTables lists table-shaped identifiers in an UPPERCASED
// statement. Best-effort heuristic, not a parser.
func ExtractMentionedTables(upper string) []string {
	seen := map[string]struct{}{}
	for _, m := range reMentioned.FindAllStringSubmatch(upper, -1) {
		if len(m) >= 2 {
			seen[m[1]] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for t := range seen {
		out = append(out, t)
	}
	return out
}

// HasFKRelationship reports whether an UPPERCASED statement declares a foreign
// key. Used to distinguish a legitimate parent/child migration from an
// unrelated multi-table mutation.
func HasFKRelationship(upper string) bool {
	return strings.Contains(upper, "REFERENCES") || strings.Contains(upper, "FOREIGN KEY")
}

// RewriteIndexConcurrently inserts CONCURRENTLY into a CREATE INDEX statement.
func RewriteIndexConcurrently(stmt string) string {
	return reIndexPrefix.ReplaceAllStringFunc(stmt, func(match string) string {
		return strings.TrimRight(match, " ") + " CONCURRENTLY "
	})
}

// RewriteAddColumnToDropColumn inverts ADD COLUMN. An unrecognised statement
// becomes a TODO comment rather than silently vanishing — a rollback that
// quietly does nothing is worse than no rollback.
func RewriteAddColumnToDropColumn(stmt string) string {
	if m := reAlterTable.FindStringSubmatch(stmt); len(m) >= 3 {
		return fmt.Sprintf("ALTER TABLE %s DROP COLUMN IF EXISTS %s;", m[1], m[2])
	}
	return TODOComment(stmt)
}

// RewriteAddConstraintToDrop inverts ADD CONSTRAINT.
func RewriteAddConstraintToDrop(stmt string) string {
	if m := reAddConstraint.FindStringSubmatch(stmt); len(m) >= 3 {
		return fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT IF EXISTS %s;", m[1], m[2])
	}
	return TODOComment(stmt)
}

// TODOComment marks a statement no rewrite rule could invert.
func TODOComment(stmt string) string {
	return fmt.Sprintf("-- TODO: manual rollback for: %s", strings.TrimSpace(stmt))
}

// InvertSQL generates inverse DDL for common forward operations.
func InvertSQL(forwardSQL string) string {
	var lines []string
	for _, stmt := range SplitStatements(forwardSQL) {
		upper := strings.ToUpper(strings.TrimSpace(stmt))
		switch {
		case strings.HasPrefix(upper, "ALTER TABLE") && strings.Contains(upper, "ADD COLUMN"):
			lines = append(lines, RewriteAddColumnToDropColumn(stmt))
		case strings.HasPrefix(upper, "CREATE TABLE"):
			table := ExtractTableName(stmt)
			if table != "" {
				lines = append(lines, fmt.Sprintf("DROP TABLE IF EXISTS %s;", table))
			}
		case strings.HasPrefix(upper, "CREATE INDEX") || strings.HasPrefix(upper, "CREATE UNIQUE INDEX"):
			idx := ExtractIndexName(stmt)
			if idx != "" {
				lines = append(lines, fmt.Sprintf("DROP INDEX IF EXISTS %s;", idx))
			}
		case strings.HasPrefix(upper, "ALTER TABLE") && strings.Contains(upper, "ADD CONSTRAINT"):
			lines = append(lines, RewriteAddConstraintToDrop(stmt))
		default:
			lines = append(lines, fmt.Sprintf("-- TODO: manual rollback for: %s", strings.TrimSpace(stmt)))
		}
	}
	return strings.Join(lines, "\n")
}
