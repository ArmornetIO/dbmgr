package cli

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/ArmornetIO/dbmgr/apply"

	"github.com/ArmornetIO/dbmgr/ledger"

	"github.com/ArmornetIO/dbmgr/migration"
)

func cmdInit(ctx context.Context, cfg Config) error {
	db, err := cfg.db()
	if err != nil {
		return err
	}
	defer db.Close()
	if err := apply.InitSchema(ctx, db); err != nil {
		return err
	}
	fmt.Fprintln(cfg.out(), "schema_migrations table ready")
	return nil
}

func cmdSchemaPlan(ctx context.Context, cfg Config, args []string) error {
	fs := newFlags(args)
	outFile := fs.str("-out")
	target := fs.str("-target")
	if fs.str("--revert") != "" || fs.str("--target-lock") != "" {
		return fmt.Errorf("--revert / --target-lock: not yet implemented")
	}

	db, err := cfg.db()
	if err != nil {
		return err
	}
	defer db.Close()

	planner := cfg.planner(db)
	forward, rollback, err := planner.Plan(ctx, target)
	if err != nil {
		return err
	}
	// A plan that cannot execute is worse than no plan: it passes review and
	// then fails mid-apply. Prove the SQL runs before writing the artifact.
	if err := planner.DryRun(ctx, forward); err != nil {
		return fmt.Errorf("dry-run failed (SQL will not apply cleanly): %w", err)
	}
	return writePlan(cfg, forward, rollback, outFile)
}

func writePlan(cfg Config, forward, rollback *migration.PlanArtifact, outFile string) error {
	b, err := yaml.Marshal(forward)
	if err != nil {
		return fmt.Errorf("marshal plan: %w", err)
	}
	if outFile == "" {
		_, err := cfg.out().Write(b)
		return err
	}
	if err := os.WriteFile(outFile, b, 0o644); err != nil { // #nosec G306 -- generated plan, committed; 0644 is correct
		return fmt.Errorf("write plan: %w", err)
	}
	fmt.Fprintf(cfg.out(), "plan written to %s\n", outFile)

	if rollback != nil {
		rb, _ := yaml.Marshal(rollback)
		rollbackFile := outFile + ".rollback"
		if err := os.WriteFile(rollbackFile, rb, 0o644); err != nil { // #nosec G306 -- generated rollback, committed; 0644 is correct
			return fmt.Errorf("write rollback plan: %w", err)
		}
		fmt.Fprintf(cfg.out(), "rollback plan written to %s\n", rollbackFile)
	}
	return nil
}

func cmdSchemaApply(ctx context.Context, cfg Config, args []string) error {
	fs := newFlags(args)
	planFile := fs.positional()
	_ = fs.str("-target") // accepted for compatibility; apply follows the plan
	if fs.bool("--rollback") {
		return fmt.Errorf("--rollback: not yet implemented (generate a rollback plan with `schema plan -out FILE` and apply FILE.rollback)")
	}

	db, err := cfg.db()
	if err != nil {
		return err
	}
	defer db.Close()

	var plan *migration.PlanArtifact
	if planFile != "" {
		b, err := os.ReadFile(planFile) // #nosec G304 -- CLI operator's plan file
		if err != nil {
			return fmt.Errorf("read plan file: %w", err)
		}
		plan = &migration.PlanArtifact{}
		if err := yaml.Unmarshal(b, plan); err != nil {
			return fmt.Errorf("parse plan file: %w", err)
		}
	}

	if err := cfg.runner(db).Apply(ctx, plan); err != nil {
		return err
	}
	fmt.Fprintln(cfg.out(), "apply complete")
	return nil
}

func cmdSchemaValidate(ctx context.Context, cfg Config, args []string) error {
	fs := newFlags(args)
	lockPath := fs.str("-lock")
	if lockPath == "" {
		lockPath = "db.lock"
	}
	if err := apply.ValidateLockFile(lockPath, cfg.Registry); err != nil {
		return err
	}
	fmt.Fprintf(cfg.out(), "%s is consistent with the registry\n", lockPath)
	return nil
}

