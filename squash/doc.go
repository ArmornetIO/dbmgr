// Package squash folds a migration chain into one baseline migration and
// proves the baseline builds the same database the chain did, by replaying
// both into the shadow database and comparing schema, rows, sequences and
// dumped DDL. It writes nothing; the caller writes the file once Proof.OK().
package squash
