package erd

import "testing"

// The column list ends at its own closing parenthesis. Read greedily to the
// last one, a partial index's predicate became part of its columns, and a
// partial unique index looked like a table's natural key.
func TestParseIndexDef(t *testing.T) {
	for def, want := range map[string]Index{
		"CREATE UNIQUE INDEX t_pkey ON public.t USING btree (id)": {Method: "btree", Columns: "id"},
		"CREATE INDEX i ON public.t USING hash (org_id, domain)":  {Method: "hash", Columns: "org_id, domain"},
		"CREATE UNIQUE INDEX one_live ON public.rotation_runs USING btree (org_id, subject_index) WHERE (state = ANY (ARRAY['running'::text, 'held'::text]))": {
			Method: "btree", Columns: "org_id, subject_index", Where: "(state = ANY (ARRAY['running'::text, 'held'::text]))"},
		"CREATE INDEX lower_name ON public.t USING btree (lower(name), id) INCLUDE (x)": {Method: "btree", Columns: "lower(name), id"},
	} {
		var got Index
		got.Method, got.Columns, got.Where = parseIndexDef(def)
		if got != want {
			t.Errorf("parseIndexDef(%q) = %+v, want %+v", def, got, want)
		}
	}
}

// A partial index survives a capture and is recreated partial: captures keep
// the form they always stored, and DDL carries the predicate.
func TestPartialIndexRoundTripsThroughCaptureAndDDL(t *testing.T) {
	ix := Index{Name: "one_live", Unique: true, Method: "btree", Columns: "org_id, subject_index", Where: "(state = 'running'::text)"}
	if got := ix.storedColumns(); got != "org_id, subject_index) WHERE (state = 'running'::text" {
		t.Fatalf("stored = %q, want the pre-Where form", got)
	}
	var back Index
	back.Name, back.Unique = ix.Name, ix.Unique
	back.Method, back.Columns, back.Where = parseIndexDef(" USING btree (" + ix.storedColumns() + ")")
	if back != ix {
		t.Fatalf("round trip = %+v, want %+v", back, ix)
	}
	if got, want := erdCreateIndexSQL("rotation_runs", ix), "CREATE UNIQUE INDEX one_live ON rotation_runs USING btree (org_id, subject_index) WHERE (state = 'running'::text);"; got != want {
		t.Fatalf("DDL = %q, want %q", got, want)
	}
}
