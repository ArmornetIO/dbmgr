package ledger

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/ArmornetIO/dbmgr/migration"
)

func mig(seq int, checksum string) migration.Migration {
	return migration.Migration{Sequence: seq, Name: "m" + strconv.Itoa(seq), Checksum: checksum}
}

// baselineOf builds the baseline a squash of chain would produce at seq.
func baselineOf(seq int, chain ...migration.Migration) migration.Migration {
	sums := map[int]string{}
	var replaces []int
	for _, m := range chain {
		sums[m.Sequence] = m.Checksum
		replaces = append(replaces, m.Sequence)
	}
	return migration.Migration{Sequence: seq, Name: "baseline", Checksum: "base" + strconv.Itoa(seq),
		Replaces: replaces, ReplacesHash: migration.ReplacesHash(sums, replaces)}
}

func appliedOf(ms ...migration.Migration) []migration.AppliedRecord {
	out := make([]migration.AppliedRecord, len(ms))
	for i, m := range ms {
		out[i] = mkApplied(m.Sequence, m.Name, m.Checksum, "ci")
	}
	return out
}

func states(entries []Entry) map[int]State {
	out := map[int]State{}
	for _, e := range entries {
		out[e.Sequence] = e.State
	}
	return out
}

func TestReconcile(t *testing.T) {
	m1, m2, m4 := mig(1, "a"), mig(2, "b"), mig(4, "d")
	m6, m7 := mig(6, "f"), mig(7, "g")
	b5 := baselineOf(5, m1, m2, m4) // squash of 1,2,4 (3 never existed)
	b8 := baselineOf(8, b5, m6, m7) // second squash: the first baseline and its successors

	tests := []struct {
		name       string
		registered []migration.Migration
		applied    []migration.AppliedRecord
		want       map[int]State
		detail     string // substring of the baseline entry's Detail
	}{
		{
			name:       "no baseline: applied, pending, drift, orphan",
			registered: []migration.Migration{m1, m2, m4},
			applied:    append(appliedOf(m1, mig(2, "edited")), mkApplied(9, "gone", "z", "ci")),
			want:       map[int]State{1: StateApplied, 2: StateChecksumDrift, 4: StatePending, 9: StateOrphanApplied},
		},
		{
			name:       "fresh database runs the baseline",
			registered: []migration.Migration{b5, m6},
			want:       map[int]State{5: StatePending, 6: StatePending},
		},
		{
			name:       "database that ran the chain adopts",
			registered: []migration.Migration{b5, m6},
			applied:    appliedOf(m1, m2, m4),
			want:       map[int]State{1: StateSuperseded, 2: StateSuperseded, 4: StateSuperseded, 5: StateAdoptable, 6: StatePending},
		},
		{
			name:       "missing replaced migration is behind",
			registered: []migration.Migration{b5},
			applied:    appliedOf(m1, m2),
			want:       map[int]State{1: StateSuperseded, 2: StateSuperseded, 5: StateBehind},
			detail:     "migration 4 is not applied; apply through 4",
		},
		{
			name:       "edited replaced migration is behind",
			registered: []migration.Migration{b5},
			applied:    appliedOf(m1, mig(2, "edited"), m4),
			want:       map[int]State{1: StateSuperseded, 2: StateSuperseded, 4: StateSuperseded, 5: StateBehind},
			detail:     "applied checksums of 1-2,4 differ",
		},
		{
			name:       "adopted baseline is applied and its history superseded",
			registered: []migration.Migration{b5, m6},
			applied:    appliedOf(m1, m2, m4, b5, m6),
			want:       map[int]State{1: StateSuperseded, 2: StateSuperseded, 4: StateSuperseded, 5: StateApplied, 6: StateApplied},
		},
		{
			name:       "orphan above the baseline stays an orphan",
			registered: []migration.Migration{b5},
			applied:    append(appliedOf(b5), mkApplied(9, "gone", "z", "ci")),
			want:       map[int]State{5: StateApplied, 9: StateOrphanApplied},
		},
		{
			name:       "stacked: adopted first squash adopts the second",
			registered: []migration.Migration{b8},
			applied:    appliedOf(m1, m2, m4, b5, m6, m7),
			want:       map[int]State{1: StateSuperseded, 2: StateSuperseded, 4: StateSuperseded, 5: StateSuperseded, 6: StateSuperseded, 7: StateSuperseded, 8: StateAdoptable},
		},
		{
			name:       "stacked: first baseline executed fresh adopts the second",
			registered: []migration.Migration{b8},
			applied:    appliedOf(b5, m6, m7),
			want:       map[int]State{5: StateSuperseded, 6: StateSuperseded, 7: StateSuperseded, 8: StateAdoptable},
		},
		{
			name:       "stacked: two squashes behind is refused",
			registered: []migration.Migration{b8},
			applied:    appliedOf(m1, m2, m4),
			want:       map[int]State{1: StateSuperseded, 2: StateSuperseded, 4: StateSuperseded, 8: StateBehind},
			detail:     "migration 5 is not applied; apply through 7",
		},
		{
			name:       "stacked: fresh database runs only the newest baseline",
			registered: []migration.Migration{b8},
			want:       map[int]State{8: StatePending},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			entries := Reconcile(tc.registered, tc.applied, nil)
			got := states(entries)
			if len(got) != len(tc.want) {
				t.Fatalf("states = %v, want %v", got, tc.want)
			}
			for seq, want := range tc.want {
				if got[seq] != want {
					t.Errorf("sequence %d: %s, want %s", seq, got[seq], want)
				}
			}
			for _, e := range entries {
				if _, err := RuleFor(e.State); err != nil {
					t.Errorf("Reconcile produced a state with no rule: %v", err)
				}
				if tc.detail != "" && e.State == StateBehind && !strings.Contains(e.Detail, tc.detail) {
					t.Errorf("detail = %q, want it to contain %q", e.Detail, tc.detail)
				}
			}
		})
	}
}

