package ledger

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ArmornetIO/dbmgr/migration"
	"github.com/ArmornetIO/dbmgr/sqlutil"
)

// MigrationEvent is one row in the append-only schema_migration_events ledger
// Events record who did what to the migration chain and why; they
// are never updated or deleted. Reverts are forward-only — a reverting change
// is a NEW forward migration — so the event types are 'apply',
// 'mark_reverted' (an audited record of an out-of-band revert) and 'adopted'
// (a squash baseline recorded without running, because the database already
// holds the chain it replaced; Reason names that chain and its hash).
type MigrationEvent struct {
	ID         int64     `json:"id"`
	Sequence   int       `json:"sequence"`
	Name       string    `json:"name"`
	Event      string    `json:"event"`
	Actor      string    `json:"actor"`
	Reason     string    `json:"reason,omitempty"`
	Checksum   string    `json:"checksum,omitempty"`
	OccurredAt time.Time `json:"occurred_at"`
}

// Queryer is the subset of *sql.DB / *sql.Tx needed to append an event, so
// applyOne can write the ledger inside its per-migration transaction.
type Queryer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// AppendEvent inserts one event row. ID and OccurredAt are assigned by the
// database and not read back here — use QueryEvents for the full row.
func AppendEvent(ctx context.Context, q Queryer, ev MigrationEvent) error {
	_, err := q.ExecContext(ctx, `
		INSERT INTO schema_migration_events
			(sequence, name, event, actor, reason, checksum)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		ev.Sequence, ev.Name, ev.Event, ev.Actor, sqlutil.NullableString(ev.Reason), sqlutil.NullableString(ev.Checksum),
	)
	return err
}

// QueryEvents reads events for one sequence, oldest first. A negative
// sequence returns the full ledger.
func QueryEvents(ctx context.Context, db *sql.DB, sequence int) ([]MigrationEvent, error) {
	query := `
		SELECT id, sequence, name, event, actor, COALESCE(reason, ''), COALESCE(checksum, ''), occurred_at
		FROM schema_migration_events`
	var args []any
	if sequence >= 0 {
		query += ` WHERE sequence = $1`
		args = append(args, sequence)
	}
	query += ` ORDER BY occurred_at, id`

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MigrationEvent
	for rows.Next() {
		var ev MigrationEvent
		if err := rows.Scan(&ev.ID, &ev.Sequence, &ev.Name, &ev.Event, &ev.Actor, &ev.Reason, &ev.Checksum, &ev.OccurredAt); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// MarkReverted appends a 'mark_reverted' event for an applied migration. It
// does NOT touch schema_migrations — the ledger is append-only and reverts
// are forward-only; this records that a migration's effect was undone
// out-of-band (manual recovery, or superseded by a later forward migration).
func MarkReverted(ctx context.Context, db *sql.DB, reg *migration.Registry, sequence int, actor, reason string) (MigrationEvent, error) {
	if reason == "" {
		return MigrationEvent{}, fmt.Errorf("mark-reverted: --reason is required — the event must say why")
	}

	applied, err := QueryApplied(ctx, db)
	if err != nil {
		return MigrationEvent{}, fmt.Errorf("mark-reverted: query applied migrations: %w", err)
	}
	name := ""
	found := false
	for _, a := range applied {
		_, seq, _, _, decErr := migration.DecodeID(a.ID)
		if decErr == nil && seq == sequence {
			name = a.Name
			found = true
			break
		}
	}
	if !found {
		return MigrationEvent{}, fmt.Errorf("mark-reverted: migration %d is not applied — nothing to revert", sequence)
	}
	if name == "" {
		if m, ok := reg.Get(sequence); ok {
			name = m.Name
		}
	}

	ev := MigrationEvent{
		Sequence: sequence,
		Name:     name,
		Event:    "mark_reverted",
		Actor:    actor,
		Reason:   reason,
	}
	err = db.QueryRowContext(ctx, `
		INSERT INTO schema_migration_events
			(sequence, name, event, actor, reason, checksum)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING id, occurred_at`,
		ev.Sequence, ev.Name, ev.Event, ev.Actor, ev.Reason, sqlutil.NullableString(ev.Checksum),
	).Scan(&ev.ID, &ev.OccurredAt)
	if err != nil {
		return MigrationEvent{}, fmt.Errorf("mark-reverted: write event: %w", err)
	}
	return ev, nil
}

// Entry is one migration's consolidated status: registry metadata,
// applied-row attribution, and its event history.
type Entry struct {
	Sequence            int              `json:"sequence"`
	Name                string           `json:"name"`
	State               State            `json:"state"`
	Checksum            string           `json:"checksum"`
	HasRollback         bool             `json:"has_rollback"`
	RollbackNotPossible bool             `json:"rollback_not_possible"`
	AppliedBy           string           `json:"applied_by,omitempty"`
	Events              []MigrationEvent `json:"events,omitempty"`
	// Detail says why a baseline is behind and what to do about it.
	Detail string `json:"detail,omitempty"`
}

// Status joins the registry, schema_migrations, and the event ledger into one
// per-migration status table, sorted by sequence.
func Status(ctx context.Context, db *sql.DB, reg *migration.Registry) ([]Entry, error) {
	applied, err := QueryApplied(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("status: query applied migrations: %w", err)
	}
	events, err := QueryEvents(ctx, db, -1)
	if err != nil {
		return nil, fmt.Errorf("status: query events: %w", err)
	}
	return Reconcile(reg.All(), applied, events), nil
}

// QueryApplied reads all rows from schema_migrations ordered by id.
func QueryApplied(ctx context.Context, db *sql.DB) ([]migration.AppliedRecord, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, name, migration_type, checksum, applied_by,
		       COALESCE(duration_ms, 0), COALESCE(plan_sha, '')
		FROM schema_migrations
		ORDER BY id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []migration.AppliedRecord
	for rows.Next() {
		var r migration.AppliedRecord
		var migType string
		if err := rows.Scan(&r.ID, &r.Name, &migType, &r.Checksum, &r.AppliedBy, &r.DurationMs, &r.PlanSHA); err != nil {
			return nil, err
		}
		r.Type = migration.Type(migType)
		out = append(out, r)
	}
	return out, rows.Err()
}
