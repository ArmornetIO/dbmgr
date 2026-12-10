package migration

import (
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
)

// Source is a provider of migrations that a Registry can ingest.
//
// A module that owns its own tables (a vendored subsystem, say) owns its
// migration SQL and hands it over as a source. The host either folds the source
// into its global ordered plan (Registry.AddSource) or the module applies it
// standalone. Because both modes consume the same Migrations(), the host and
// standalone schemas cannot drift.
type Source interface {
	// Migrations returns this source's migrations. Implementations return a fresh
	// slice on each call; the ordering need not be sorted (the Registry sorts on
	// ingest). Any read/parse failure is returned as an error rather than
	// panicked, so a host can surface a bad source at startup instead of crashing.
	Migrations() ([]Migration, error)
}

// AddSource ingests every migration from src into the registry. It applies the
// same sorted-by-sequence invariant as compile-time Register, but — unlike
// Register — reports a duplicate sequence as an error rather than panicking,
// because a source is composed at runtime and a collision is a recoverable
// host-configuration problem, not a build-time programming error.
//
// Sequence collisions across sources are the real hazard: Sequence is a single
// global integer space and is encoded into every applied-record ID. Give each
// external source a reserved band via NewFSSource(fsys, dir, WithSequenceOffset)
// so a module authored from sequence=1 cannot collide with the host's own
// migrations when both land in one Registry.
func (r *Registry) AddSource(src Source) error {
	ms, err := src.Migrations()
	if err != nil {
		return fmt.Errorf("dbmgr: migration source: %w", err)
	}

	// Pre-check collisions against already-registered sequences and within the
	// source itself, so we fail cleanly before mutating the registry.
	seen := map[int]string{}
	for _, m := range r.All() {
		seen[m.Sequence] = m.Name
	}
	for _, m := range ms {
		if name, ok := seen[m.Sequence]; ok {
			return fmt.Errorf("dbmgr: source sequence %d (%q) collides with %q — use WithSequenceOffset to reserve a band", m.Sequence, m.Name, name)
		}
		seen[m.Sequence] = m.Name
	}

	for _, m := range ms {
		r.Register(m)
	}
	return nil
}

// FSSource is a Source backed by a directory of `-- @migration`-headed
// .sql files in an fs.FS (typically an embed.FS). It parses each file's header,
// computes its checksum, extracts its SQL body, and reads its @rollback
// annotation, so a module ships a single //go:embed and no Go per migration.
type FSSource struct {
	fsys   fs.FS
	dir    string
	offset int
}

// FSSourceOption configures an FSSource.
type FSSourceOption func(*FSSource)

// WithSequenceOffset shifts every parsed sequence by n. Use it to place a source
// in a reserved band (e.g. identity migrations at 30000+) so a module authored
// from sequence=1 cannot collide with a host's own migrations in a shared
// Registry. The offset is stable and part of the compound applied-record ID, so
// it must not change once a source has been applied to a database.
func WithSequenceOffset(n int) FSSourceOption {
	return func(s *FSSource) { s.offset = n }
}

// NewFSSource returns an FSSource that reads *.sql migrations from dir within
// fsys. dir is the path inside fsys (e.g. "migrations"); use "." for the root.
func NewFSSource(fsys fs.FS, dir string, opts ...FSSourceOption) *FSSource {
	s := &FSSource{fsys: fsys, dir: dir}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Migrations reads and parses every .sql file in the source directory. The
// checksum covers the whole file and the SQL is the body below the header, so
// a source folded into a host Registry takes part in drift and checksum
// verification like any other migration.
func (s *FSSource) Migrations() ([]Migration, error) {
	entries, err := fs.ReadDir(s.fsys, s.dir)
	if err != nil {
		return nil, fmt.Errorf("read dir %q: %w", s.dir, err)
	}

	var out []Migration
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		full := path.Join(s.dir, e.Name())
		content, err := fs.ReadFile(s.fsys, full)
		if err != nil {
			return nil, fmt.Errorf("read %q: %w", full, err)
		}
		m, err := Parse(content)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", full, err)
		}
		m.Sequence += s.offset
		for i := range m.Replaces {
			m.Replaces[i] += s.offset
		}
		out = append(out, m)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Sequence < out[j].Sequence })
	return out, nil
}

// Parse turns one migration file into a Migration. It is the only
// parser, so a squash proves the baseline exactly as the next process will
// load it.
func Parse(content []byte) (Migration, error) {
	seq, name, _, tables, err := ParseHeader(content)
	if err != nil {
		return Migration{}, err
	}
	// Kind must be carried through: a kind=index migration that normalizes to
	// KindSchema runs inside a transaction and fails with
	// "CREATE INDEX CONCURRENTLY cannot run inside a transaction block".
	kind, err := ParseKind(content)
	if err != nil {
		return Migration{}, err
	}
	replaces, replacesHash, err := ParseReplaces(content)
	if err != nil {
		return Migration{}, err
	}
	rollbackSQL, _, _ := ParseRollbackAnnotation(content)
	return Migration{
		Sequence:     seq,
		Name:         name,
		Type:         TypeSQL,
		Kind:         kind,
		Tables:       tables,
		Content:      content,
		Checksum:     ComputeChecksum(content),
		SQL:          extractSQL(content),
		RollbackSQL:  rollbackSQL,
		Replaces:     replaces,
		ReplacesHash: replacesHash,
	}, nil
}
