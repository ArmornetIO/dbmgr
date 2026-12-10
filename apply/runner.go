package apply

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/ArmornetIO/dbmgr/ledger"
	"github.com/ArmornetIO/dbmgr/migration"
	"github.com/ArmornetIO/dbmgr/sqlutil"
	"github.com/lib/pq"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"gopkg.in/yaml.v3"
)

const defaultAdvisoryLockID = int64(7473746174)

// Runner applies migrations against a live database.
type Runner struct {
	db             *sql.DB
	registry       *migration.Registry
	advisoryLockID int64
	appliedBy      string
	metrics        *Metrics
	lockWriter     ledger.LockWriter
	build          ledger.BuildInfo
}

// WithLockWriter installs the sink for the applied-state record. Without one,
// no lock file is written.
func (r *Runner) WithLockWriter(w ledger.LockWriter) *Runner {
	r.lockWriter = w
	return r
}

// WithBuildInfo sets the revision recorded against each applied migration.
func (r *Runner) WithBuildInfo(b ledger.BuildInfo) *Runner {
	r.build = b
	return r
}

// NewRunner creates a runner. appliedBy is stored in each schema_migrations row.
func NewRunner(db *sql.DB, registry *migration.Registry, advisoryLockID int64, appliedBy string, metrics *Metrics) *Runner {
	if advisoryLockID == 0 {
		advisoryLockID = defaultAdvisoryLockID
	}
	if appliedBy == "" {
		appliedBy = "dbmgr"
	}
	return &Runner{
		db:             db,
		registry:       registry,
		advisoryLockID: advisoryLockID,
		appliedBy:      appliedBy,
		metrics:        metrics,
	}
}

// Apply runs pending migrations in sequence. If plan is non-nil its signature
// is verified and its migration list is used instead of re-evaluating state.
func (r *Runner) Apply(ctx context.Context, plan *migration.PlanArtifact) error {
	ctx, rootSpan := StartApplySpan(ctx, "apply", "", "")
	defer rootSpan.End()

	// 1. Acquire advisory lock
	lockCtx, lockSpan := Tracer().Start(ctx, SpanLockAcquire)
	lockStart := time.Now()
	if _, err := r.db.ExecContext(lockCtx, "SELECT pg_advisory_lock($1)", r.advisoryLockID); err != nil {
		lockSpan.End()
		return fmt.Errorf("runner: acquire advisory lock: %w", err)
	}
	lockWaitMs := float64(time.Since(lockStart).Milliseconds())
	lockSpan.AddEvent(EventLockAcquired, trace.WithAttributes(attribute.Float64("wait_duration_ms", lockWaitMs)))
	lockSpan.End()
	if r.metrics != nil {
		r.metrics.LockWaitDuration.Record(ctx, lockWaitMs)
	}
	defer func() {
		releaseCtx, releaseSpan := Tracer().Start(ctx, SpanLockRelease)
		// A failed unlock leaks the advisory lock until the session closes;
		// surface it on the span rather than losing it silently.
		if _, err := r.db.ExecContext(releaseCtx, "SELECT pg_advisory_unlock($1)", r.advisoryLockID); err != nil {
			releaseSpan.RecordError(err)
		}
		releaseSpan.AddEvent(EventLockReleased)
		releaseSpan.End()
	}()

	// 2. Verify plan signature
	if plan != nil {
		if err := VerifyPlanSignature(plan); err != nil {
			return err
		}
	}

	// 3. Load JIT state and verify checksums
	applied, err := ledger.QueryApplied(ctx, r.db)
	if err != nil {
		return fmt.Errorf("runner: query applied migrations: %w", err)
	}

	_, checksumSpan := Tracer().Start(ctx, SpanChecksumVerify)
	for _, a := range applied {
		if _, _, _, _, decErr := migration.DecodeID(a.ID); decErr != nil {
			checksumSpan.End()
			return fmt.Errorf("runner: decode applied ID %q: %w", a.ID, decErr)
		}
	}
	entries := ledger.Reconcile(r.registry.All(), applied, nil)
	if err := ledger.Verify(entries); err != nil {
		checksumSpan.End()
		return fmt.Errorf("runner: %w", err)
	}
	// Adoption is decided here, under the advisory lock, not taken from a plan
	// that may predate another process's apply.
	adopt := map[int]bool{}
	for _, e := range entries {
		rule, _ := ledger.RuleFor(e.State)
		if !rule.Pending {
			checksumSpan.AddEvent(EventChecksumVerified, trace.WithAttributes(attribute.Int("sequence", e.Sequence)))
		}
		adopt[e.Sequence] = rule.Adopt
	}
	checksumSpan.End()

	// 4. Determine pending migrations
	var pending []migration.Migration
	if plan != nil {
		for _, pm := range plan.Migrations {
			m, ok := r.registry.Get(pm.Sequence)
			if !ok {
				return fmt.Errorf("runner: plan references migration %d (%s) not in registry", pm.Sequence, pm.Name)
			}
			pending = append(pending, m)
		}
	} else {
		pending = ledger.Pending(r.registry, applied)
	}

	if len(pending) == 0 {
		return nil
	}

	if r.metrics != nil {
		r.metrics.PendingMigrations.Record(ctx, int64(len(pending)),
			metric.WithAttributes(attribute.String("schema_major", "1")),
		)
	}

	// 5. Apply each migration in its own transaction
	for _, m := range pending {
		run := r.applyOne
		if adopt[m.Sequence] {
			run = r.adoptOne
		}
		if err := run(ctx, m, plan); err != nil {
			if r.metrics != nil {
				r.metrics.MigrationsFailed.Add(ctx, 1,
					metric.WithAttributes(
						attribute.String("type", string(m.Type)),
						attribute.String("schema_major", "1"),
					),
				)
			}
			return fmt.Errorf("runner: migration %d (%s): %w", m.Sequence, m.Name, err)
		}

		if r.metrics != nil {
			r.metrics.MigrationsApplied.Add(ctx, 1,
				metric.WithAttributes(
					attribute.String("type", string(m.Type)),
					attribute.String("schema_major", "1"),
				),
			)
		}
	}

	// 6. Update db.lock
	if err := r.commitDBLock(ctx); err != nil {
		return fmt.Errorf("runner: commit db.lock: %w", err)
	}
	rootSpan.AddEvent(EventDBLockCommitted)
	return nil
}

