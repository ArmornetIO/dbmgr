package drift

import (
	"testing"

	"github.com/ArmornetIO/dbmgr/migration"
)

// The shadow marker's hash and a squash baseline's replaces_hash are the same
// line shape, so a database that ran exactly a chain matches the baseline
// that replaces it.
func TestLedgerHashMatchesReplacesHash(t *testing.T) {
	sums := map[int]string{1: "a", 2: "b", 4: "d"}
	reg := &migration.Registry{}
	for _, seq := range []int{1, 2, 4} {
		reg.Register(migration.Migration{Sequence: seq, Checksum: sums[seq]})
	}
	if migration.ReplacesHash(sums, []int{1, 2, 4}) != LedgerHash(reg) {
		t.Error("ReplacesHash and LedgerHash disagree on the same chain")
	}
}
