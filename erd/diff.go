package erd

// ERD diff engine — compares two introspected schema models table-by-table,
// renders both sides' canonical DDL (ddl.go), synthesizes the ALTER
// statements that would reconcile target → source, and classifies data-loss
// risk with the plan's own analyzer (sqlutil.Analyze). Presentation-only
// fields (Group) and volatile ones (ApproxRows) are never compared.

import (
	"sort"
	"strings"

	"github.com/ArmornetIO/dbmgr/sqlutil"
)

// ChangeClass classifies one table's diff state.
type ChangeClass string

const (
	ChangeDifferent  ChangeClass = "different"
	ChangeSourceOnly ChangeClass = "source_only"
	ChangeTargetOnly ChangeClass = "target_only"
	ChangeIdentical  ChangeClass = "identical"
)

// ObjectDiff is the diff result for one table (matched by name).
type ObjectDiff struct {
	Name      string      `json:"name"`
	Class     ChangeClass `json:"class"`
	SourceDDL string      `json:"sourceDdl"` // "" when absent on that side
	TargetDDL string      `json:"targetDdl"`
	AlterSQL  []string    `json:"alterSql"` // statements reconciling target → source
	DataLoss  bool        `json:"dataLoss"`
	Warnings  []string    `json:"warnings"` // sqlutil.Analyze findings on AlterSQL

	ColumnsAdded   []string `json:"columnsAdded"`
	ColumnsRemoved []string `json:"columnsRemoved"`
	ColumnsChanged []string `json:"columnsChanged"`
}

// Diff is the full comparison of two ERDs.
type Diff struct {
	Objects []ObjectDiff        `json:"objects"` // sorted by Name
	Summary map[ChangeClass]int `json:"summary"`
}

// Compare compares source against target and returns one ObjectDiff per table
// name present on either side, sorted by name. AlterSQL always reconciles the
// target toward the source. Output is deterministic for identical inputs.
// Columns match by name, never position, and ApproxRows is never compared.
func Compare(source, target *ERD) *Diff {
	srcTables := erdTableMap(source)
	tgtTables := erdTableMap(target)
	srcFKs := erdFKsByTable(source)
	tgtFKs := erdFKsByTable(target)

	names := map[string]bool{}
	for n := range srcTables {
		names[n] = true
	}
	for n := range tgtTables {
		names[n] = true
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)

	diff := &Diff{Summary: map[ChangeClass]int{}}
	for _, name := range sorted {
		st, tt := srcTables[name], tgtTables[name]
		var od ObjectDiff
		switch {
		case st != nil && tt == nil:
			od = ObjectDiff{
				Name:      name,
				Class:     ChangeSourceOnly,
				SourceDDL: st.DDL(),
				AlterSQL:  st.ddlStatements(),
			}
		case st == nil && tt != nil:
			od = ObjectDiff{
				Name:      name,
				Class:     ChangeTargetOnly,
				TargetDDL: tt.DDL(),
				AlterSQL:  []string{"DROP TABLE " + name + ";"},
			}
		default:
			od = erdDiffTable(st, tt, srcFKs[name], tgtFKs[name])
		}
		if len(od.AlterSQL) > 0 {
			od.DataLoss, od.Warnings = erdClassifyAlter(od.AlterSQL)
		}
		diff.Objects = append(diff.Objects, od)
		diff.Summary[od.Class]++
	}
	return diff
}

