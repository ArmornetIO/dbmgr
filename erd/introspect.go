package erd

// ERD introspection — reads the live schema (tables, columns, keys, FKs,
// indexes, row estimates) into a serializable model. This is the data source
// for the ERD diagram view; see ts.go for the TypeScript
// emitter and `dbmgr erd` for the CLI entry point.

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"go.opentelemetry.io/otel/attribute"
)

// There is deliberately no //go:generate here: a library should not name one
// of its consumers' directories. The consumer runs `erd --out <path>`, because
// it is the side that knows where the file goes.

// Column is one column of a table. FK is the referenced "table.column"
// when this column participates in a foreign key, paired positionally for
// composite keys.
type Column struct {
	Name     string  `json:"name"`
	Type     string  `json:"type"`
	PK       bool    `json:"pk"`
	FK       *string `json:"fk"`
	Unique   bool    `json:"unique"`
	Nullable bool    `json:"nullable"`
	Default  *string `json:"default"`
}

// Check is one CHECK constraint; Expression is the bare predicate with the
// leading "CHECK " keyword stripped.
type Check struct {
	Name       string `json:"name"`
	Expression string `json:"expression"`
}

// Index is a summarized index definition.
type Index struct {
	Name    string `json:"name"`
	Unique  bool   `json:"unique"`
	Method  string `json:"method"`
	Columns string `json:"columns"`
	// Where is a partial index's predicate, "" for a whole-table index. A
	// unique index with one is unique only among the rows it admits.
	Where string `json:"where,omitempty"`
}

// Table is one table with its columns in ordinal order.
type Table struct {
	Name       string   `json:"name"`
	Group      string   `json:"group"`
	Columns    []Column `json:"columns"`
	PrimaryKey []string `json:"primaryKey"`
	Indexes    []Index  `json:"indexes"`
	Checks     []Check  `json:"checks"`
	ApproxRows int64    `json:"approxRows"`
}

// ForeignKey is one FK constraint; FromColumns[i] references ToColumns[i].
type ForeignKey struct {
	ID          string   `json:"id"`
	FromTable   string   `json:"fromTable"`
	FromColumns []string `json:"fromColumns"`
	ToTable     string   `json:"toTable"`
	ToColumns   []string `json:"toColumns"`
	OnDelete    string   `json:"onDelete"`
}

// Group is presentation metadata for a subject area.
type Group struct {
	Label string `json:"label"`
	Color string `json:"color"`
}

// ERD is the full introspected schema model.
//
// The tags are load-bearing: {schema,tables,foreignKeys,groups} is the wire
// shape every consumer already assumes — ts.go emits it by hand from a map,
// and the REST layer declares a matching struct to read it back. Untagged
// fields would marshal with capitalized keys instead, a silent mismatch: the
// client sees a well-formed object with every field missing.
type ERD struct {
	Schema      string           `json:"schema"`
	Tables      []Table          `json:"tables"`
	ForeignKeys []ForeignKey     `json:"foreignKeys"`
	Groups      map[string]Group `json:"groups"`
}

// Introspect reads the given schema's structure from a live database.
func Introspect(ctx context.Context, db *sql.DB, schema string) (*ERD, error) {
	ctx, span, endSpan := startIntrospectSpan(ctx)
	defer endSpan()

	var tables map[string]*Table
	if err := timePass(ctx, "columns", func(ctx context.Context) error {
		var e error
		tables, e = erdColumns(ctx, db, schema)
		return e
	}); err != nil {
		return nil, fmt.Errorf("columns: %w", err)
	}
	if err := timePass(ctx, "key_constraints", func(ctx context.Context) error {
		return erdKeyConstraints(ctx, db, schema, tables)
	}); err != nil {
		return nil, fmt.Errorf("key constraints: %w", err)
	}
	var fks []ForeignKey
	if err := timePass(ctx, "foreign_keys", func(ctx context.Context) error {
		var e error
		fks, e = erdForeignKeys(ctx, db, schema)
		return e
	}); err != nil {
		return nil, fmt.Errorf("foreign keys: %w", err)
	}
	if err := timePass(ctx, "indexes", func(ctx context.Context) error {
		return erdIndexes(ctx, db, schema, tables)
	}); err != nil {
		return nil, fmt.Errorf("indexes: %w", err)
	}
	if err := timePass(ctx, "checks", func(ctx context.Context) error {
		return erdChecks(ctx, db, schema, tables)
	}); err != nil {
		return nil, fmt.Errorf("check constraints: %w", err)
	}
	if err := timePass(ctx, "row_counts", func(ctx context.Context) error {
		return erdRowCounts(ctx, db, schema, tables)
	}); err != nil {
		return nil, fmt.Errorf("row counts: %w", err)
	}
	span.SetAttributes(attribute.Int(attrTableCount, len(tables)))

	// Annotate FK columns with their referenced "table.column".
	for _, fk := range fks {
		t := tables[fk.FromTable]
		if t == nil {
			continue
		}
		for i, col := range fk.FromColumns {
			if i >= len(fk.ToColumns) {
				break
			}
			target := fk.ToTable + "." + fk.ToColumns[i]
			for j := range t.Columns {
				if t.Columns[j].Name == col {
					t.Columns[j].FK = &target
				}
			}
		}
	}

	out := &ERD{Schema: schema, ForeignKeys: fks, Groups: map[string]Group{}}
	names := make([]string, 0, len(tables))
	for name := range tables {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		out.Tables = append(out.Tables, *tables[name])
	}
	return out, nil
}

