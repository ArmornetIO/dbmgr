package apply

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/ArmornetIO/dbmgr/ledger"
	"github.com/ArmornetIO/dbmgr/migration"
	"github.com/ArmornetIO/dbmgr/sqlutil"
	"gopkg.in/yaml.v3"
)

// Planner reads JIT state from the DB and diffs it against the registry.
type Planner struct {
	db       *sql.DB
	registry *migration.Registry
	validate func(*migration.Registry) error
	build    ledger.BuildInfo
}

// WithBuildInfo sets the revision stamped into the plan artifact.
func (p *Planner) WithBuildInfo(b ledger.BuildInfo) *Planner {
	p.build = b
	return p
}

// NewPlanner creates a planner backed by the given database connection.
//
// It does not validate the migration files by default. dbmgr cannot embed them
// (//go:embed cannot cross a package boundary), so the host supplies the
// check via WithValidator. Callers that own the files should always set one —
// planning against a drifted registry is how a migration gets silently skipped.
func NewPlanner(db *sql.DB, registry *migration.Registry) *Planner {
	return &Planner{db: db, registry: registry}
}

// WithValidator installs the migration-file check run at the top of Plan.
func (p *Planner) WithValidator(fn func(*migration.Registry) error) *Planner {
	p.validate = fn
	return p
}

// Plan generates a PlanArtifact and a rollback PlanArtifact.
// target, if non-empty, limits the plan to migrations touching that table.
func (p *Planner) Plan(ctx context.Context, target string) (*migration.PlanArtifact, *migration.PlanArtifact, error) {
	// Refuse to plan against a registry that has drifted from the migrations on
	// disk (sequence collisions, orphaned files). This kills every apply path
	// before it can silently skip a migration — see ValidateRegistry.
	if p.validate != nil {
		if err := p.validate(p.registry); err != nil {
			return nil, nil, err
		}
	}

	applied, err := ledger.QueryApplied(ctx, p.db)
	if err != nil {
		return nil, nil, fmt.Errorf("plan: query applied migrations: %w", err)
	}

	// A pending entry that also blocks apply is a baseline this database is
	// behind; planning it would only produce a plan the runner refuses.
	adopt := map[int]bool{}
	for _, e := range ledger.Reconcile(p.registry.All(), applied, nil) {
		rule, _ := ledger.RuleFor(e.State)
		if rule.Pending && rule.BlocksApply {
			return nil, nil, fmt.Errorf("plan: %w", ledger.BehindError(e))
		}
		adopt[e.Sequence] = rule.Adopt
	}

	pending := ledger.Pending(p.registry, applied)
	if target != "" {
		pending = filterByTable(pending, target)
	}

	gitSHA := p.build.RevisionOrUnknown()

	var schemaBefore, schemaAfter string
	if len(applied) > 0 {
		last := applied[len(applied)-1]
		schemaBefore = last.ID
	}

	var planMigrations []migration.PlanMigration
	var errors []sqlutil.Finding
	var warnings []sqlutil.Finding

	for _, m := range pending {
		sqlText := m.SQL
		// An adopted baseline runs no SQL, so there is nothing to risk-check.
		if !adopt[m.Sequence] {
			for _, f := range sqlutil.Analyze(m.Sequence, sqlText) {
				if sqlutil.Blocking(f.Type) {
					errors = append(errors, f)
				} else {
					warnings = append(warnings, f)
				}
			}
		}
		planMigrations = append(planMigrations, migration.PlanMigration{
			Sequence: m.Sequence,
			Name:     m.Name,
			Type:     m.Type,
			Checksum: m.Checksum,
			Tables:   m.Tables,
			SQL:      sqlText,
			Adopt:    adopt[m.Sequence],
		})
	}

	if len(pending) > 0 {
		last := pending[len(pending)-1]
		schemaAfter = migration.VersionString(1, last.Sequence, last.Checksum)
	} else {
		schemaAfter = schemaBefore
	}

	forward := &migration.PlanArtifact{
		GitSHA:       gitSHA,
		GeneratedAt:  time.Now().UTC(),
		SchemaBefore: schemaBefore,
		SchemaAfter:  schemaAfter,
		Errors:       errors,
		Warnings:     warnings,
		Migrations:   planMigrations,
	}
	forward.PlanSHA = signPlan(forward)

	rollback, rollbackErr := generateRollback(forward, pending)
	if rollbackErr != nil {
		// Rollback plan generation blocked (e.g., DROP COLUMN in forward plan).
		// Return a nil rollback — CLI layer surfaces the error to the user.
		rollback = nil
	}

	return forward, rollback, nil
}