// erdDiffTable compares one table present on both sides and synthesizes the
// ALTER statements that make the target match the source.
func erdDiffTable(src, tgt *Table, srcFKs, tgtFKs []ForeignKey) ObjectDiff {
	od := ObjectDiff{Name: src.Name, SourceDDL: src.DDL(), TargetDDL: tgt.DDL()}
	srcCols := erdColumnMap(src)
	tgtCols := erdColumnMap(tgt)
	var alter []string

	// Removed columns (in target, not in source) — dropped first so the
	// statement order reads target → source.
	for _, name := range erdSortedKeys(tgtCols) {
		if _, ok := srcCols[name]; !ok {
			od.ColumnsRemoved = append(od.ColumnsRemoved, name)
			alter = append(alter, "ALTER TABLE "+src.Name+" DROP COLUMN "+name+";")
		}
	}

	// Added columns (in source, not in target).
	for _, name := range erdSortedKeys(srcCols) {
		if _, ok := tgtCols[name]; !ok {
			od.ColumnsAdded = append(od.ColumnsAdded, name)
			alter = append(alter, erdAddColumnSQL(src.Name, *srcCols[name]))
		}
	}

	// Changed columns — Type, Nullable, Default, PK, Unique, FK target.
	for _, name := range erdSortedKeys(srcCols) {
		sc, ok1 := srcCols[name]
		tc, ok2 := tgtCols[name]
		if !ok1 || !ok2 {
			continue
		}
		changed := false
		if sc.Type != tc.Type {
			changed = true
			stmt := "ALTER TABLE " + src.Name + " ALTER COLUMN " + name + " TYPE " + sc.Type
			if !erdTrivialTypeChange(tc.Type, sc.Type) {
				stmt += " /* verify cast */"
			}
			alter = append(alter, stmt+";")
		}
		if sc.Nullable != tc.Nullable {
			changed = true
			if sc.Nullable {
				alter = append(alter, "ALTER TABLE "+src.Name+" ALTER COLUMN "+name+" DROP NOT NULL;")
			} else {
				alter = append(alter, "ALTER TABLE "+src.Name+" ALTER COLUMN "+name+" SET NOT NULL;")
			}
		}
		if erdNormalizeDefault(sc.Default) != erdNormalizeDefault(tc.Default) {
			changed = true
			if sc.Default == nil {
				alter = append(alter, "ALTER TABLE "+src.Name+" ALTER COLUMN "+name+" DROP DEFAULT;")
			} else {
				alter = append(alter, "ALTER TABLE "+src.Name+" ALTER COLUMN "+name+" SET DEFAULT "+*sc.Default+";")
			}
		}
		if sc.Unique != tc.Unique {
			changed = true
			cname := src.Name + "_" + name + "_key"
			if sc.Unique {
				alter = append(alter, "ALTER TABLE "+src.Name+" ADD CONSTRAINT "+cname+" UNIQUE ("+name+");")
			} else {
				alter = append(alter, "ALTER TABLE "+src.Name+" DROP CONSTRAINT "+cname+";")
			}
		}
		// PK membership and FK target changes mark the column; the
		// reconciling statements come from the PK/FK stages below.
		if sc.PK != tc.PK || erdDeref(sc.FK) != erdDeref(tc.FK) {
			changed = true
		}
		if changed {
			od.ColumnsChanged = append(od.ColumnsChanged, name)
		}
	}

	// Primary key (column order is significant).
	if strings.Join(src.PrimaryKey, ",") != strings.Join(tgt.PrimaryKey, ",") {
		if len(tgt.PrimaryKey) > 0 {
			alter = append(alter, "ALTER TABLE "+src.Name+" DROP CONSTRAINT "+src.Name+"_pkey;")
		}
		if len(src.PrimaryKey) > 0 {
			alter = append(alter, "ALTER TABLE "+src.Name+" ADD PRIMARY KEY ("+strings.Join(src.PrimaryKey, ", ")+");")
		}
	}

	// Indexes, matched by name; a definition change is a drop + recreate.
	srcIdx := erdIndexMap(src)
	tgtIdx := erdIndexMap(tgt)
	for _, name := range erdSortedKeys(tgtIdx) {
		si, ok := srcIdx[name]
		if ok && *si == *tgtIdx[name] {
			continue
		}
		alter = append(alter, "DROP INDEX "+name+";")
	}
	for _, name := range erdSortedKeys(srcIdx) {
		ti, ok := tgtIdx[name]
		if ok && *ti == *srcIdx[name] {
			continue
		}
		alter = append(alter, erdCreateIndexSQL(src.Name, *srcIdx[name]))
	}

	// CHECK constraints, matched by name; an expression change is drop + add.
	srcChk := erdCheckMap(src)
	tgtChk := erdCheckMap(tgt)
	for _, name := range erdSortedKeys(tgtChk) {
		if sc, ok := srcChk[name]; ok && sc.Expression == tgtChk[name].Expression {
			continue
		}
		alter = append(alter, "ALTER TABLE "+src.Name+" DROP CONSTRAINT "+name+";")
	}
	for _, name := range erdSortedKeys(srcChk) {
		if tc, ok := tgtChk[name]; ok && tc.Expression == srcChk[name].Expression {
			continue
		}
		alter = append(alter, "ALTER TABLE "+src.Name+" ADD CONSTRAINT "+name+" CHECK ("+srcChk[name].Expression+");")
	}

	// Foreign keys, matched by content (constraint names may differ between
	// databases); OnDelete participates in the identity.
	srcFK := erdFKContentMap(srcFKs)
	tgtFK := erdFKContentMap(tgtFKs)
	for _, key := range erdSortedKeys(tgtFK) {
		if _, ok := srcFK[key]; ok {
			continue
		}
		fk := tgtFK[key]
		alter = append(alter, "ALTER TABLE "+src.Name+" DROP CONSTRAINT "+fk.ID+";")
	}
	for _, key := range erdSortedKeys(srcFK) {
		if _, ok := tgtFK[key]; ok {
			continue
		}
		alter = append(alter, erdAddFKSQL(srcFK[key]))
	}

	od.AlterSQL = alter
	if len(alter) > 0 {
		od.Class = ChangeDifferent
	} else {
		od.Class = ChangeIdentical
	}
	return od
}

