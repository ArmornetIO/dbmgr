package apply_test

import (
	"context"
	"database/sql"
	"embed"
	"log"
	"os"

	_ "github.com/lib/pq"

	"github.com/ArmornetIO/dbmgr/apply"

	"github.com/ArmornetIO/dbmgr/migration"
)

// The chain is compiled into the binary, so the code and the schema it
// expects ship as one artifact and cannot be deployed apart.
//
//go:embed testdata/migrations/*.sql
var migrations embed.FS

// A service that migrates itself before it serves. Run every replica this
// way: the advisory lock lets one apply while the others wait, and they find
// nothing left to do.
func Example() {
	db, err := sql.Open("postgres", os.Getenv("DATABASE_URL"))
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	if err := migrate(context.Background(), db); err != nil {
		log.Fatal(err) // an edited or missing migration stops here, before any traffic
	}

	// serve(db)
}

// migrate brings db up to date, or refuses and changes nothing.
func migrate(ctx context.Context, db *sql.DB) error {
	chain := new(migration.Registry)
	src := migration.NewFSSource(migrations, "testdata/migrations")
	if err := chain.AddSource(src); err != nil {
		return err
	}
	if err := apply.InitSchema(ctx, db); err != nil {
		return err
	}
	runner := apply.NewRunner(db, chain, 0, "widgets-api", nil)
	return runner.Apply(ctx, nil)
}
