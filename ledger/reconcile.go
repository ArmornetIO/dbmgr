package ledger

import (
	"errors"
	"fmt"
	"sort"

	"github.com/ArmornetIO/dbmgr/migration"
)

// State is one sequence's verdict from comparing the registry against
// the ledger. Reconcile is the only producer.
type State string

const (
	StateApplied       State = "applied"
	StatePending       State = "pending"
	StateAdoptable     State = "adoptable"
	StateBehind        State = "behind"
	StateSuperseded    State = "superseded"
	StateChecksumDrift State = "checksum_drift"
	StateOrphanApplied State = "orphan_applied"
	StateReverted      State = "reverted"
)

// Rule is every decision a caller makes about one State. Callers read
// these flags and never compare states themselves.
type Rule struct {
	Pending     bool // not yet applied: Pending, gate and plan count it
	Adopt       bool // apply records it without running its SQL
	BlocksApply bool // apply refuses until an operator resolves it
	Drift       bool // drift.AgainstLedger reports it
}

// stateRules is every decision callers make about a state, so no caller
// compares states itself.
var stateRules = map[State]Rule{
	StateApplied:       {},
	StatePending:       {Pending: true},
	StateAdoptable:     {Pending: true, Adopt: true},
	StateBehind:        {Pending: true, BlocksApply: true, Drift: true},
	StateSuperseded:    {},
	StateChecksumDrift: {BlocksApply: true, Drift: true},
	StateOrphanApplied: {BlocksApply: true, Drift: true},
	StateReverted:      {Drift: true},
}

// failClosed is the rule an unknown state gets, so a caller that cannot
// return the error still refuses to apply over it.
var failClosed = Rule{BlocksApply: true, Drift: true}

// RuleFor returns s's rule. An unknown state gets a rule that blocks apply
// and reports drift, together with an error saying which state it was.
func RuleFor(s State) (Rule, error) {
	r, ok := stateRules[s]
	if !ok {
		return failClosed, fmt.Errorf("dbmgr: unknown ledger state %q", s)
	}
	return r, nil
}

// Summarize counts entries per state in a fixed order, so every surface prints
// the same line. The squash states appear only when present.
func Summarize(entries []Entry) string {
	counts := map[State]int{}
	for _, e := range entries {
		counts[e.State]++
	}
	s := fmt.Sprintf("%d applied, %d pending, %d reverted, %d checksum-drift, %d orphan",
		counts[StateApplied], counts[StatePending], counts[StateReverted],
		counts[StateChecksumDrift], counts[StateOrphanApplied])
	for _, st := range []State{StateAdoptable, StateBehind, StateSuperseded} {
		if n := counts[st]; n > 0 {
			s += fmt.Sprintf(", %d %s", n, st)
		}
	}
	return s
}

// ErrBaselineBehind means the database holds migrations below a pending
// baseline but not exactly the chain the baseline replaced, so it can neither
// adopt the baseline nor execute it over existing tables.
var ErrBaselineBehind = errors.New("dbmgr: database is behind the baseline")

// BehindError is ErrBaselineBehind for one entry, naming the baseline and
// why the database cannot adopt it.
func BehindError(e Entry) error {
	return fmt.Errorf("%w: baseline %d (%s): %s", ErrBaselineBehind, e.Sequence, e.Name, e.Detail)
}

// Verify returns the first verdict, in sequence order, that apply must
// refuse.
func Verify(ledger []Entry) error {
	for _, e := range ledger {
		if err := EntryProblem(e, false); err != nil {
			return err
		}
	}
	return nil
}

// EntryProblem describes e if it is a problem: one apply refuses, or, with
// includePending, one that is merely not applied yet. Nil otherwise.
func EntryProblem(e Entry, includePending bool) error {
	rule, err := RuleFor(e.State)
	if err != nil {
		return err
	}
	if !rule.BlocksApply && !(includePending && rule.Pending) {
		return nil
	}
	switch e.State {
	case StateChecksumDrift:
		return fmt.Errorf("checksum mismatch for migration %d (%s) — migration was edited after apply", e.Sequence, e.Name)
	case StateOrphanApplied:
		return fmt.Errorf("applied migration %d (%s) not found in registry — was a migration removed?", e.Sequence, e.Name)
	case StateBehind:
		return BehindError(e)
	case StatePending:
		return fmt.Errorf("migration %d (%s) registered but not applied", e.Sequence, e.Name)
	case StateAdoptable:
		return fmt.Errorf("baseline %d (%s) not yet adopted", e.Sequence, e.Name)
	default:
		return fmt.Errorf("migration %d (%s) is %s", e.Sequence, e.Name, e.State)
	}
}

