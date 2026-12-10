package erd

// Schema state captures — persistence for point-in-time ERD models. The meta
// row lives in schema_captures; the Arrow IPC payloads live decoupled in
// schema_capture_payloads so listing never touches the blobs. These are
// dbmgr-owned bookkeeping tables (like schema_migrations), not tenant data.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Capture payload part names, matching the schema_capture_payloads CHECK.
const (
	capturePartTables      = "tables"
	capturePartForeignKeys = "foreign_keys"
	captureFormatArrowIPC  = "arrow-ipc-stream"
)

// CaptureMeta is the summary row for one schema capture.
type CaptureMeta struct {
	ID            string    `json:"id"`
	Label         string    `json:"label"`
	Source        string    `json:"source"`
	SourceDetail  string    `json:"sourceDetail,omitempty"`
	SchemaName    string    `json:"schemaName"`
	SchemaVersion string    `json:"schemaVersion,omitempty"`
	TableCount    int       `json:"tableCount"`
	FKCount       int       `json:"fkCount"`
	CapturedBy    string    `json:"capturedBy,omitempty"`
	CapturedAt    time.Time `json:"capturedAt"`
}

// CreateCapture encodes the ERD and inserts the meta row plus both payload
// rows in one transaction. Fields left empty on meta are filled from the ERD
// (schema name, counts) or derived (schema version from the migration
// ledger). Returns the stored meta with ID and CapturedAt populated.
func CreateCapture(ctx context.Context, db *sql.DB, e *ERD, meta CaptureMeta) (CaptureMeta, error) {
	if e == nil {
		return CaptureMeta{}, fmt.Errorf("dbmgr: create capture: nil ERD")
	}
	tablesIPC, fksIPC, err := encodeERDArrow(e)
	if err != nil {
		return CaptureMeta{}, fmt.Errorf("dbmgr: create capture: %w", err)
	}

	if meta.SchemaName == "" {
		meta.SchemaName = e.Schema
	}
	if meta.SchemaName == "" {
		meta.SchemaName = "public"
	}
	if meta.Source == "" {
		meta.Source = "live"
	}
	meta.TableCount = len(e.Tables)
	meta.FKCount = len(e.ForeignKeys)
	if meta.SchemaVersion == "" {
		meta.SchemaVersion = captureSchemaVersion(ctx, db)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return CaptureMeta{}, fmt.Errorf("dbmgr: create capture: begin: %w", err)
	}
	defer tx.Rollback()

	err = tx.QueryRowContext(ctx, `
		INSERT INTO schema_captures
			(label, source, source_detail, schema_name, schema_version,
			 table_count, fk_count, captured_by)
		VALUES ($1, $2, NULLIF($3, ''), $4, NULLIF($5, ''), $6, $7, NULLIF($8, ''))
		RETURNING id, captured_at
	`, meta.Label, meta.Source, meta.SourceDetail, meta.SchemaName,
		meta.SchemaVersion, meta.TableCount, meta.FKCount, meta.CapturedBy,
	).Scan(&meta.ID, &meta.CapturedAt)
	if err != nil {
		return CaptureMeta{}, fmt.Errorf("dbmgr: create capture: insert meta: %w", err)
	}

	for _, p := range []struct {
		part    string
		payload []byte
	}{
		{capturePartTables, tablesIPC},
		{capturePartForeignKeys, fksIPC},
	} {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schema_capture_payloads (capture_id, part, format, payload)
			VALUES ($1, $2, $3, $4)
		`, meta.ID, p.part, captureFormatArrowIPC, p.payload); err != nil {
			return CaptureMeta{}, fmt.Errorf("dbmgr: create capture: insert %s payload: %w", p.part, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return CaptureMeta{}, fmt.Errorf("dbmgr: create capture: commit: %w", err)
	}
	return meta, nil
}

// captureSchemaVersion derives "major.NNNN" from the highest applied
// migration in schema_migrations (IDs are "major.NNNN.ulid.sha"). Best
// effort: returns "" when the ledger is unreadable or empty.
func captureSchemaVersion(ctx context.Context, db *sql.DB) string {
	var v sql.NullString
	err := db.QueryRowContext(ctx, `
		SELECT split_part(id, '.', 1) || '.' || split_part(id, '.', 2)
		FROM schema_migrations
		WHERE split_part(id, '.', 2) ~ '^[0-9]+$'
		ORDER BY split_part(id, '.', 2)::int DESC
		LIMIT 1
	`).Scan(&v)
	if err != nil || !v.Valid {
		return ""
	}
	return v.String
}

const captureMetaColumns = `
	id, label, source, COALESCE(source_detail, ''), schema_name,
	COALESCE(schema_version, ''), table_count, fk_count,
	COALESCE(captured_by, ''), captured_at`

func scanCaptureMeta(row interface{ Scan(...any) error }) (CaptureMeta, error) {
	var m CaptureMeta
	err := row.Scan(&m.ID, &m.Label, &m.Source, &m.SourceDetail, &m.SchemaName,
		&m.SchemaVersion, &m.TableCount, &m.FKCount, &m.CapturedBy, &m.CapturedAt)
	return m, err
}

// ListCaptures returns capture meta rows, newest first. Payload blobs are
// never read here.
func ListCaptures(ctx context.Context, db *sql.DB) ([]CaptureMeta, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT `+captureMetaColumns+`
		FROM schema_captures
		ORDER BY captured_at DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("dbmgr: list captures: %w", err)
	}
	defer rows.Close()

	var out []CaptureMeta
	for rows.Next() {
		m, err := scanCaptureMeta(rows)
		if err != nil {
			return nil, fmt.Errorf("dbmgr: list captures: scan: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dbmgr: list captures: %w", err)
	}
	return out, nil
}

// LoadCapture loads one capture's meta row and decodes its payloads back
// into an ERD.
func LoadCapture(ctx context.Context, db *sql.DB, id string) (*ERD, CaptureMeta, error) {
	meta, err := scanCaptureMeta(db.QueryRowContext(ctx, `
		SELECT `+captureMetaColumns+`
		FROM schema_captures
		WHERE id = $1
	`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, CaptureMeta{}, fmt.Errorf("dbmgr: load capture: %s: not found", id)
	}
	if err != nil {
		return nil, CaptureMeta{}, fmt.Errorf("dbmgr: load capture: meta: %w", err)
	}

	rows, err := db.QueryContext(ctx, `
		SELECT part, format, payload
		FROM schema_capture_payloads
		WHERE capture_id = $1
	`, meta.ID)
	if err != nil {
		return nil, CaptureMeta{}, fmt.Errorf("dbmgr: load capture: payloads: %w", err)
	}
	defer rows.Close()

	var tablesIPC, fksIPC []byte
	for rows.Next() {
		var part, format string
		var payload []byte
		if err := rows.Scan(&part, &format, &payload); err != nil {
			return nil, CaptureMeta{}, fmt.Errorf("dbmgr: load capture: scan payload: %w", err)
		}
		if format != captureFormatArrowIPC {
			return nil, CaptureMeta{}, fmt.Errorf("dbmgr: load capture: part %s has unsupported format %q", part, format)
		}
		switch part {
		case capturePartTables:
			tablesIPC = payload
		case capturePartForeignKeys:
			fksIPC = payload
		}
	}
	if err := rows.Err(); err != nil {
		return nil, CaptureMeta{}, fmt.Errorf("dbmgr: load capture: payloads: %w", err)
	}
	if tablesIPC == nil || fksIPC == nil {
		return nil, CaptureMeta{}, fmt.Errorf("dbmgr: load capture: %s: incomplete payloads", id)
	}

	e, err := decodeERDArrow(tablesIPC, fksIPC)
	if err != nil {
		return nil, CaptureMeta{}, fmt.Errorf("dbmgr: load capture: %w", err)
	}
	if e.Schema == "" {
		e.Schema = meta.SchemaName
	}
	return e, meta, nil
}

// DeleteCapture removes a capture; its payload rows cascade.
func DeleteCapture(ctx context.Context, db *sql.DB, id string) error {
	res, err := db.ExecContext(ctx, `DELETE FROM schema_captures WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("dbmgr: delete capture: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("dbmgr: delete capture: %s: not found", id)
	}
	return nil
}
