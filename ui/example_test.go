package ui_test

import (
	"context"
	"log"
	"net/http"
	"os"

	"github.com/ArmornetIO/dbmgr/drift"
	"github.com/ArmornetIO/dbmgr/migration"
	"github.com/ArmornetIO/dbmgr/ui"
)

func ExampleServe() {
	chain := new(migration.Registry)
	err := ui.Serve("127.0.0.1:8090", ui.Config{
		DBURL:     os.Getenv("DATABASE_URL"),
		ShadowURL: os.Getenv("SHADOW_DATABASE_URL"),
		Registry:  chain,
		Envs:      map[string]string{"staging": os.Getenv("STAGING_DATABASE_URL")},
	})
	log.Fatal(err)
}

// A host that holds no database credentials serves the console from the last
// snapshot something beside the database reported.
func ExampleSnapshotHandler() {
	var latestSnapshot func(context.Context) (*drift.Snapshot, error) // the host's store

	h := ui.SnapshotHandler(func(ctx context.Context) (*drift.Snapshot, error) {
		return latestSnapshot(ctx)
	}, nil)
	log.Fatal(http.ListenAndServe("127.0.0.1:8090", h))
}