// applyOne runs a single migration. migration.KindSchema (the default) applies
// the SQL and its bookkeeping atomically in one transaction. migration.KindIndex
// applies the SQL outside any transaction — see applyIndexSQL — and then writes
// the bookkeeping in its own transaction afterwards.
func (r *Runner) applyOne(ctx context.Context, m migration.Migration, plan *migration.PlanArtifact) error {
	migCtx, migSpan := StartMigrationSpan(ctx, m.Sequence, m.Name, string(m.Type), m.Checksum)
	defer migSpan.End()

	start := time.Now()
	isIndex := m.Kind.Normalize() == migration.KindIndex

	// Index migrations run their DDL first, outside a transaction, then open a
	// transaction for bookkeeping only. Schema migrations do both in one.
	if isIndex {
		if err := r.applyIndexSQL(migCtx, m); err != nil {
			migSpan.AddEvent(EventMigrationRolledBack, trace.WithAttributes(attribute.String("error.message", err.Error())))
			return err
		}
	}

	tx, err := r.db.BeginTx(migCtx, nil)
	if err != nil {
		return err
	}

	if !isIndex {
		if _, err := tx.ExecContext(migCtx, m.SQL); err != nil {
			_ = tx.Rollback()
			migSpan.AddEvent(EventMigrationRolledBack, trace.WithAttributes(attribute.String("error.message", err.Error())))
			return err
		}
	}

	durationMs := int(time.Since(start).Milliseconds())

	// The ledger write is part of the apply; if it fails, the migration does
	// not commit.
	if err := r.recordLedger(migCtx, tx, m, durationMs, plan, ledger.MigrationEvent{Event: "apply"}); err != nil {
		_ = tx.Rollback()
		return err
	}

	if err := tx.Commit(); err != nil {
		migSpan.AddEvent(EventMigrationRolledBack, trace.WithAttributes(attribute.String("error.message", err.Error())))
		return err
	}

	migSpan.AddEvent(EventMigrationCommitted)
	if r.metrics != nil {
		r.metrics.MigrationDuration.Record(ctx, float64(durationMs),
			metric.WithAttributes(
				attribute.Int("sequence", m.Sequence),
				attribute.String("type", string(m.Type)),
			),
		)
	}
	return nil
}

// adoptOne records a squash baseline as applied without running its SQL: the
// database already holds the chain it replaced, which Reconcile has just
// proven by hash under the advisory lock.
func (r *Runner) adoptOne(ctx context.Context, m migration.Migration, plan *migration.PlanArtifact) error {
	migCtx, migSpan := StartMigrationSpan(ctx, m.Sequence, m.Name, string(m.Type), m.Checksum)
	defer migSpan.End()

	tx, err := r.db.BeginTx(migCtx, nil)
	if err != nil {
		return err
	}
	ev := ledger.MigrationEvent{
		Event:  "adopted",
		Reason: "replaces=" + migration.FormatSequenceList(m.Replaces) + " replaces_hash=" + m.ReplacesHash,
	}
	if err := r.recordLedger(migCtx, tx, m, 0, plan, ev); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	migSpan.AddEvent(EventBaselineAdopted)
	return nil
}

