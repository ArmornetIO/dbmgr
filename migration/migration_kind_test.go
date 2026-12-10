package migration

import "testing"

func TestParseMigrationKind(t *testing.T) {
	tests := []struct {
		name    string
		header  string
		want    Kind
		wantErr bool
	}{
		{
			name:   "absent defaults to schema",
			header: "-- @migration sequence=1 name=foo schema_major=1 tables=t\n\nCREATE TABLE t ();",
			want:   KindSchema,
		},
		{
			name:   "explicit index",
			header: "-- @migration sequence=1 name=foo schema_major=1 kind=index tables=t\n\nCREATE INDEX CONCURRENTLY i ON t (a);",
			want:   KindIndex,
		},
		{
			name:   "explicit schema",
			header: "-- @migration sequence=1 name=foo schema_major=1 kind=schema tables=t\n",
			want:   KindSchema,
		},
		{
			name:    "unknown kind is rejected rather than silently defaulted",
			header:  "-- @migration sequence=1 name=foo schema_major=1 kind=wat tables=t\n",
			wantErr: true,
		},
		{
			name:   "no header at all defaults to schema",
			header: "CREATE TABLE t ();",
			want:   KindSchema,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseKind([]byte(tc.header))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got kind %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("kind = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMigrationKindNormalize(t *testing.T) {
	if got := Kind("").Normalize(); got != KindSchema {
		t.Errorf("zero value normalized to %q, want %q", got, KindSchema)
	}
	if got := KindIndex.Normalize(); got != KindIndex {
		t.Errorf("index normalized to %q, want %q", got, KindIndex)
	}
}

// The no-transaction exemption is granted on the strength of this validation,
// so it has to actually hold the line.
func TestValidateIndexMigration(t *testing.T) {
	tests := []struct {
		name    string
		sql     string
		wantErr bool
	}{
		{
			name: "create index concurrently",
			sql:  "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_a ON t (a);",
		},
		{
			name: "unique index concurrently",
			sql:  "CREATE UNIQUE INDEX CONCURRENTLY idx_a ON t (a);",
		},
		{
			name: "drop index concurrently",
			sql:  "DROP INDEX CONCURRENTLY IF EXISTS idx_a;",
		},
		{
			name: "multiple index statements",
			sql:  "CREATE INDEX CONCURRENTLY idx_a ON t (a);\nCREATE INDEX CONCURRENTLY idx_b ON t (b);",
		},
		{
			name:    "index build without CONCURRENTLY has no reason to leave the transaction",
			sql:     "CREATE INDEX idx_a ON t (a);",
			wantErr: true,
		},
		{
			name:    "ALTER TABLE smuggled in alongside an index",
			sql:     "CREATE INDEX CONCURRENTLY idx_a ON t (a);\nALTER TABLE t ADD COLUMN b INT;",
			wantErr: true,
		},
		{
			name:    "arbitrary DDL rejected outright",
			sql:     "DROP TABLE t;",
			wantErr: true,
		},
		{
			name:    "DML rejected outright",
			sql:     "UPDATE t SET a = 1;",
			wantErr: true,
		},
		{
			name:    "empty",
			sql:     "",
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateIndex(tc.sql)
			if tc.wantErr && err == nil {
				t.Fatal("expected error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
