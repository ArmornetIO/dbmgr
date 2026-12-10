package migration_test

import (
	"embed"
	"log"

	"github.com/ArmornetIO/dbmgr/migration"
)

// In a service this is `//go:embed migrations/*.sql`, so the migrations ship
// inside the binary.
var files embed.FS

func ExampleNewFSSource() {
	chain := new(migration.Registry)
	if err := chain.AddSource(migration.NewFSSource(files, "migrations")); err != nil {
		log.Fatal(err) // a malformed header or a duplicate sequence
	}
}
