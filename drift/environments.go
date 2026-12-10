package drift

// Per-environment applied matrix. An environment is a named read-only database;
// this fans out the migration ledger status across them so a UI or report can
// show which migrations are applied where.
// Introspection only — environments are never mutated.

import (
	"context"
	"database/sql"
	"sort"

	"github.com/ArmornetIO/dbmgr/ledger"
	"github.com/ArmornetIO/dbmgr/migration"
)

// EnvSummary is one environment's head: the highest applied sequence, or why
// its database could not be read.
type EnvSummary struct {
	Name         string `json:"name"`
	Reachable    bool   `json:"reachable"`
	HeadSequence int    `json:"headSequence"`
	Error        string `json:"error,omitempty"`
}

// EnvMatrixRow is one registered migration and the environments that ran it.
type EnvMatrixRow struct {
	Sequence int             `json:"sequence"`
	Name     string          `json:"name"`
	Applied  map[string]bool `json:"applied"` // env name → applied in that env
}

// EnvironmentsReport is BuildEnvironments' answer: a row per registered
// migration, a column per environment.
type EnvironmentsReport struct {
	Environments []EnvSummary   `json:"environments"`
	Migrations   []EnvMatrixRow `json:"migrations"`
}

// BuildEnvironments queries each environment's ledger status and assembles the
// migration × environment matrix. Unreachable environments are reported with
// their error, never fatal. Rows come from the registry (every known migration).
func BuildEnvironments(ctx context.Context, envs map[string]*sql.DB, reg *migration.Registry) EnvironmentsReport {
	names := make([]string, 0, len(envs))
	for n := range envs {
		names = append(names, n)
	}
	sort.Strings(names)

	all := reg.All()
	rows := make([]EnvMatrixRow, len(all))
	for i, m := range all {
		rows[i] = EnvMatrixRow{Sequence: m.Sequence, Name: m.Name, Applied: map[string]bool{}}
	}

	summaries := make([]EnvSummary, 0, len(names))
	for _, name := range names {
		s := EnvSummary{Name: name}
		entries, err := ledger.Status(ctx, envs[name], reg)
		if err != nil {
			s.Reachable = false
			s.Error = err.Error()
			summaries = append(summaries, s)
			continue
		}
		s.Reachable = true
		applied := map[int]bool{}
		for _, e := range entries {
			if rule, _ := ledger.RuleFor(e.State); !rule.Pending { // present in that env's schema_migrations
				applied[e.Sequence] = true
				if e.Sequence > s.HeadSequence {
					s.HeadSequence = e.Sequence
				}
			}
		}
		for i := range rows {
			rows[i].Applied[name] = applied[rows[i].Sequence]
		}
		summaries = append(summaries, s)
	}
	return EnvironmentsReport{Environments: summaries, Migrations: rows}
}
