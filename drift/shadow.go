package drift

// Shadow-database ledger replay — materializes what the migration ledger SAYS
// the schema should be, so it can be compared against what the live schema
// actually IS (real structural drift, not just checksum drift).
//
// The shadow database is ALWAYS a dedicated, explicitly-provided database that
// has claimed itself as one (claimShadow) — dbmgr never runs CREATE DATABASE,
// and never wipes a database that holds tables without that claim. Replay is:
// DROP SCHEMA public CASCADE; CREATE SCHEMA public; then apply the full
// registered migration chain. A marker table caches the ledger hash so an
// unchanged registry skips the wipe+replay entirely.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/ArmornetIO/dbmgr/apply"
	"github.com/ArmornetIO/dbmgr/erd"
	"github.com/ArmornetIO/dbmgr/ledger"
	"github.com/ArmornetIO/dbmgr/migration"
	"github.com/lib/pq"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ShadowMarkerTable holds one row recording the last replayed ledger hash.
// It lives in the shadow database's public schema alongside the replayed
// tables, so the wipe removes it too; it is recreated after a successful
// replay.
const ShadowMarkerTable = "dbmgr_shadow_marker"

// bookkeepingTables are migration-infrastructure tables — dbmgr's own
// ledger, the shadow marker, and legacy goose state. They are never schema
// drift and are excluded from both sides of every ledger comparison.
var bookkeepingTables = map[string]bool{
	"schema_migrations":       true,
	"schema_migration_events": true,
	ShadowMarkerTable:         true,
	"goose_db_version":        true,
}

// BookkeepingTables returns the names of dbmgr's own tables, which are never
// schema drift and never part of a baseline.
func BookkeepingTables() []string {
	return slices.Sorted(maps.Keys(bookkeepingTables))
}

