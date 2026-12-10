package squash_test

import (
	"context"
	"database/sql"
	"log"
	"strings"

	"github.com/ArmornetIO/dbmgr/migration"
	"github.com/ArmornetIO/dbmgr/squash"
)

func ExampleSquash() {
	var shadowDB, liveDB *sql.DB // opened by the host
	shadowURL := "postgres://…/scratch"
	chain := new(migration.Registry)

	res, err := squash.Squash(context.Background(), shadowDB, chain, squash.Options{
		ShadowURL: shadowURL, // pg_dump needs a URL; an *sql.DB doesn't expose one
		LiveDB:    liveDB,    // optional: refuse when live has drifted
	})
	if err != nil {
		log.Fatal(err)
	}
	if !res.Proof.OK() {
		log.Fatalf("baseline differs from the chain:\n%s", strings.Join(res.Proof.Differences(), "\n"))
	}
	// write res.File as NNNN_baseline.sql; delete the files in res.Replaced
}
