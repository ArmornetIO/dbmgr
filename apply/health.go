package apply

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/ArmornetIO/dbmgr/migration"
)

// HealthCheck reports whether the database is ready to serve: the connection is
// reachable and no registered migrations are pending. It returns nil when
// healthy and a descriptive error otherwise, so callers (a CLI health loop, an
// init-container probe) decide how to surface it.
func HealthCheck(ctx context.Context, db *sql.DB, reg *migration.Registry) error {
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("db ping: %w", err)
	}
	if _, err := GateCheck(ctx, db, reg); err != nil {
		return err
	}
	return nil
}