func signPlan(plan *migration.PlanArtifact) string {
	tmp := *plan
	tmp.PlanSHA = ""
	b, _ := yaml.Marshal(&tmp)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// VerifyPlanSignature returns an error if the stored plan_sha doesn't match.
func VerifyPlanSignature(plan *migration.PlanArtifact) error {
	expected := signPlan(plan)
	if plan.PlanSHA != expected {
		return fmt.Errorf("plan: signature mismatch — plan file was modified after generation")
	}
	return nil
}

// generateRollback produces the inverse PlanArtifact for a forward plan.
// Returns an error if any migration in the forward plan cannot be reversed.
func generateRollback(forward *migration.PlanArtifact, migrations []migration.Migration) (*migration.PlanArtifact, error) {
	var rollbackMigrations []migration.PlanMigration

	// Build in reverse order.
	for i := len(migrations) - 1; i >= 0; i-- {
		m := migrations[i]

		// DROP COLUMN in forward plan blocks rollback generation.
		if strings.Contains(strings.ToUpper(m.SQL), "DROP COLUMN") {
			return nil, fmt.Errorf("plan: rollback blocked — migration %d (%s) contains DROP COLUMN", m.Sequence, m.Name)
		}

		rollbackSQL := sqlutil.InvertSQL(m.SQL)

		rollbackMigrations = append(rollbackMigrations, migration.PlanMigration{
			Sequence: m.Sequence,
			Name:     m.Name + "_rollback",
			Type:     m.Type,
			Checksum: m.Checksum,
			Tables:   m.Tables,
			SQL:      rollbackSQL,
		})
	}

	rb := &migration.PlanArtifact{
		GitSHA:       forward.GitSHA,
		GeneratedAt:  forward.GeneratedAt,
		SchemaBefore: forward.SchemaAfter,
		SchemaAfter:  forward.SchemaBefore,
		Migrations:   rollbackMigrations,
	}
	rb.PlanSHA = signPlan(rb)
	return rb, nil
}

// DryRun executes each pending migration's SQL inside a transaction that is
// always rolled back. This validates SQL syntax and FK references against the
// live schema without persisting any changes. Returns the first error encountered.
func (p *Planner) DryRun(ctx context.Context, forward *migration.PlanArtifact) error {
	if forward == nil || len(forward.Migrations) == 0 {
		return nil
	}

	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("dry-run: begin transaction: %w", err)
	}
	defer tx.Rollback()

	for _, pm := range forward.Migrations {
		// A kind=index migration cannot be replayed here: CONCURRENTLY is illegal
		// inside this (or any) transaction, so executing it would fail the dry run
		// for every plan containing one. Validate its contract statically instead
		// — that is the check that actually matters for these, since the runner
		// grants them the no-transaction exemption on the strength of it.
		if p.indexKind(pm.Sequence) {
			if err := migration.ValidateIndex(pm.SQL); err != nil {
				return fmt.Errorf("dry-run: migration %d (%s): %w", pm.Sequence, pm.Name, err)
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, pm.SQL); err != nil {
			return fmt.Errorf("dry-run: migration %d (%s): %w", pm.Sequence, pm.Name, err)
		}
	}

	return nil
}

// indexKind reports whether the registered migration at seq is kind=index.
// PlanMigration deliberately does not carry Kind — adding a field would change
// the shape of every already-signed .dbplan artifact — so the planner consults
// the registry it already holds.
func (p *Planner) indexKind(seq int) bool {
	if p.registry == nil {
		return false
	}
	m, ok := p.registry.Get(seq)
	return ok && m.Kind.Normalize() == migration.KindIndex
}

// filterByTable keeps only migrations whose Tables list contains target.
func filterByTable(migrations []migration.Migration, target string) []migration.Migration {
	var out []migration.Migration
	for _, m := range migrations {
		if len(m.Tables) == 0 {
			out = append(out, m)
			continue
		}
		for _, t := range m.Tables {
			if t == target {
				out = append(out, m)
				break
			}
		}
	}
	return out
}
