package generate_test

import (
	"context"
	"database/sql"
	"log"

	"github.com/ArmornetIO/dbmgr/drift"
	"github.com/ArmornetIO/dbmgr/generate"
	"github.com/ArmornetIO/dbmgr/migration"
)

func ExampleFromDiff() {
	var liveDB, shadowDB *sql.DB // opened by the host
	chain := new(migration.Registry)

	report, err := drift.AgainstLedger(context.Background(), liveDB, shadowDB, chain, "public")
	if err != nil {
		log.Fatal(err)
	}
	f, err := generate.FromDiff(chain, report.Diff, nil, "add_widget_color")
	if err != nil {
		log.Fatal(err) // a gap in the sequence numbers, or nothing to generate
	}
	if f.NeedsReview {
		// show f.SQLFile and f.Warnings to a person before writing
		return
	}
	if _, err := f.Write("migrations"); err != nil {
		log.Fatal(err)
	}
}