// recordLedger writes m's schema_migrations row and its event (Sequence, Name,
// Actor and Checksum filled from m) inside tx.
func (r *Runner) recordLedger(ctx context.Context, tx *sql.Tx, m migration.Migration, durationMs int, plan *migration.PlanArtifact, ev ledger.MigrationEvent) error {
	planSHA := ""
	if plan != nil {
		planSHA = plan.PlanSHA
	}
	id := migration.EncodeID(1, m.Sequence, migration.NewULID(), r.build.RevisionOrUnknown())
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO schema_migrations
			(id, name, migration_type, checksum, applied_by, duration_ms, plan_sha)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		id, m.Name, string(m.Type), m.Checksum, r.appliedBy, durationMs, sqlutil.NullableString(planSHA),
	); err != nil {
		return fmt.Errorf("write schema_migrations: %w", err)
	}
	ev.Sequence, ev.Name, ev.Actor, ev.Checksum = m.Sequence, m.Name, r.appliedBy, m.Checksum
	if err := ledger.AppendEvent(ctx, tx, ev); err != nil {
		return fmt.Errorf("write schema_migration_events: %w", err)
	}
	return nil
}

// applyIndexSQL executes a migration.KindIndex migration's statements OUTSIDE
// any transaction, one Exec per statement.
//
// One statement per Exec is not stylistic: lib/pq sends a multi-statement
// string as a simple query, which Postgres wraps in an implicit transaction
// block — reintroducing the exact error CONCURRENTLY is being escaped from.
//
// This is not atomic. A failure partway leaves earlier statements applied and
// no schema_migrations row, so the migration re-runs from the top next time.
// That is safe only because the contract is narrow: migration.ValidateIndex has
// already proven every statement is CREATE/DROP INDEX CONCURRENTLY, and a
// failed concurrent build leaves behind an INVALID index that would make the
// retry's IF NOT EXISTS a silent no-op — so dropIfInvalid clears it first.
func (r *Runner) applyIndexSQL(ctx context.Context, m migration.Migration) error {
	if err := migration.ValidateIndex(m.SQL); err != nil {
		return err
	}
	for _, stmt := range sqlutil.SplitStatements(m.SQL) {
		if name := sqlutil.ExtractIndexName(stmt); name != "" {
			if err := r.dropIfInvalid(ctx, name); err != nil {
				return fmt.Errorf("clear invalid index %s: %w", name, err)
			}
		}
		if _, err := r.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("migration %d (%s): %w", m.Sequence, m.Name, err)
		}
	}
	return nil
}

// dropIfInvalid removes an index left INVALID by an interrupted CONCURRENTLY
// build. Postgres keeps such an index in the catalog but never uses it for
// queries, and CREATE INDEX CONCURRENTLY IF NOT EXISTS would treat it as
// already present — so a retry would "succeed" while leaving the index dead.
// Dropping it first makes retries genuinely converge.
func (r *Runner) dropIfInvalid(ctx context.Context, indexName string) error {
	var invalid bool
	err := r.db.QueryRowContext(ctx, `
		SELECT NOT i.indisvalid
		FROM pg_class c
		JOIN pg_index i ON i.indexrelid = c.oid
		WHERE c.relname = $1`, indexName).Scan(&invalid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // no such index yet — nothing to clear
	}
	if err != nil {
		return err
	}
	if !invalid {
		return nil
	}
	slog.Warn("dbmgr: dropping invalid index left by an interrupted concurrent build", "index", indexName)
	_, err = r.db.ExecContext(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+pq.QuoteIdentifier(indexName))
	return err
}

// commitDBLock hands the applied-state record to the configured LockWriter.
// The default writer does nothing: schema_migrations is already authoritative,
// and writing a file into the working directory is a host concern.
func (r *Runner) commitDBLock(ctx context.Context) error {
	if r.lockWriter == nil {
		return nil
	}
	all, err := ledger.QueryApplied(ctx, r.db)
	if err != nil {
		return err
	}
	return r.lockWriter.WriteLock(ctx, ledger.LockFileFrom(all))
}

