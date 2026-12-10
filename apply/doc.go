// Package apply changes a database: it plans the pending migrations, then
// runs them under a Postgres advisory lock, one transaction each, recording
// every one in the ledger. It also answers the read-only checks a deploy
// needs (GateCheck, HealthCheck, Drift) and owns dbmgr's telemetry.
package apply
