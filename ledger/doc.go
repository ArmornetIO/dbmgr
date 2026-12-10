// Package ledger is what a database has run: the schema_migrations rows, the
// append-only schema_migration_events history, and Reconcile, the one
// comparison of a Registry against those rows. Every decision about a
// migration's state is a Rule read from here; see README.md for the states.
package ledger
