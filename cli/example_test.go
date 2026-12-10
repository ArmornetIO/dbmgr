package cli_test

import (
	"context"
	"database/sql"
	"log"
	"os"

	_ "github.com/lib/pq"

	"github.com/ArmornetIO/dbmgr/cli"
	"github.com/ArmornetIO/dbmgr/migration"
)

// Your binary, with dbmgr mounted as `myapp db`: every command, flag and exit
// code of the standalone CLI, over your migrations, beside your own commands.
func ExampleRun() {
	chain := new(migration.Registry)
	if err := chain.AddSource(migration.NewFSSource(os.DirFS("."), "migrations")); err != nil {
		log.Fatal(err)
	}

	if len(os.Args) > 1 && os.Args[1] == "db" {
		os.Exit(cli.Run(cli.Config{
			Name:          "myapp db",
			Registry:      chain,
			OpenDB:        openDB,
			MigrationsDir: "migrations", // where generate and squash write
			Extra: map[string]cli.Command{
				"seed": {Summary: "load the demo widgets", Run: seed},
			},
		}, os.Args[2:]))
	}
}

func openDB() (*sql.DB, error) { return sql.Open("postgres", os.Getenv("DATABASE_URL")) }

// seed is a host-only command; `myapp db seed` runs it like any other.
func seed(ctx context.Context, args []string) error {
	db, err := openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, `INSERT INTO widgets (name) VALUES ('sprocket'), ('flange')`)
	return err
}
