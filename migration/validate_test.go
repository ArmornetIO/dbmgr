package migration

import (
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// header builds a minimal valid migration file body for the given sequence.
func header(seq int, name string) []byte {
	return []byte("-- @migration sequence=" +
		itoa(seq) + " name=" + name + " schema_major=1 tables=t\nSELECT 1;\n")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// regWith builds a registry that has registered exactly the given file contents.
func regWith(contents ...[]byte) *Registry {
	r := &Registry{}
	for i, c := range contents {
		r.Register(Migration{
			Sequence: 1000 + i, // unique synthetic sequences; Register panics on dup
			Name:     "reg" + itoa(i),
			Type:     TypeSQL,
			Checksum: ComputeChecksum(c),
			Content:  c,
		})
	}
	return r
}

// ── Sequence collision — the case the frontend must be able to report ───────────

func TestDetectConflicts_FlagsSequenceCollision(t *testing.T) {
	a := header(42, "first")
	b := header(42, "second") // same sequence, different content
	fsys := fstest.MapFS{
		"m/0042_first.sql":  {Data: a},
		"m/0042_second.sql": {Data: b},
	}
	conflicts, err := DetectConflicts(regWith(a, b), fsys, "m")
	if err != nil {
		t.Fatalf("DetectConflicts: %v", err)
	}

	var got *RegistryConflict
	for i := range conflicts {
		if conflicts[i].Kind == ConflictCollision {
			got = &conflicts[i]
		}
	}
	if got == nil {
		t.Fatalf("expected a sequence_collision conflict, got: %+v", conflicts)
	}
	if got.Sequence != 42 {
		t.Errorf("collision sequence = %d, want 42", got.Sequence)
	}
	// Both offending files must be named so the UI can point at them.
	if len(got.Files) != 2 ||
		!slices.Contains(got.Files, "0042_first.sql") || !slices.Contains(got.Files, "0042_second.sql") {
		t.Errorf("collision Files = %v, want both 0042_first.sql and 0042_second.sql", got.Files)
	}
}

// ── Orphan — a file no register embeds ──────────────────────────────────────────

func TestDetectConflicts_FlagsOrphan(t *testing.T) {
	registered := header(10, "kept")
	orphan := header(11, "orphan")
	fsys := fstest.MapFS{
		"m/0010_kept.sql":   {Data: registered},
		"m/0011_orphan.sql": {Data: orphan},
	}
	// Only the first file is registered; the second is an orphan.
	conflicts, err := DetectConflicts(regWith(registered), fsys, "m")
	if err != nil {
		t.Fatalf("DetectConflicts: %v", err)
	}
	if len(conflicts) != 1 || conflicts[0].Kind != ConflictOrphan {
		t.Fatalf("expected exactly one orphan conflict, got: %+v", conflicts)
	}
	if conflicts[0].Sequence != 11 || !slices.Contains(conflicts[0].Files, "0011_orphan.sql") {
		t.Errorf("orphan conflict = %+v, want sequence 11 / 0011_orphan.sql", conflicts[0])
	}
}

// ── Malformed header ────────────────────────────────────────────────────────────

func TestDetectConflicts_FlagsMalformedHeader(t *testing.T) {
	bad := []byte("-- no migration header here\nSELECT 1;\n")
	fsys := fstest.MapFS{"m/0001_bad.sql": {Data: bad}}
	conflicts, err := DetectConflicts(regWith(bad), fsys, "m")
	if err != nil {
		t.Fatalf("DetectConflicts: %v", err)
	}
	if len(conflicts) != 1 || conflicts[0].Kind != ConflictMalformed {
		t.Fatalf("expected one malformed_header conflict, got: %+v", conflicts)
	}
}

// ── Clean fixture — no false positives ──────────────────────────────────────────

func TestDetectConflicts_CleanFixture(t *testing.T) {
	a := header(1, "a")
	b := header(2, "b")
	fsys := fstest.MapFS{
		"m/0001_a.sql": {Data: a},
		"m/0002_b.sql": {Data: b},
	}
	conflicts, err := DetectConflicts(regWith(a, b), fsys, "m")
	if err != nil {
		t.Fatalf("DetectConflicts: %v", err)
	}
	if len(conflicts) != 0 {
		t.Fatalf("expected no conflicts on a clean fixture, got: %+v", conflicts)
	}
}

// ── ValidateRegistry surfaces the same problems as a hard error ─────────────────

func TestValidateRegistry_DetectsOrphansAgainstEmptyRegistry(t *testing.T) {
	// Migration files on disk against an empty registry → every file is an orphan.
	fsys := fstest.MapFS{
		"migrations/0001_a.sql": {Data: header(1, "a")},
		"migrations/0002_b.sql": {Data: header(2, "b")},
	}
	err := ValidateRegistry(&Registry{}, fsys, "migrations")
	if err == nil {
		t.Fatal("expected validation to fail against an empty registry, got nil")
	}
	if !strings.Contains(err.Error(), "orphan") {
		t.Fatalf("expected an orphan error, got: %v", err)
	}
}

// ── Baseline shape — what Reconcile's "below the baseline" relies on ────────────

func TestBaselineConflicts(t *testing.T) {
	m1, m2, m6 := mig(1, "a"), mig(2, "b"), mig(6, "f")
	b5 := baselineOf(5, m1, m2)
	b7 := baselineOf(7, b5, m6)
	selfReaching := baselineOf(5, m1, m2, mig(5, "e"))

	tests := []struct {
		name string
		all  []Migration
		want int
		why  string
	}{
		{"baseline first is clean", []Migration{b5, m6}, 0, ""},
		{"no baseline is clean", []Migration{m1, m2}, 0, ""},
		{"restored file below the baseline", []Migration{m1, b5, m6}, 1, "below the baseline"},
		{"two baselines", []Migration{b5, m6, b7}, 1, "second squash baseline"},
		{"replaces reaches itself", []Migration{selfReaching}, 1, "at or above"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := baselineConflicts(tc.all)
			if len(got) != tc.want {
				t.Fatalf("conflicts = %+v, want %d", got, tc.want)
			}
			for _, c := range got {
				if c.Kind != ConflictBaseline || !strings.Contains(c.Detail, tc.why) {
					t.Errorf("conflict %+v, want kind %q mentioning %q", c, ConflictBaseline, tc.why)
				}
			}
		})
	}
}

func mig(seq int, checksum string) Migration {
	return Migration{Sequence: seq, Name: "m" + itoa(seq), Checksum: checksum}
}

// baselineOf builds the baseline a squash of chain would produce at seq.
func baselineOf(seq int, chain ...Migration) Migration {
	sums := map[int]string{}
	var replaces []int
	for _, m := range chain {
		sums[m.Sequence] = m.Checksum
		replaces = append(replaces, m.Sequence)
	}
	return Migration{Sequence: seq, Name: "baseline", Checksum: "base" + itoa(seq),
		Replaces: replaces, ReplacesHash: ReplacesHash(sums, replaces)}
}
