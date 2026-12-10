package sqlutil_test

import (
	"fmt"

	"github.com/ArmornetIO/dbmgr/sqlutil"
)

func ExampleAnalyze() {
	for _, f := range sqlutil.Analyze(7, "CREATE INDEX orders_status ON orders (status);") {
		fmt.Println(f.Type, "→", f.Suggestion)
	}
	// Output: missing_concurrently → CREATE INDEX CONCURRENTLY orders_status ON orders (status)
}

func ExampleInvertSQL() {
	fmt.Println(sqlutil.InvertSQL(`CREATE TABLE widgets (id uuid PRIMARY KEY);
ALTER TABLE orders ADD COLUMN status text;
UPDATE orders SET status = 'new';`))
	// Output:
	// DROP TABLE IF EXISTS widgets;
	// ALTER TABLE orders DROP COLUMN IF EXISTS status;
	// -- TODO: manual rollback for: UPDATE orders SET status = 'new'
}