// InitSchema creates the schema_migrations table and the append-only
// schema_migration_events ledger. Both are bootstrap infra — created
// here, not by a numbered migration, because applyOne appends events during
// the very first chain replay. Idempotent.
func InitSchema(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			id             TEXT         PRIMARY KEY,
			name           TEXT         NOT NULL,
			migration_type TEXT         NOT NULL
				CHECK (migration_type IN ('sql')),
			checksum       TEXT         NOT NULL,
			applied_by     TEXT         NOT NULL,
			duration_ms    INTEGER,
			plan_sha       TEXT
		)
	`); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migration_events (
			id          BIGSERIAL    PRIMARY KEY,
			sequence    INTEGER      NOT NULL,
			name        TEXT         NOT NULL,
			event       TEXT         NOT NULL
				CONSTRAINT schema_migration_events_event_check
				CHECK (event IN ('apply','mark_reverted','adopted')),
			actor       TEXT         NOT NULL,
			reason      TEXT,
			checksum    TEXT,
			occurred_at TIMESTAMPTZ  NOT NULL DEFAULT now()
		)
	`); err != nil {
		return err
	}
	// A ledger created before squash adoption existed carries the two-value
	// check under Postgres's default name; replace it so 'adopted' can be
	// written. One statement string runs as one transaction, so concurrent
	// inits serialize on the table lock instead of racing drop and add.
	if _, err := db.ExecContext(ctx, `
		ALTER TABLE schema_migration_events DROP CONSTRAINT IF EXISTS schema_migration_events_event_check;
		ALTER TABLE schema_migration_events ADD CONSTRAINT schema_migration_events_event_check
			CHECK (event IN ('apply','mark_reverted','adopted'))
	`); err != nil {
		return fmt.Errorf("widen schema_migration_events event check: %w", err)
	}
	_, err := db.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS idx_schema_migration_events_sequence
			ON schema_migration_events (sequence)
	`)
	return err
}

// GateCheck returns the number of pending migrations (and an error if > 0).
func GateCheck(ctx context.Context, db *sql.DB, registry *migration.Registry) (int, error) {
	ctx, span := Tracer().Start(ctx, SpanGate,
		trace.WithAttributes(
			attribute.String(AttrDBSystem, "postgresql"),
			attribute.String(AttrDBOperation, "gate"),
		),
	)
	defer span.End()

	applied, err := ledger.QueryApplied(ctx, db)
	if err != nil {
		return 0, err
	}
	pending := ledger.Pending(registry, applied)
	span.SetAttributes(attribute.Int(AttrPendingCount, len(pending)))
	if len(pending) > 0 {
		return len(pending), fmt.Errorf("gate: %d pending migration(s) — schema is not current", len(pending))
	}
	return 0, nil
}

// StateList returns all applied records.
func StateList(ctx context.Context, db *sql.DB) ([]migration.AppliedRecord, error) {
	return ledger.QueryApplied(ctx, db)
}

// Drift compares the live schema_migrations table against the registry.
func Drift(ctx context.Context, db *sql.DB, registry *migration.Registry) ([]string, error) {
	applied, err := ledger.QueryApplied(ctx, db)
	if err != nil {
		return nil, err
	}

	var drifts []string
	for _, e := range ledger.Reconcile(registry.All(), applied, nil) {
		if err := ledger.EntryProblem(e, true); err != nil {
			drifts = append(drifts, err.Error())
		}
	}
	return drifts, nil
}

// ValidateLockFile checks that db.lock is consistent with the registry checksums.
func ValidateLockFile(lockFilePath string, registry *migration.Registry) error {
	data, err := os.ReadFile(lockFilePath) // #nosec G304 -- operator-configured lock file path
	if err != nil {
		return fmt.Errorf("validate: read %s: %w", lockFilePath, err)
	}

	type entry struct {
		ID       string `yaml:"id"`
		Name     string `yaml:"name"`
		Checksum string `yaml:"checksum"`
	}
	var lf struct {
		Applied []entry `yaml:"applied"`
	}
	if err := yaml.Unmarshal(data, &lf); err != nil {
		return fmt.Errorf("validate: parse %s: %w", lockFilePath, err)
	}

	applied := make([]migration.AppliedRecord, 0, len(lf.Applied))
	for _, a := range lf.Applied {
		if _, _, _, _, err := migration.DecodeID(a.ID); err != nil {
			return fmt.Errorf("validate: invalid ID %q in db.lock: %w", a.ID, err)
		}
		applied = append(applied, migration.AppliedRecord{ID: a.ID, Name: a.Name, Checksum: a.Checksum})
	}
	if err := ledger.Verify(ledger.Reconcile(registry.All(), applied, nil)); err != nil {
		return fmt.Errorf("validate: db.lock: %w", err)
	}
	return nil
}