// erdClassifyAlter runs the plan's analyzer over the reconciliation statements.
func erdClassifyAlter(alter []string) (dataLoss bool, warnings []string) {
	for _, f := range sqlutil.Analyze(0, strings.Join(alter, "\n")) {
		dataLoss = dataLoss || f.LosesData()
		warnings = append(warnings, f.Message)
	}
	return dataLoss, warnings
}

func erdAddColumnSQL(table string, c Column) string {
	stmt := "ALTER TABLE " + table + " ADD COLUMN " + c.Name + " " + c.Type
	if !c.Nullable {
		stmt += " NOT NULL"
	}
	if c.Default != nil {
		stmt += " DEFAULT " + *c.Default
	}
	return stmt + ";"
}

func erdCreateIndexSQL(table string, ix Index) string {
	unique := ""
	if ix.Unique {
		unique = "UNIQUE "
	}
	return "CREATE " + unique + "INDEX " + ix.Name + " ON " + table + " USING " + ix.Method + " " + ix.keyDef() + ";"
}

func erdAddFKSQL(fk ForeignKey) string {
	stmt := "ALTER TABLE " + fk.FromTable + " ADD CONSTRAINT " + fk.ID +
		" FOREIGN KEY (" + strings.Join(fk.FromColumns, ", ") + ")" +
		" REFERENCES " + fk.ToTable + " (" + strings.Join(fk.ToColumns, ", ") + ")"
	if fk.OnDelete != "" && fk.OnDelete != "NO ACTION" {
		stmt += " ON DELETE " + fk.OnDelete
	}
	return stmt + ";"
}

// erdTrivialTypeChange reports whether a cast between the two display types is
// safe enough to skip the "verify cast" reminder — same base type (e.g. a
// varchar length change) or a known lossless widening.
func erdTrivialTypeChange(from, to string) bool {
	base := func(s string) string {
		if i := strings.IndexByte(s, '('); i >= 0 {
			return s[:i]
		}
		return s
	}
	f, t := base(from), base(to)
	if f == t {
		return true
	}
	switch f + "→" + t {
	case "varchar→text", "text→varchar",
		"smallint→integer", "smallint→bigint", "integer→bigint",
		"real→double precision", "timestamp→timestamptz":
		return true
	}
	return false
}

// erdNormalizeDefault canonicalizes a column default for comparison — strips
// trailing ::casts, whitespace, and one redundant outer paren pair.
func erdNormalizeDefault(def *string) string {
	if def == nil {
		return ""
	}
	d := strings.TrimSpace(erdCastRe.ReplaceAllString(*def, ""))
	if strings.HasPrefix(d, "(") && strings.HasSuffix(d, ")") {
		d = strings.TrimSpace(d[1 : len(d)-1])
	}
	return d
}

func erdDeref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func erdTableMap(e *ERD) map[string]*Table {
	out := map[string]*Table{}
	for i := range e.Tables {
		out[e.Tables[i].Name] = &e.Tables[i]
	}
	return out
}

func erdColumnMap(t *Table) map[string]*Column {
	out := map[string]*Column{}
	for i := range t.Columns {
		out[t.Columns[i].Name] = &t.Columns[i]
	}
	return out
}

func erdIndexMap(t *Table) map[string]*Index {
	out := map[string]*Index{}
	for i := range t.Indexes {
		out[t.Indexes[i].Name] = &t.Indexes[i]
	}
	return out
}

func erdCheckMap(t *Table) map[string]*Check {
	out := map[string]*Check{}
	for i := range t.Checks {
		out[t.Checks[i].Name] = &t.Checks[i]
	}
	return out
}

func erdFKsByTable(e *ERD) map[string][]ForeignKey {
	out := map[string][]ForeignKey{}
	for _, fk := range e.ForeignKeys {
		out[fk.FromTable] = append(out[fk.FromTable], fk)
	}
	return out
}

// erdFKContentMap keys FKs by their structural identity, not constraint name.
func erdFKContentMap(fks []ForeignKey) map[string]ForeignKey {
	out := map[string]ForeignKey{}
	for _, fk := range fks {
		key := strings.Join(fk.FromColumns, ",") + "->" + fk.ToTable +
			"(" + strings.Join(fk.ToColumns, ",") + ") ON DELETE " + fk.OnDelete
		out[key] = fk
	}
	return out
}

func erdSortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
