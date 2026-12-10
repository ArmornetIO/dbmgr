package drift_test

import (
	"context"
	"database/sql"
	"log"

	"github.com/ArmornetIO/dbmgr/drift"
	"github.com/ArmornetIO/dbmgr/migration"
)

func ExampleTakeSnapshot() {
	var liveDB, shadowDB, stagingDB *sql.DB // opened by the host
	chain := new(migration.Registry)

	snap, err := drift.TakeSnapshot(context.Background(), drift.SnapshotSources{
		Live:     liveDB,
		Shadow:   shadowDB, // nil: Missing["drift"] is "no shadow database configured"
		Registry: chain,
		Envs:     map[string]*sql.DB{"staging": stagingDB},
	})
	if err != nil {
		log.Fatal(err)
	}
	for section, why := range snap.Missing {
		log.Printf("%s not taken: %s", section, why)
	}
}
