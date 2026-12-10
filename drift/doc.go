// Package drift compares the schema a database has with the schema its
// migrations describe. It replays the chain into a throwaway shadow database,
// introspects both, and diffs them; Snapshot gathers that and the ledger into
// one value a console can serve.
package drift
