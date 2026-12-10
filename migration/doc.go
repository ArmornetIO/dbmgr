// Package migration is the migration chain: a migration file and its
// header, the sources that load files, and the Registry that orders them by
// sequence. It does no database I/O. Everything else in dbmgr reads a
// Registry; see README.md for the header format and the rules a chain keeps.
package migration
