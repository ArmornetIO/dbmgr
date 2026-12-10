// Package generate writes the next migration from a schema diff: the SQL
// that turns the ledger's schema into the live one, a header naming every
// table it touches, a derived @rollback line, and the analyzer's findings for
// review before anything is written.
package generate