// erdFormatType maps information_schema types to the compact display form the
// diagram renders (varchar(n), timestamptz, enum/domain names, elem[]).
func erdFormatType(dataType, udtName string, charMax sql.NullInt64) string {
	switch dataType {
	case "character varying":
		if charMax.Valid {
			return fmt.Sprintf("varchar(%d)", charMax.Int64)
		}
		return "varchar"
	case "timestamp with time zone":
		return "timestamptz"
	case "timestamp without time zone":
		return "timestamp"
	case "USER-DEFINED":
		return udtName
	case "ARRAY":
		return strings.TrimPrefix(udtName, "_") + "[]"
	default:
		return dataType
	}
}

var erdCastRe = regexp.MustCompile(`::[a-z_ ]+(\[\])?$`)

// erdCleanDefault strips trailing ::casts and truncates long expressions.
func erdCleanDefault(def string) string {
	def = erdCastRe.ReplaceAllString(def, "")
	if len(def) > 40 {
		def = def[:37] + "..."
	}
	return def
}

func erdColumns(ctx context.Context, db *sql.DB, schema string) (map[string]*Table, error) {
	// pg_catalog equivalent of information_schema.columns (~68x faster — it skips
	// the per-row permission functions the standard views apply). format_type with
	// a NULL typmod yields the un-parameterized SQL spelling that erdFormatType
	// already maps ("timestamp with time zone" -> timestamptz, bare "numeric",
	// "text[]"), so the display strings are byte-identical. relkind IN ('r','p') =
	// information_schema table_type 'BASE TABLE' (ordinary + partitioned tables).
	rows, err := db.QueryContext(ctx, `
		SELECT c.relname AS table_name,
		       a.attname AS column_name,
		       format_type(a.atttypid, NULL::integer) AS data_type,
		       t.typname AS udt_name,
		       CASE WHEN a.atttypid IN ('character varying'::regtype, 'character'::regtype)
		                 AND a.atttypmod > 4
		            THEN a.atttypmod - 4 END AS character_maximum_length,
		       CASE WHEN a.attnotnull THEN 'NO' ELSE 'YES' END AS is_nullable,
		       CASE WHEN a.attgenerated = '' THEN pg_get_expr(ad.adbin, ad.adrelid) END AS column_default
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		JOIN pg_type t ON t.oid = a.atttypid
		LEFT JOIN pg_attrdef ad ON ad.adrelid = c.oid AND ad.adnum = a.attnum
		WHERE n.nspname = $1 AND c.relkind IN ('r', 'p')
		ORDER BY c.relname, a.attnum
	`, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tables := map[string]*Table{}
	for rows.Next() {
		var table, col, dataType, udt, nullable string
		var charMax sql.NullInt64
		var def sql.NullString
		if err := rows.Scan(&table, &col, &dataType, &udt, &charMax, &nullable, &def); err != nil {
			return nil, err
		}
		t := tables[table]
		if t == nil {
			t = &Table{Name: table, PrimaryKey: []string{}, Indexes: []Index{}, Checks: []Check{}}
			tables[table] = t
		}
		c := Column{
			Name:     col,
			Type:     erdFormatType(dataType, udt, charMax),
			Nullable: nullable == "YES",
		}
		if def.Valid {
			d := erdCleanDefault(def.String)
			c.Default = &d
		}
		t.Columns = append(t.Columns, c)
	}
	return tables, rows.Err()
}

// erdKeyConstraints marks PK and UNIQUE membership on the loaded tables.
func erdKeyConstraints(ctx context.Context, db *sql.DB, schema string, tables map[string]*Table) error {
	// pg_catalog equivalent of information_schema.table_constraints + key_column_usage
	// for PK/UNIQUE. unnest(conkey) WITH ORDINALITY preserves the key column order
	// (matches key_column_usage.ordinal_position), so composite-PK ordering is kept.
	rows, err := db.QueryContext(ctx, `
		SELECT rel.relname AS table_name,
		       att.attname AS column_name,
		       CASE con.contype WHEN 'p' THEN 'PRIMARY KEY' ELSE 'UNIQUE' END AS constraint_type
		FROM pg_constraint con
		JOIN pg_class rel ON rel.oid = con.conrelid
		JOIN pg_namespace nsp ON nsp.oid = rel.relnamespace
		JOIN LATERAL unnest(con.conkey) WITH ORDINALITY AS k(attnum, ord) ON true
		JOIN pg_attribute att ON att.attrelid = con.conrelid AND att.attnum = k.attnum
		WHERE nsp.nspname = $1 AND con.contype IN ('p', 'u')
		ORDER BY rel.relname, con.conname, k.ord
	`, schema)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var table, col, kind string
		if err := rows.Scan(&table, &col, &kind); err != nil {
			return err
		}
		t := tables[table]
		if t == nil {
			continue
		}
		for i := range t.Columns {
			if t.Columns[i].Name != col {
				continue
			}
			if kind == "PRIMARY KEY" {
				t.Columns[i].PK = true
				t.PrimaryKey = append(t.PrimaryKey, col)
			} else {
				t.Columns[i].Unique = true
			}
		}
	}
	return rows.Err()
}