// cmdSchemaDrift compares the applied ledger against the registry.
//
// --watch turns it into a sidecar: it polls forever at cfg.HealthInterval and
// never returns, so the exit-2 contract does not apply. Without --watch it is a
// single shot that exits 2 on drift, which is what CI gates on.
func cmdSchemaDrift(ctx context.Context, cfg Config, args []string) error {
	fs := newFlags(args)
	watch := fs.bool("--watch")
	outPath := fs.str("-out")

	db, err := cfg.db()
	if err != nil {
		return err
	}
	defer db.Close()

	for {
		drifts, err := apply.Drift(ctx, db, cfg.Registry)
		if err != nil {
			return err
		}
		if err := reportDrift(cfg, drifts, outPath); err != nil {
			return err
		}
		if !watch {
			if len(drifts) > 0 {
				return exitCode{code: 2}
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(cfg.healthInterval()):
		}
	}
}

// reportDrift writes the findings to outPath as YAML, or to stdout when no file
// was given. The file is rewritten in full each pass so a --watch sidecar's
// output is always the current state rather than an append-only log.
func reportDrift(cfg Config, drifts []string, outPath string) error {
	if outPath != "" {
		b, err := yaml.Marshal(drifts)
		if err != nil {
			return err
		}
		return os.WriteFile(outPath, b, 0o644) // #nosec G306 -- generated schema artifact, committed; 0644 is correct
	}
	if len(drifts) == 0 {
		fmt.Fprintln(cfg.out(), "no drift: applied ledger matches the registry")
		return nil
	}
	for _, d := range drifts {
		fmt.Fprintln(cfg.out(), d)
	}
	return nil
}

func cmdStatus(ctx context.Context, cfg Config) error {
	db, err := cfg.db()
	if err != nil {
		return err
	}
	defer db.Close()

	entries, err := ledger.Status(ctx, db, cfg.Registry)
	if err != nil {
		return err
	}

	fmt.Fprintf(cfg.out(), "  %4s  %-44s  %-16s  %-8s  %-8s  %s\n",
		"SEQ", "NAME", "STATE", "CHECKSUM", "ROLLBACK", "EVENTS")
	for _, e := range entries {
		checksum := e.Checksum
		if len(checksum) > 8 {
			checksum = checksum[:8]
		}
		rollback := "—"
		if e.HasRollback {
			rollback = "✓"
		} else if e.RollbackNotPossible {
			rollback = "n/p"
		}
		fmt.Fprintf(cfg.out(), "  %4d  %-44s  %-16s  %-8s  %-8s  %d\n",
			e.Sequence, e.Name, e.State, checksum, rollback, len(e.Events))
	}
	fmt.Fprintf(cfg.out(), "\n%s\n", ledger.Summarize(entries))
	for _, e := range entries {
		if e.Detail != "" {
			fmt.Fprintf(cfg.out(), "migration %d: %s\n", e.Sequence, e.Detail)
		}
	}
	return nil
}

func cmdMarkReverted(ctx context.Context, cfg Config, args []string) error {
	fs := newFlags(args)
	reason := fs.str("-reason")
	actor := fs.str("-actor")
	if actor == "" {
		actor = cfg.AppliedBy
	}
	seqArg := fs.positional()
	if seqArg == "" {
		return fmt.Errorf("usage: schema mark-reverted SEQUENCE -reason REASON")
	}
	seq, err := strconv.Atoi(seqArg)
	if err != nil {
		return fmt.Errorf("sequence must be a number, got %q", seqArg)
	}
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("-reason is required: a revert without a recorded reason is not auditable")
	}

	db, err := cfg.db()
	if err != nil {
		return err
	}
	defer db.Close()

	ev, err := ledger.MarkReverted(ctx, db, cfg.Registry, seq, actor, reason)
	if err != nil {
		return err
	}
	fmt.Fprintf(cfg.out(), "migration %04d marked reverted by %s\n", ev.Sequence, ev.Actor)
	return nil
}

// cmdHealth is both a one-shot check and a sidecar loop. Without --once it
// polls forever, which is the container-probe mode: exiting on the first
// failure would kill the sidecar the moment a migration is mid-flight.
func cmdHealth(ctx context.Context, cfg Config, args []string) error {
	fs := newFlags(args)
	once := fs.bool("--once")
	interval := cfg.healthInterval()
	if v := fs.str("--interval"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			interval = d
		}
	}

	db, err := cfg.db()
	if err != nil {
		if once {
			return exitCode{code: 1, msg: err.Error()}
		}
		return err
	}
	defer db.Close()

	check := func() bool {
		if err := apply.HealthCheck(ctx, db, cfg.Registry); err != nil {
			fmt.Fprintf(cfg.err(), "health: %v\n", err)
			return false
		}
		return true
	}

	for {
		ok := check()
		if once {
			if !ok {
				return exitCode{code: 1}
			}
			fmt.Fprintln(cfg.out(), "healthy: schema is at head")
			return nil
		}
		time.Sleep(interval)
	}
}

// cmdGate is the init-container check: exit non-zero while migrations are
// pending so a deploy cannot start against an out-of-date schema.
func cmdGate(ctx context.Context, cfg Config) int {
	db, err := cfg.db()
	if err != nil {
		fmt.Fprintf(cfg.err(), "%s gate: %v\n", cfg.name(), err)
		return 1
	}
	defer db.Close()

	n, err := apply.GateCheck(ctx, db, cfg.Registry)
	if err != nil {
		fmt.Fprintf(cfg.err(), "%s gate: %v\n", cfg.name(), err)
		return 1
	}
	if n > 0 {
		fmt.Fprintf(cfg.out(), "gate: %d migration(s) pending — schema is not at head\n", n)
		return 1
	}
	fmt.Fprintln(cfg.out(), "gate: schema is at head")
	return 0
}

func cmdEvents(ctx context.Context, cfg Config, args []string) error {
	fs := newFlags(args)
	limit := fs.intOr("-limit", 50)

	db, err := cfg.db()
	if err != nil {
		return err
	}
	defer db.Close()

	events, err := ledger.QueryEvents(ctx, db, limit)
	if err != nil {
		return err
	}
	for _, e := range events {
		fmt.Fprintf(cfg.out(), "%04d  %-16s %-20s %s\n", e.Sequence, e.Event, e.Actor, e.Name)
	}
	return nil
}

// ensure the sql import is used by the shared helper signature
var _ = (*sql.DB)(nil)
