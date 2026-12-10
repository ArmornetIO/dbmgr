package erd

// TypeScript emitter for the introspected ERD — writes the erd-data.ts module
// consumed by the showcase ERD diagram view. The interfaces here and
// the ones in erd-data.ts are the same contract; change them together.

import (
	"encoding/json"
	"fmt"
	"io"
)

const erdTSHeader = `// ── erd-data.ts — introspected database schema ──────────────────────────────
// GENERATED FILE, DO NOT EDIT. Regenerate against a live database with
// ` + "`dbmgr erd --out <path>`" + `.
// Source: pg_catalog + pg_indexes + pg_stat_user_tables.
// Schema %q · %d tables · %d foreign keys.

export interface ErdColumn {
	name: string;
	type: string;
	pk: boolean;
	/** FK target as "table.column", if this column references another table. */
	fk: string | null;
	unique: boolean;
	nullable: boolean;
	default: string | null;
}

export interface ErdIndex {
	name: string;
	unique: boolean;
	method: string;
	columns: string;
}

export interface ErdCheck {
	name: string;
	/** Bare CHECK predicate, without the leading "CHECK" keyword. */
	expression: string;
}

export interface ErdTable {
	name: string;
	group: string;
	columns: ErdColumn[];
	primaryKey: string[];
	indexes: ErdIndex[];
	checks: ErdCheck[];
	approxRows: number;
}

export interface ErdForeignKey {
	id: string;
	fromTable: string;
	fromColumns: string[];
	toTable: string;
	toColumns: string[];
	onDelete: string;
}

export interface ErdGroup {
	label: string;
	color: string;
}

`

// WriteTypeScript emits the ERD as the erd-data.ts module.
func (e *ERD) WriteTypeScript(w io.Writer) error {
	if _, err := fmt.Fprintf(w, erdTSHeader, e.Schema, len(e.Tables), len(e.ForeignKeys)); err != nil {
		return err
	}
	if err := erdTSConst(w, "ERD_GROUPS", "Record<string, ErdGroup>", e.Groups); err != nil {
		return err
	}
	if err := erdTSConst(w, "ERD_TABLES", "ErdTable[]", e.Tables); err != nil {
		return err
	}
	return erdTSConst(w, "ERD_FOREIGN_KEYS", "ErdForeignKey[]", e.ForeignKeys)
}

func erdTSConst(w io.Writer, name, tsType string, v any) error {
	data, err := json.MarshalIndent(v, "", "\t")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "export const %s: %s = %s;\n\n", name, tsType, data)
	return err
}

// WriteJSON emits the ERD as plain JSON (for tooling other than the UI).
func (e *ERD) WriteJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "\t")
	return enc.Encode(e)
}
