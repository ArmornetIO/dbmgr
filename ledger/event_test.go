package ledger

import (
	"testing"
	"time"

	"github.com/ArmornetIO/dbmgr/migration"
)

// mkApplied builds an AppliedRecord with a well-formed compound ID.
func mkApplied(seq int, name, checksum, appliedBy string) migration.AppliedRecord {
	return migration.AppliedRecord{
		ID:        migration.EncodeID(1, seq, "01TESTULID0000000000000000", "abc1234"),
		Name:      name,
		Type:      migration.TypeSQL,
		Checksum:  checksum,
		AppliedBy: appliedBy,
	}
}

func TestMergeStatusClassification(t *testing.T) {
	registered := []migration.Migration{
		{Sequence: 1, Name: "one", Checksum: "aaa", RollbackSQL: "DROP TABLE one;"},
		{Sequence: 2, Name: "two", Checksum: "bbb"},
		{Sequence: 3, Name: "three", Checksum: "ccc"},
		{Sequence: 5, Name: "five", Checksum: "eee", Content: []byte("-- @migration sequence=5 name=five schema_major=1\n-- @rollback: not-possible\nSELECT 1;")},
	}
	applied := []migration.AppliedRecord{
		mkApplied(1, "one", "aaa", "ci"),       // applied, checksums match
		mkApplied(2, "two", "DRIFTED", "ci"),   // applied, checksum differs
		mkApplied(4, "four", "ddd", "someone"), // applied, not registered
		mkApplied(5, "five", "eee", "dbmgr"),
	}
	events := []MigrationEvent{
		{ID: 1, Sequence: 1, Name: "one", Event: "apply", Actor: "ci", OccurredAt: time.Unix(100, 0)},
		{ID: 2, Sequence: 5, Name: "five", Event: "apply", Actor: "dbmgr", OccurredAt: time.Unix(200, 0)},
		{ID: 3, Sequence: 5, Name: "five", Event: "mark_reverted", Actor: "toner", Reason: "premature", OccurredAt: time.Unix(300, 0)},
	}

	entries := Reconcile(registered, applied, events)

	if len(entries) != 5 {
		t.Fatalf("got %d entries, want 5: %+v", len(entries), entries)
	}

	byrSeq := map[int]Entry{}
	for _, e := range entries {
		byrSeq[e.Sequence] = e
	}

	tests := []struct {
		seq       int
		state     State
		appliedBy string
	}{
		{1, StateApplied, "ci"},
		{2, StateChecksumDrift, "ci"},
		{3, StatePending, ""},
		{4, StateOrphanApplied, "someone"},
		{5, StateReverted, "dbmgr"}, // reverted wins over applied
	}
	for _, tc := range tests {
		e, ok := byrSeq[tc.seq]
		if !ok {
			t.Errorf("sequence %d missing from status", tc.seq)
			continue
		}
		if e.State != tc.state {
			t.Errorf("sequence %d: state = %q, want %q", tc.seq, e.State, tc.state)
		}
		if e.AppliedBy != tc.appliedBy {
			t.Errorf("sequence %d: applied_by = %q, want %q", tc.seq, e.AppliedBy, tc.appliedBy)
		}
	}

	// Drift entries surface the live (DB) checksum, not the registry's.
	if got := byrSeq[2].Checksum; got != "DRIFTED" {
		t.Errorf("drift entry checksum = %q, want the applied checksum", got)
	}

	// Rollback annotation metadata.
	if !byrSeq[1].HasRollback {
		t.Error("sequence 1 has an authored rollback; HasRollback = false")
	}
	if byrSeq[2].HasRollback {
		t.Error("sequence 2 has no rollback annotation; HasRollback = true")
	}
	if !byrSeq[5].RollbackNotPossible {
		t.Error("sequence 5 declares @rollback: not-possible; RollbackNotPossible = false")
	}

	// Events attach to their migration.
	if n := len(byrSeq[5].Events); n != 2 {
		t.Errorf("sequence 5 has %d events, want 2", n)
	}
	if n := len(byrSeq[3].Events); n != 0 {
		t.Errorf("pending sequence 3 has %d events, want 0", n)
	}
}

func TestMergeStatusOrdering(t *testing.T) {
	registered := []migration.Migration{
		{Sequence: 10, Name: "ten", Checksum: "j"},
		{Sequence: 30, Name: "thirty", Checksum: "l"},
	}
	applied := []migration.AppliedRecord{
		mkApplied(10, "ten", "j", "ci"),
		mkApplied(20, "twenty", "k", "ci"), // orphan between registered entries
	}

	entries := Reconcile(registered, applied, nil)

	want := []int{10, 20, 30}
	if len(entries) != len(want) {
		t.Fatalf("got %d entries, want %d", len(entries), len(want))
	}
	for i, seq := range want {
		if entries[i].Sequence != seq {
			t.Errorf("entries[%d].Sequence = %d, want %d (natural sequence order)", i, entries[i].Sequence, seq)
		}
	}
	// Pending (30) sits after applied rows at its numeric position.
	if entries[2].State != StatePending {
		t.Errorf("entries[2].State = %q, want pending", entries[2].State)
	}
}

func TestMergeStatusEmpty(t *testing.T) {
	if entries := Reconcile(nil, nil, nil); len(entries) != 0 {
		t.Fatalf("empty inputs produced %d entries", len(entries))
	}
}
