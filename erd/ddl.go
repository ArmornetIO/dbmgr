package erd

// Canonical DDL renderer for the introspected ERD — turns an Table back
// into a deterministic CREATE TABLE (+ CREATE INDEX) text so two ERDs can be
// diffed line-by-line. Same ERD → byte-identical output.

import (
	"fmt"
	"strings"
)

// DDL renders the table as a canonical CREATE TABLE statement — columns in
// ordinal order, then PRIMARY KEY, UNIQUE, and CHECK clauses — followed by one
// CREATE INDEX statement per non-constraint-backed index. Single-column FKs
// render inline as REFERENCES on the column line (the Table view carries FK
// targets per column, so composite grouping is not reconstructable here).
func (t *Table) DDL() string {
	return strings.Join(t.ddlStatements(), "\n")
}

// DDLLines is DDL split into lines, for line-by-line diff rendering.
func (t *Table) DDLLines() []string {
	return strings.Split(t.DDL(), "\n")
}

// ddlStatements returns the CREATE TABLE statement (multi-line) followed by
// one single-line CREATE INDEX statement per non-constraint-backed index.
func (t *Table) ddlStatements() []string {
	var body []string

	// Columns in ordinal order, names padded to a shared width.
	width := 0
	for _, c := range t.Columns {
		if len(c.Name) > width {
			width = len(c.Name)
		}
	}
	for _, c := range t.Columns {
		line := fmt.Sprintf("%-*s  %s", width, c.Name, c.Type)
		if !c.Nullable {
			line += " NOT NULL"
		}
		if c.Default != nil {
			line += " DEFAULT " + *c.Default
		}
		if c.FK != nil {
			if table, col, ok := strings.Cut(*c.FK, "."); ok {
				line += fmt.Sprintf(" REFERENCES %s (%s)", table, col)
			}
		}
		body = append(body, line)
	}

	if len(t.PrimaryKey) > 0 {
		body = append(body, "PRIMARY KEY ("+strings.Join(t.PrimaryKey, ", ")+")")
	}
	pk := map[string]bool{}
	for _, c := range t.PrimaryKey {
		pk[c] = true
	}
	for _, c := range t.Columns {
		if c.Unique && !pk[c.Name] {
			body = append(body, "UNIQUE ("+c.Name+")")
		}
	}
	for _, ch := range t.Checks {
		body = append(body, fmt.Sprintf("CONSTRAINT %s CHECK (%s)", ch.Name, ch.Expression))
	}

	var b strings.Builder
	fmt.Fprintf(&b, "CREATE TABLE %s (\n", t.Name)
	for i, line := range body {
		sep := ","
		if i == len(body)-1 {
			sep = ""
		}
		fmt.Fprintf(&b, "  %s%s\n", line, sep)
	}
	b.WriteString(");")

	out := []string{b.String()}
	for _, ix := range t.Indexes {
		if erdIndexConstraintBacked(t, ix) {
			continue
		}
		unique := ""
		if ix.Unique {
			unique = "UNIQUE "
		}
		out = append(out, fmt.Sprintf("CREATE %sINDEX %s ON %s USING %s %s;",
			unique, ix.Name, t.Name, ix.Method, ix.keyDef()))
	}
	return out
}

// erdIndexConstraintBacked reports whether an index only exists to back a
// PRIMARY KEY or UNIQUE constraint already rendered in the CREATE TABLE body
// (Postgres default naming: <table>_pkey / <...>_key).
func erdIndexConstraintBacked(t *Table, ix Index) bool {
	if strings.HasSuffix(ix.Name, "_pkey") {
		return true
	}
	return ix.Unique && strings.HasSuffix(ix.Name, "_key")
}
