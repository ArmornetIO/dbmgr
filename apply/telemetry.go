package apply

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

const tracerName = "dbmgr"

// Tracer is the OpenTelemetry tracer every dbmgr span starts from, read from
// the global provider the host configured.
func Tracer() trace.Tracer {
	return otel.Tracer(tracerName)
}

const (
	SpanApply          = "db.model.apply"
	SpanMigration      = "db.model.migration"
	SpanLockAcquire    = "db.model.lock.acquire"
	SpanLockRelease    = "db.model.lock.release"
	SpanChecksumVerify = "db.model.checksum.verify"
	SpanGate           = "db.model.gate"
	SpanLedgerERD      = "db.model.ledger_erd" // shadow ledger replay + introspect
	SpanDrift          = "db.model.drift"      // live-vs-ledger drift comparison
	SpanSquash         = "db.model.squash"
	SpanSquashProve    = "db.model.squash.prove" // both shadow replays + the comparison
)

const (
	AttrDBSystem            = "db.system"
	AttrDBOperation         = "db.operation"
	AttrMigrationSequence   = "db.migration.sequence"
	AttrMigrationName       = "db.migration.name"
	AttrMigrationType       = "db.migration.type"
	AttrMigrationChecksum   = "db.migration.checksum"
	AttrSchemaVersionBefore = "db.schema.version_before"
	AttrSchemaVersionAfter  = "db.schema.version_after"
	AttrPlanSHA             = "db.plan.sha"
	AttrPendingCount        = "db.model.pending_count"
	AttrLedgerReplayed      = "db.model.ledger.replayed" // true = shadow was wiped+replayed, false = marker cache hit
)

const (
	EventLockAcquired        = "lock.acquired"
	EventLockReleased        = "lock.released"
	EventChecksumVerified    = "checksum.verified"
	EventMigrationCommitted  = "migration.committed"
	EventMigrationRolledBack = "migration.rolled_back"
	EventDBLockCommitted     = "db_lock.committed"
	EventBaselineAdopted     = "baseline.adopted"
)

// Metrics holds all OTLP instruments for dbmgr operations.
type Metrics struct {
	MigrationsApplied metric.Int64Counter
	MigrationsFailed  metric.Int64Counter
	MigrationDuration metric.Float64Histogram
	PendingMigrations metric.Int64Gauge
	LockWaitDuration  metric.Float64Histogram
	SchemaDriftCount  metric.Int64Gauge
	Health            metric.Int64Gauge
}

// NewMetrics creates and registers all instruments against mp.
func NewMetrics(mp metric.MeterProvider) (*Metrics, error) {
	m := mp.Meter(tracerName)

	applied, err := m.Int64Counter(
		"dbmgr.migrations_applied_total",
		metric.WithDescription("Successful migrations applied"),
		metric.WithUnit("{migration}"),
	)
	if err != nil {
		return nil, err
	}

	failed, err := m.Int64Counter(
		"dbmgr.migrations_failed_total",
		metric.WithDescription("Migrations that failed and rolled back"),
		metric.WithUnit("{migration}"),
	)
	if err != nil {
		return nil, err
	}

	migDuration, err := m.Float64Histogram(
		"dbmgr.migration_duration_ms",
		metric.WithDescription("Wall-clock time per migration"),
		metric.WithUnit("ms"),
	)
	if err != nil {
		return nil, err
	}

	pending, err := m.Int64Gauge(
		"dbmgr.pending_migrations",
		metric.WithDescription("Registered but not yet applied migrations"),
		metric.WithUnit("{migration}"),
	)
	if err != nil {
		return nil, err
	}

	lockWait, err := m.Float64Histogram(
		"dbmgr.lock_wait_duration_ms",
		metric.WithDescription("Time waiting for pg_advisory_lock"),
		metric.WithUnit("ms"),
	)
	if err != nil {
		return nil, err
	}

	drift, err := m.Int64Gauge(
		"dbmgr.schema_drift_count",
		metric.WithDescription("Objects diverging from DBML desired state"),
		metric.WithUnit("{object}"),
	)
	if err != nil {
		return nil, err
	}

	health, err := m.Int64Gauge(
		"dbmgr.health",
		metric.WithDescription("1=healthy, 0=unhealthy"),
		metric.WithUnit("1"),
	)
	if err != nil {
		return nil, err
	}

	return &Metrics{
		MigrationsApplied: applied,
		MigrationsFailed:  failed,
		MigrationDuration: migDuration,
		PendingMigrations: pending,
		LockWaitDuration:  lockWait,
		SchemaDriftCount:  drift,
		Health:            health,
	}, nil
}

// StartApplySpan opens a db.model.apply root span.
func StartApplySpan(ctx context.Context, op, versionBefore, versionAfter string) (context.Context, trace.Span) {
	return Tracer().Start(ctx, SpanApply,
		trace.WithAttributes(
			attribute.String(AttrDBSystem, "postgresql"),
			attribute.String(AttrDBOperation, op),
			attribute.String(AttrSchemaVersionBefore, versionBefore),
			attribute.String(AttrSchemaVersionAfter, versionAfter),
		),
	)
}

// StartMigrationSpan opens a db.model.migration child span.
func StartMigrationSpan(ctx context.Context, seq int, name, migType, checksum string) (context.Context, trace.Span) {
	return Tracer().Start(ctx, SpanMigration,
		trace.WithAttributes(
			attribute.String(AttrDBSystem, "postgresql"),
			attribute.Int(AttrMigrationSequence, seq),
			attribute.String(AttrMigrationName, name),
			attribute.String(AttrMigrationType, migType),
			attribute.String(AttrMigrationChecksum, checksum),
		),
	)
}
