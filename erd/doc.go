// Package erd models a Postgres schema: Introspect reads one into an ERD,
// Compare diffs two and writes the ALTER statements between them, and
// captures store an ERD in the database (as Apache Arrow) to compare later.
package erd