func erdForeignKeys(ctx context.Context, db *sql.DB, schema string) ([]ForeignKey, error) {
	// pg_catalog equivalent of the information_schema FK join. unnest(conkey,
	// confkey) WITH ORDINALITY pairs each referencing column with its referenced
	// column positionally (keeps composite keys aligned), and confdeltype maps to
	// the same delete_rule strings information_schema.referential_constraints emits.
	rows, err := db.QueryContext(ctx, `
		SELECT con.conname AS constraint_name,
		       rel.relname AS from_table,
		       fa.attname AS from_column,
		       frel.relname AS to_table,
		       ta.attname AS to_column,
		       CASE con.confdeltype
		         WHEN 'a' THEN 'NO ACTION'
		         WHEN 'r' THEN 'RESTRICT'
		         WHEN 'c' THEN 'CASCADE'
		         WHEN 'n' THEN 'SET NULL'
		         WHEN 'd' THEN 'SET DEFAULT'
		       END AS delete_rule
		FROM pg_constraint con
		JOIN pg_class rel ON rel.oid = con.conrelid
		JOIN pg_namespace nsp ON nsp.oid = rel.relnamespace
		JOIN pg_class frel ON frel.oid = con.confrelid
		JOIN LATERAL unnest(con.conkey, con.confkey) WITH ORDINALITY AS k(conkey, confkey, ord) ON true
		JOIN pg_attribute fa ON fa.attrelid = con.conrelid AND fa.attnum = k.conkey
		JOIN pg_attribute ta ON ta.attrelid = con.confrelid AND ta.attnum = k.confkey
		WHERE nsp.nspname = $1 AND con.contype = 'f'
		ORDER BY rel.relname, con.conname, k.ord
	`, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ForeignKey
	byID := map[string]int{}
	for rows.Next() {
		var id, fromTable, fromCol, toTable, toCol, onDelete string
		if err := rows.Scan(&id, &fromTable, &fromCol, &toTable, &toCol, &onDelete); err != nil {
			return nil, err
		}
		i, ok := byID[id]
		if !ok {
			i = len(out)
			byID[id] = i
			out = append(out, ForeignKey{
				ID: id, FromTable: fromTable, ToTable: toTable, OnDelete: onDelete,
			})
		}
		out[i].FromColumns = append(out[i].FromColumns, fromCol)
		out[i].ToColumns = append(out[i].ToColumns, toCol)
	}
	return out, rows.Err()
}

func erdIndexes(ctx context.Context, db *sql.DB, schema string, tables map[string]*Table) error {
	rows, err := db.QueryContext(ctx, `
		SELECT tablename, indexname, indexdef
		FROM pg_indexes
		WHERE schemaname = $1
		ORDER BY tablename, indexname
	`, schema)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var table, name, def string
		if err := rows.Scan(&table, &name, &def); err != nil {
			return err
		}
		t := tables[table]
		if t == nil {
			continue
		}
		ix := Index{Name: name, Unique: strings.HasPrefix(def, "CREATE UNIQUE")}
		ix.Method, ix.Columns, ix.Where = parseIndexDef(def)
		t.Indexes = append(t.Indexes, ix)
	}
	return rows.Err()
}

