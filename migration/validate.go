package migration

import (
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
)

// RegistryConflictKind classifies a migration-registry problem. It is stable and
// JSON-serialized so a UI can branch on it when surfacing a broken migration set.
type RegistryConflictKind string

const (
	// ConflictCollision: two files declare the same @migration sequence.
	ConflictCollision RegistryConflictKind = "sequence_collision"
	// ConflictOrphan: a .sql file whose content is not in the registry, so it never runs.
	ConflictOrphan RegistryConflictKind = "orphan"
	// ConflictMalformed: a .sql file whose @migration header is missing/unparseable.
	ConflictMalformed RegistryConflictKind = "malformed_header"
	// ConflictBaseline: a squash baseline that is not the registry's single,
	// lowest migration, or that claims to replace itself or later migrations.
	// Reconcile relies on "everything below the baseline is covered".
	ConflictBaseline RegistryConflictKind = "baseline"
)

// RegistryConflict is one problem found by diffing migrations/ against the
// registry. It is serialized into the model status response so the UI reports a
// drifted migration set instead of discovering it only when an apply blows up.
type RegistryConflict struct {
	Kind     RegistryConflictKind `json:"kind"`
	Sequence int                  `json:"sequence"` // 0 when unknown (malformed header)
	Files    []string             `json:"files"`    // the offending file(s)
	Detail   string               `json:"detail"`   // human-readable explanation
}

// DetectConflicts diffs the .sql files under dir in fsys against the migrations
// registered in reg, returning every problem found (empty slice when clean).
// It is pure and FS-injectable so both the real embed and test fixtures run
// through the same logic. Results are sorted by (sequence, kind) for determinism.
//
// It flags three classes:
//   - collision: two files claim one @migration sequence. The runtime Register()
//     panic only catches this when BOTH files register; if one is an orphan it
//     never calls Register, so only this filesystem-vs-registry diff surfaces it.
//   - orphan: a file whose content is not registered (edited after the registry
//     was built, or left out of the host's source), so dbmgr never runs it.
//   - malformed: an unparseable @migration header.
func DetectConflicts(reg *Registry, fsys fs.FS, dir string) ([]RegistryConflict, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("dbmgr: read migrations dir %q: %w", dir, err)
	}

	// Registered content, keyed by checksum. A file's checksum matching one of
	// these proves that exact byte sequence was Register()ed.
	registered := make(map[string]struct{})
	for _, m := range reg.All() {
		registered[m.Checksum] = struct{}{}
	}

	seqOwner := make(map[int]string) // sequence -> first file that claimed it
	var conflicts []RegistryConflict

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		content, err := fs.ReadFile(fsys, path.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("dbmgr: read migration %q: %w", e.Name(), err)
		}

		seq, _, _, _, err := ParseHeader(content)
		if err != nil {
			conflicts = append(conflicts, RegistryConflict{
				Kind:   ConflictMalformed,
				Files:  []string{e.Name()},
				Detail: fmt.Sprintf("malformed @migration header: %v", err),
			})
			continue
		}

		if owner, dup := seqOwner[seq]; dup {
			conflicts = append(conflicts, RegistryConflict{
				Kind:     ConflictCollision,
				Sequence: seq,
				Files:    []string{owner, e.Name()},
				Detail:   fmt.Sprintf("sequence %d is claimed by two files — renumber one to a free sequence", seq),
			})
		} else {
			seqOwner[seq] = e.Name()
		}

		if _, ok := registered[ComputeChecksum(content)]; !ok {
			conflicts = append(conflicts, RegistryConflict{
				Kind:     ConflictOrphan,
				Sequence: seq,
				Files:    []string{e.Name()},
				Detail:   "not registered — the registry holds no migration with this content, so it will never run; rebuild the host or add the file to its source",
			})
		}
	}
	conflicts = append(conflicts, baselineConflicts(reg.All())...)

	sort.Slice(conflicts, func(i, j int) bool {
		if conflicts[i].Sequence != conflicts[j].Sequence {
			return conflicts[i].Sequence < conflicts[j].Sequence
		}
		return conflicts[i].Kind < conflicts[j].Kind
	})
	return conflicts, nil
}

// baselineConflicts enforces the shape Reconcile assumes: at most one
// baseline, registered as the lowest sequence, replacing only sequences below
// itself. A second baseline can only appear when an old file is restored.
func baselineConflicts(all []Migration) []RegistryConflict {
	var out []RegistryConflict
	seen := 0
	for i, m := range all {
		if !m.IsBaseline() {
			continue
		}
		seen++
		file := fmt.Sprintf("%04d_%s.sql", m.Sequence, m.Name)
		switch {
		case seen > 1:
			out = append(out, RegistryConflict{Kind: ConflictBaseline, Sequence: m.Sequence, Files: []string{file},
				Detail: "a second squash baseline is registered; only the newest baseline may remain"})
		case i != 0:
			out = append(out, RegistryConflict{Kind: ConflictBaseline, Sequence: m.Sequence, Files: []string{file},
				Detail: fmt.Sprintf("migration %d (%s) is registered below the baseline; a squash removes everything it replaces", all[0].Sequence, all[0].Name)})
		}
		if last := m.Replaces[len(m.Replaces)-1]; last >= m.Sequence {
			out = append(out, RegistryConflict{Kind: ConflictBaseline, Sequence: m.Sequence, Files: []string{file},
				Detail: fmt.Sprintf("replaces reaches %d, at or above the baseline's own sequence", last)})
		}
	}
	return out
}

// ValidateRegistry returns a hard error if the migration set has any conflict.
// The host wires it into Planner via WithValidator, so every apply path refuses
// to run against a registry that has drifted from the migrations on disk.
//
// The files are passed in rather than embedded here: //go:embed cannot reach
// outside its own package, so the migrations and their embed live with the host.
func ValidateRegistry(reg *Registry, fsys fs.FS, dir string) error {
	conflicts, err := DetectConflicts(reg, fsys, dir)
	if err != nil {
		return err
	}
	if len(conflicts) == 0 {
		return nil
	}
	lines := make([]string, len(conflicts))
	for i, c := range conflicts {
		lines[i] = fmt.Sprintf("[%s] %s: %s", c.Kind, strings.Join(c.Files, ", "), c.Detail)
	}
	return fmt.Errorf("dbmgr: migration registry validation failed (%d conflict(s)):\n  - %s",
		len(conflicts), strings.Join(lines, "\n  - "))
}