// Reconcile is the one comparison of registered migrations against the
// ledger; Status, Pending, Drift, the runner and lock validation all read its
// verdicts. It does no I/O. Entries are sorted by sequence. Applied rows whose
// ID does not decode are skipped.
func Reconcile(registered []migration.Migration, applied []migration.AppliedRecord, events []MigrationEvent) []Entry {
	appliedBySeq := make(map[int]migration.AppliedRecord, len(applied))
	for _, a := range applied {
		_, seq, _, _, err := migration.DecodeID(a.ID)
		if err == nil {
			appliedBySeq[seq] = a
		}
	}

	eventsBySeq := make(map[int][]MigrationEvent)
	revertedSeqs := make(map[int]bool)
	for _, ev := range events {
		eventsBySeq[ev.Sequence] = append(eventsBySeq[ev.Sequence], ev)
		if ev.Event == "mark_reverted" {
			revertedSeqs[ev.Sequence] = true
		}
	}

	// ValidateRegistry guarantees at most one baseline and that it is the
	// lowest sequence, so "below the baseline" is a single comparison.
	baselineSeq := 0
	registeredSeqs := make(map[int]bool, len(registered))
	for _, m := range registered {
		registeredSeqs[m.Sequence] = true
		if m.IsBaseline() {
			baselineSeq = m.Sequence
		}
	}

	out := make([]Entry, 0, len(registered)+len(appliedBySeq))
	for _, m := range registered {
		entry := Entry{
			Sequence:    m.Sequence,
			Name:        m.Name,
			Checksum:    m.Checksum,
			HasRollback: m.RollbackSQL != "",
			Events:      eventsBySeq[m.Sequence],
		}
		// The registry keeps the raw file in Content but discards the
		// not-possible flag, so re-parse the annotation to recover it.
		if len(m.Content) > 0 {
			_, notPossible, _ := migration.ParseRollbackAnnotation(m.Content)
			entry.RollbackNotPossible = notPossible
		}
		a, isApplied := appliedBySeq[m.Sequence]
		switch {
		case !isApplied && m.IsBaseline():
			entry.State, entry.Detail = baselineState(m, appliedBySeq)
		case !isApplied:
			entry.State = StatePending
		case a.Checksum != m.Checksum:
			entry.State = StateChecksumDrift
			entry.Checksum = a.Checksum
			entry.AppliedBy = a.AppliedBy
		case revertedSeqs[m.Sequence]:
			entry.State = StateReverted
			entry.AppliedBy = a.AppliedBy
		default:
			entry.State = StateApplied
			entry.AppliedBy = a.AppliedBy
		}
		out = append(out, entry)
	}

	// Applied rows with no registered migration: below a baseline they are the
	// history it replaced; anywhere else a file was removed or never built in.
	for seq, a := range appliedBySeq {
		if registeredSeqs[seq] {
			continue
		}
		state := StateOrphanApplied
		if seq < baselineSeq {
			state = StateSuperseded
		}
		out = append(out, Entry{
			Sequence:  seq,
			Name:      a.Name,
			State:     state,
			Checksum:  a.Checksum,
			AppliedBy: a.AppliedBy,
			Events:    eventsBySeq[seq],
		})
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Sequence < out[j].Sequence })
	return out
}

// baselineState decides a pending baseline: a fresh database executes it, one
// that ran exactly the replaced chain adopts it, and anything else is behind.
// Only the hash of the replaced chain is recorded, so a checksum mismatch
// names the chain rather than one migration.
func baselineState(b migration.Migration, appliedBySeq map[int]migration.AppliedRecord) (State, string) {
	below := false
	for seq := range appliedBySeq {
		if seq < b.Sequence {
			below = true
			break
		}
	}
	if !below {
		return StatePending, ""
	}
	last := b.Replaces[len(b.Replaces)-1]
	checksums := make(map[int]string, len(b.Replaces))
	for _, seq := range b.Replaces {
		a, ok := appliedBySeq[seq]
		if !ok {
			return StateBehind, fmt.Sprintf("migration %d is not applied; apply through %d on the previous release first", seq, last)
		}
		checksums[seq] = a.Checksum
	}
	if migration.ReplacesHash(checksums, b.Replaces) != b.ReplacesHash {
		return StateBehind, fmt.Sprintf("applied checksums of %s differ from the chain this baseline replaced; apply through %d on the previous release first",
			migration.FormatSequenceList(b.Replaces), last)
	}
	return StateAdoptable, ""
}

// Pending returns the registered migrations Reconcile counts as not yet
// applied, sorted by sequence. A baseline the database can adopt is pending
// until it is adopted.
func Pending(r *migration.Registry, applied []migration.AppliedRecord) []migration.Migration {
	all := r.All()
	bySeq := make(map[int]migration.Migration, len(all))
	for _, m := range all {
		bySeq[m.Sequence] = m
	}
	var out []migration.Migration
	for _, e := range Reconcile(all, applied, nil) {
		if rule, _ := RuleFor(e.State); rule.Pending {
			out = append(out, bySeq[e.Sequence])
		}
	}
	return out
}
