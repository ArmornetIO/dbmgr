package drift

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ArmornetIO/dbmgr/erd"
	"github.com/ArmornetIO/dbmgr/ledger"
	"github.com/ArmornetIO/dbmgr/migration"
)

// Snapshot is everything the dbmgr console shows, taken in one pass beside the
// database so a process that cannot — or should not — reach the database can
// still serve the console from it (ui.SnapshotHandler).
//
// A section that could not be taken is nil and named in Missing with the reason.
// That distinction is the point: a drift section absent because no shadow
// database was configured must never read as a drift check that found nothing.
type Snapshot struct {
	TakenAt      time.Time               `json:"takenAt"`
	Schema       string                  `json:"schema"`
	LedgerHash   string                  `json:"ledgerHash,omitempty"`
	Erd          *erd.ERD                `json:"erd"`
	Ledger       []ledger.Entry          `json:"ledger,omitempty"`
	LedgerErd    *erd.ERD                `json:"ledgerErd,omitempty"`
	Drift        *Report                 `json:"drift,omitempty"`
	Captures     []erd.CaptureMeta       `json:"captures,omitempty"`
	Events       []ledger.MigrationEvent `json:"events,omitempty"`
	Environments *EnvironmentsReport     `json:"environments,omitempty"`
	EnvErds      map[string]*erd.ERD     `json:"envErds,omitempty"`
	Missing      map[string]string       `json:"missing,omitempty"`
}

// Snapshot section names, as used in Missing.
const (
	SectionLedger       = "ledger"
	SectionDrift        = "drift"
	SectionCaptures     = "captures"
	SectionEvents       = "events"
	SectionEnvironments = "environments"
)

// SnapshotSources is what a snapshot is taken from. Live is required; every
// other source is optional and its sections are Missing without it.
type SnapshotSources struct {
	Live     *sql.DB
	Shadow   *sql.DB
	Registry *migration.Registry
	Envs     map[string]*sql.DB
	Schema   string
}

// TakeSnapshot reads every section it has a source for. Only the live schema
// itself is fatal — without it there is nothing to show.
func TakeSnapshot(ctx context.Context, src SnapshotSources) (*Snapshot, error) {
	schema := src.Schema
	if schema == "" {
		schema = "public"
	}
	live, err := erd.Introspect(ctx, src.Live, schema)
	if err != nil {
		return nil, fmt.Errorf("snapshot: introspect live: %w", err)
	}
	s := &Snapshot{TakenAt: time.Now().UTC(), Schema: schema, Erd: live, Missing: map[string]string{}}
	miss := func(section string, err error) { s.Missing[section] = err.Error() }

	if captures, err := erd.ListCaptures(ctx, src.Live); err == nil {
		s.Captures = captures
	} else {
		miss(SectionCaptures, err)
	}
	if events, err := ledger.QueryEvents(ctx, src.Live, 100); err == nil {
		s.Events = events
	} else {
		miss(SectionEvents, err)
	}

	if src.Registry == nil {
		reason := fmt.Errorf("no migration registry")
		miss(SectionLedger, reason)
		miss(SectionDrift, reason)
		miss(SectionEnvironments, reason)
		return s, nil
	}
	s.LedgerHash = LedgerHash(src.Registry)
	if ledger, err := ledger.Status(ctx, src.Live, src.Registry); err == nil {
		s.Ledger = ledger
	} else {
		miss(SectionLedger, err)
	}

	switch {
	case src.Shadow == nil:
		miss(SectionDrift, fmt.Errorf("no shadow database configured"))
	default:
		if drift, err := AgainstLedger(ctx, src.Live, src.Shadow, src.Registry, schema); err != nil {
			miss(SectionDrift, err)
		} else {
			s.Drift = drift
			// The replay AgainstLedger just did left the marker current, so
			// this is an introspect of the shadow, not a second replay.
			if le, err := LedgerERD(ctx, src.Shadow, src.Registry, schema); err == nil {
				s.LedgerErd = le
			}
		}
	}

	if len(src.Envs) == 0 {
		miss(SectionEnvironments, fmt.Errorf("no environments configured"))
	} else {
		env := BuildEnvironments(ctx, src.Envs, src.Registry)
		s.Environments = &env
		s.EnvErds = map[string]*erd.ERD{}
		for name, db := range src.Envs {
			if e, err := erd.Introspect(ctx, db, schema); err == nil {
				s.EnvErds[name] = e
			}
		}
	}
	return s, nil
}