// erdChecks loads CHECK constraints (pg_constraint contype='c'; NOT NULL is
// not surfaced as a contype='c' row) and stores the bare predicate.
func erdChecks(ctx context.Context, db *sql.DB, schema string, tables map[string]*Table) error {
	rows, err := db.QueryContext(ctx, `
		SELECT rel.relname, con.conname, pg_get_constraintdef(con.oid, true)
		FROM pg_constraint con
		JOIN pg_class rel ON rel.oid = con.conrelid
		JOIN pg_namespace nsp ON nsp.oid = rel.relnamespace
		WHERE nsp.nspname = $1 AND con.contype = 'c'
		ORDER BY rel.relname, con.conname
	`, schema)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var table, name, def string
		if err := rows.Scan(&table, &name, &def); err != nil {
			return err
		}
		t := tables[table]
		if t == nil {
			continue
		}
		t.Checks = append(t.Checks, Check{Name: name, Expression: erdCheckExpression(def)})
	}
	return rows.Err()
}

// erdCheckExpression strips the leading "CHECK " keyword and one redundant
// outer paren pair from a pg_get_constraintdef result, leaving the predicate.
func erdCheckExpression(def string) string {
	expr := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(def), "CHECK "))
	if strings.HasPrefix(expr, "(") && strings.HasSuffix(expr, ")") {
		depth := 0
		balanced := true
		for i, r := range expr {
			switch r {
			case '(':
				depth++
			case ')':
				depth--
			}
			if depth == 0 && i < len(expr)-1 {
				balanced = false
			}
		}
		if balanced && depth == 0 {
			expr = strings.TrimSpace(expr[1 : len(expr)-1])
		}
	}
	return expr
}

func erdRowCounts(ctx context.Context, db *sql.DB, schema string, tables map[string]*Table) error {
	rows, err := db.QueryContext(ctx, `
		SELECT relname, n_live_tup
		FROM pg_stat_user_tables
		WHERE schemaname = $1
	`, schema)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var table string
		var n int64
		if err := rows.Scan(&table, &n); err != nil {
			return err
		}
		if t := tables[table]; t != nil {
			t.ApproxRows = n
		}
	}
	return rows.Err()
}

// parseIndexDef splits pg_indexes.indexdef,
// "CREATE [UNIQUE] INDEX n ON s.t USING m (cols) [INCLUDE (...)] [WHERE p]",
// into the method, the key column list and the predicate. The list ends at
// its own closing parenthesis: an expression column has parentheses of its
// own, and a predicate follows it.
func parseIndexDef(def string) (method, columns, where string) {
	method = "btree"
	_, rest, ok := strings.Cut(def, " USING ")
	if !ok {
		return method, "", ""
	}
	m, rest, ok := strings.Cut(rest, " ")
	if !ok || !strings.HasPrefix(rest, "(") {
		return method, "", ""
	}
	method = m
	depth := 0
	for i, r := range rest {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				if _, p, ok := strings.Cut(rest[i+1:], " WHERE "); ok {
					where = p
				}
				return method, rest[1:i], where
			}
		}
	}
	return method, "", ""
}

// keyDef is the index's "(cols)" with its " WHERE pred", as CREATE INDEX
// takes them after USING.
func (ix Index) keyDef() string {
	if ix.Where == "" {
		return "(" + ix.Columns + ")"
	}
	return "(" + ix.Columns + ") WHERE " + ix.Where
}

// storedColumns is keyDef without its outer parentheses: the form a capture
// has always stored, written when columns were read greedily to the last ")".
// Keeping it lets captures taken before Where existed read back the same.
func (ix Index) storedColumns() string {
	d := ix.keyDef()
	return d[1 : len(d)-1]
}
