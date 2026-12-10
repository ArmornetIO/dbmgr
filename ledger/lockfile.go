package ledger

import (
	"context"
	"time"

	"github.com/ArmornetIO/dbmgr/migration"
)

// LockEntry is one applied migration as recorded in the lock file.
type LockEntry struct {
	ID        string         `yaml:"id"`
	Name      string         `yaml:"name"`
	Type      migration.Type `yaml:"type"`
	Checksum  string         `yaml:"checksum"`
	AppliedBy string         `yaml:"applied_by"`
}

// LockFile is the applied-state record produced after a successful apply.
type LockFile struct {
	SchemaVersion string      `yaml:"schema_version"`
	UpdatedAt     string      `yaml:"updated_at"`
	Applied       []LockEntry `yaml:"applied"`
}

// LockWriter persists the lock file after a successful apply.
//
// This is a seam, not a default behaviour. Writing a file into the process's
// working directory and committing it to git is a developer-workflow concern:
// an in-cluster migration Job has no repository and no committer identity, and
// a test harness applying against an ephemeral database from an arbitrary
// directory just litters. So the library does nothing unless a host opts in.
type LockWriter interface {
	WriteLock(ctx context.Context, lock LockFile) error
}

// noopLockWriter is the default: the ledger in schema_migrations is already
// authoritative, and the lock file is a convenience mirror of it.
type noopLockWriter struct{}

func (noopLockWriter) WriteLock(context.Context, LockFile) error { return nil }

// BuildInfo identifies the build that applied a migration, recorded in each
// applied ID and the plan artifact. Injected rather than discovered: shelling
// out to `git rev-parse` is meaningless in a container built from the source
// it is migrating.
type BuildInfo struct {
	// Revision is a short commit identifier. "unknown" when unset.
	Revision string
}

// RevisionOrUnknown is Revision, or "unknown" when the host set none.
func (b BuildInfo) RevisionOrUnknown() string {
	if b.Revision == "" {
		return "unknown"
	}
	return b.Revision
}

// LockFileFrom renders applied records into a lock file: the runner writes
// it after an apply, and a host rebuilds it from live state (`state pull`).
func LockFileFrom(applied []migration.AppliedRecord) LockFile {
	lf := LockFile{UpdatedAt: time.Now().UTC().Format(time.RFC3339)}
	for _, a := range applied {
		lf.Applied = append(lf.Applied, LockEntry{
			ID:        a.ID,
			Name:      a.Name,
			Type:      a.Type,
			Checksum:  a.Checksum,
			AppliedBy: a.AppliedBy,
		})
		lf.SchemaVersion = a.ID
	}
	return lf
}