// LedgerHash is the SHA-256 hex digest over every registered migration's
// sequence and checksum, in sequence order (Registry.All() is sorted). Any
// added, removed, or edited migration changes the hash and invalidates the
// shadow marker.
func LedgerHash(reg *migration.Registry) string {
	h := sha256.New()
	for _, m := range reg.All() {
		fmt.Fprintf(h, "%d:%s\n", m.Sequence, m.Checksum)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// LedgerERD returns the schema model the registry's migration chain produces,
// by replaying the full chain into the shadow database and introspecting the
// result. When the shadow's marker already records the current ledger hash the
// replay is skipped and the existing shadow schema is introspected directly.
//
// The shadow database is wiped (DROP SCHEMA public CASCADE) on every replay —
// callers must pass a database that holds nothing worth keeping. Replay always
// targets the public schema; schema selects what is introspected afterward.
//
// The replay runner installs no LockWriter, so a shadow replay cannot write or
// commit a lock file regardless of how the caller is configured.
//
// Bookkeeping tables (schema_migrations, schema_migration_events, the marker
// itself, goose_db_version) are excluded from the returned ERD.
func LedgerERD(ctx context.Context, shadowDB *sql.DB, reg *migration.Registry, schema string) (*erd.ERD, error) {
	ctx, span := apply.Tracer().Start(ctx, apply.SpanLedgerERD,
		trace.WithAttributes(attribute.String(apply.AttrDBSystem, "postgresql")))
	defer span.End()

	want := LedgerHash(reg)
	if have, err := shadowMarkerHash(ctx, shadowDB); err == nil && have == want {
		// Marker cache hit — skip the wipe+replay, just introspect the shadow.
		span.SetAttributes(attribute.Bool(apply.AttrLedgerReplayed, false))
		return shadowIntrospect(ctx, shadowDB, schema)
	}
	span.SetAttributes(attribute.Bool(apply.AttrLedgerReplayed, true))

	if err := claimShadow(ctx, shadowDB); err != nil {
		return nil, err
	}

	// Marker missing, stale, or unreadable — wipe and replay. The marker table
	// lives in public, so the schema drop removes it along with everything
	// else; it is only rewritten after the chain applies cleanly, so a failed
	// replay leaves no marker and the next call replays again.
	if _, err := shadowDB.ExecContext(ctx, "DROP SCHEMA public CASCADE"); err != nil {
		return nil, fmt.Errorf("shadow: drop schema: %w", err)
	}
	if _, err := shadowDB.ExecContext(ctx, "CREATE SCHEMA public"); err != nil {
		return nil, fmt.Errorf("shadow: create schema: %w", err)
	}
	if err := apply.InitSchema(ctx, shadowDB); err != nil {
		return nil, fmt.Errorf("shadow: init schema: %w", err)
	}
	// Advisory lock 0 selects the runner's default. The lock is scoped to the
	// shadow database's Postgres instance session, so it cannot contend with
	// an apply running against the live database.
	runner := apply.NewRunner(shadowDB, reg, 0, "dbmgr-shadow", nil)
	if err := runner.Apply(ctx, nil); err != nil {
		return nil, fmt.Errorf("shadow: replay migration chain: %w", err)
	}
	if err := writeShadowMarker(ctx, shadowDB, want); err != nil {
		return nil, fmt.Errorf("shadow: write marker: %w", err)
	}
	return shadowIntrospect(ctx, shadowDB, schema)
}

// ShadowClaim is the database comment that marks a database as a dbmgr shadow,
// the only kind dbmgr will wipe. It is a DATABASE comment rather than a row
// because it has to survive the DROP SCHEMA it authorizes.
const ShadowClaim = "dbmgr:shadow"

// ErrNotShadow refuses a wipe of a database that never declared itself a shadow.
var ErrNotShadow = errors.New("shadow: refusing to wipe a database that is not a dbmgr shadow")

// claimShadow is the gate in front of the wipe, and it is closed by default: a
// URL pointing at the wrong database must not be able to destroy it. Being
// "not the live DB" is not enough — a pasted prod URL is also not the live DB.
// So a database passes only if it carries ShadowClaim, or is empty, in which
// case it is claimed now and nothing is lost by wiping it.
func claimShadow(ctx context.Context, db *sql.DB) error {
	var name, comment string
	if err := db.QueryRowContext(ctx, `
		SELECT datname, coalesce(shobj_description(oid, 'pg_database'), '')
		FROM pg_database WHERE datname = current_database()
	`).Scan(&name, &comment); err != nil {
		return fmt.Errorf("shadow: read claim: %w", err)
	}
	if comment == ShadowClaim {
		return nil
	}
	var relations int
	if err := db.QueryRowContext(ctx, `
		SELECT count(*) FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public'
	`).Scan(&relations); err != nil {
		return fmt.Errorf("shadow: inspect %q: %w", name, err)
	}
	if relations > 0 {
		return fmt.Errorf("%w: %q holds %d relation(s) in public and has no %q comment "+
			"(if it really is throwaway: COMMENT ON DATABASE %s IS '%s')",
			ErrNotShadow, name, relations, ShadowClaim, pq.QuoteIdentifier(name), ShadowClaim)
	}
	if _, err := db.ExecContext(ctx, `COMMENT ON DATABASE `+pq.QuoteIdentifier(name)+
		` IS '`+ShadowClaim+`'`); err != nil {
		return fmt.Errorf("shadow: claim %q: %w", name, err)
	}
	return nil
}

// shadowMarkerHash reads the shadow's recorded ledger hash. Any error (table
// missing on a fresh shadow, no row) means "no valid marker" to the caller.
func shadowMarkerHash(ctx context.Context, db *sql.DB) (string, error) {
	var h string
	err := db.QueryRowContext(ctx,
		`SELECT ledger_hash FROM dbmgr_shadow_marker LIMIT 1`).Scan(&h)
	return h, err
}

// writeShadowMarker records the replayed ledger hash, replacing any prior row.
func writeShadowMarker(ctx context.Context, db *sql.DB, hash string) error {
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS dbmgr_shadow_marker (
			ledger_hash TEXT        NOT NULL,
			replayed_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)
	`); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM dbmgr_shadow_marker`); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO dbmgr_shadow_marker (ledger_hash) VALUES ($1)`, hash)
	return err
}

// shadowIntrospect introspects the shadow schema and strips bookkeeping tables.
func shadowIntrospect(ctx context.Context, db *sql.DB, schema string) (*erd.ERD, error) {
	e, err := erd.Introspect(ctx, db, schema)
	if err != nil {
		return nil, fmt.Errorf("shadow: introspect: %w", err)
	}
	erdStripBookkeeping(e)
	return e, nil
}

// StripBookkeeping removes migration-infrastructure tables (schema_migrations,
// schema_migration_events, the shadow marker, legacy goose_db_version) from an
// ERD in place. Exported so comparison callers can strip introspected sources
// (live/env/capture) the same way LedgerERD already strips the ledger side —
// keeping bookkeeping tables from surfacing as spurious source-only/target-only
// drift. Idempotent.
func StripBookkeeping(e *erd.ERD) { erdStripBookkeeping(e) }

// erdStripBookkeeping removes bookkeeping tables — and any FK touching one —
// from the ERD in place, then drops groups no remaining table uses.
func erdStripBookkeeping(e *erd.ERD) {
	tables := e.Tables[:0]
	for _, t := range e.Tables {
		if !bookkeepingTables[t.Name] {
			tables = append(tables, t)
		}
	}
	e.Tables = tables

	fks := e.ForeignKeys[:0]
	for _, fk := range e.ForeignKeys {
		if !bookkeepingTables[fk.FromTable] && !bookkeepingTables[fk.ToTable] {
			fks = append(fks, fk)
		}
	}
	e.ForeignKeys = fks

	used := map[string]bool{}
	for _, t := range e.Tables {
		used[t.Group] = true
	}
	for g := range e.Groups {
		if !used[g] {
			delete(e.Groups, g)
		}
	}
}

// Report is the combined structural + ledger drift result: the ERD diff
// of live against the ledger replay, plus every migration's ledger status.
type Report struct {
	Diff     *erd.Diff      `json:"diff"`
	Ledger   []ledger.Entry `json:"ledger"`
	HasDrift bool           `json:"hasDrift"`
}

// AgainstLedger compares the live schema against the ledger replay
// (LedgerERD on the shadow database) and joins in the migration ledger status.
// The diff's source is live and its target is the ledger, so AlterSQL reads as
// "what would make the ledger match reality" and source_only means live-only.
//
// HasDrift is true when any table differs structurally, or when any ledger
// entry is in checksum_drift, orphan_applied, or reverted state. Pending
// migrations alone do not set HasDrift via the ledger — but an unapplied
// migration's tables surface as target_only structural drift anyway.
func AgainstLedger(ctx context.Context, liveDB, shadowDB *sql.DB, reg *migration.Registry, schema string) (*Report, error) {
	ctx, span := apply.Tracer().Start(ctx, apply.SpanDrift,
		trace.WithAttributes(attribute.String(apply.AttrDBSystem, "postgresql")))
	defer span.End()

	live, err := erd.Introspect(ctx, liveDB, schema)
	if err != nil {
		return nil, fmt.Errorf("drift: introspect live: %w", err)
	}
	erdStripBookkeeping(live)

	ledgerERD, err := LedgerERD(ctx, shadowDB, reg, schema)
	if err != nil {
		return nil, err
	}

	entries, err := ledger.Status(ctx, liveDB, reg)
	if err != nil {
		return nil, fmt.Errorf("drift: ledger status: %w", err)
	}

	report := &Report{
		Diff:   erd.Compare(live, ledgerERD),
		Ledger: entries,
	}
	for _, od := range report.Diff.Objects {
		if od.Class != erd.ChangeIdentical {
			report.HasDrift = true
			break
		}
	}
	for _, e := range entries {
		rule, err := ledger.RuleFor(e.State)
		if err != nil {
			return nil, fmt.Errorf("drift: %w", err)
		}
		if rule.Drift {
			report.HasDrift = true
		}
	}
	return report, nil
}