func TestRuleForUnknownStateFailsClosed(t *testing.T) {
	rule, err := RuleFor("teleported")
	if err == nil {
		t.Fatal("unknown state returned no error")
	}
	if !rule.BlocksApply || rule.Pending {
		t.Errorf("unknown state rule = %+v, want it to block apply and not count as pending", rule)
	}
}

// Every caller derives from Reconcile, so they cannot disagree.
func TestCallersAgreeWithReconcile(t *testing.T) {
	m1, m2, m4, m6 := mig(1, "a"), mig(2, "b"), mig(4, "d"), mig(6, "f")
	b5 := baselineOf(5, m1, m2, m4)

	t.Run("pending includes an adoptable baseline", func(t *testing.T) {
		reg := &migration.Registry{}
		reg.Register(b5)
		reg.Register(m6)
		var got []int
		for _, m := range Pending(reg, appliedOf(m1, m2, m4)) {
			got = append(got, m.Sequence)
		}
		if len(got) != 2 || got[0] != 5 || got[1] != 6 {
			t.Errorf("Pending = %v, want [5 6]", got)
		}
	})

	t.Run("verify refuses behind with the sentinel", func(t *testing.T) {
		err := Verify(Reconcile([]migration.Migration{b5}, appliedOf(m1), nil))
		if !errors.Is(err, ErrBaselineBehind) {
			t.Fatalf("err = %v, want ErrBaselineBehind", err)
		}
		if !strings.Contains(err.Error(), "migration 2 is not applied; apply through 4 on the previous release first") {
			t.Errorf("message does not say what to do: %v", err)
		}
	})

	t.Run("verify accepts superseded history", func(t *testing.T) {
		if err := Verify(Reconcile([]migration.Migration{b5}, appliedOf(m1, m2, m4, b5), nil)); err != nil {
			t.Errorf("verify on an adopted ledger: %v", err)
		}
	})

	t.Run("verify keeps today's messages", func(t *testing.T) {
		err := Verify(Reconcile([]migration.Migration{m1}, appliedOf(mig(1, "edited")), nil))
		if err == nil || !strings.Contains(err.Error(), "migration was edited after apply") {
			t.Errorf("checksum drift: %v", err)
		}
		err = Verify(Reconcile([]migration.Migration{m1}, appliedOf(m1, m2), nil))
		if err == nil || !strings.Contains(err.Error(), "was a migration removed?") {
			t.Errorf("orphan: %v", err)
		}
	})
}
