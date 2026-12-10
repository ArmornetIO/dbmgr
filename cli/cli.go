// Package cli is the complete dbmgr command surface.
//
// The same dispatcher backs both the standalone `dbmgr` binary and any host
// that embeds it as a subcommand — the command language is defined once, here,
// so the two can never drift. A host supplies its migrations and a few workflow
// behaviours through Config and may add its own subcommands via Config.Extra.
package cli

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/ArmornetIO/dbmgr/apply"

	"github.com/ArmornetIO/dbmgr/ledger"

	"github.com/ArmornetIO/dbmgr/erd"
	"github.com/ArmornetIO/dbmgr/migration"
)

// Command is a host-supplied subcommand. Returning a non-nil error prints it
// and exits non-zero.
type Command struct {
	// Summary is the one-line description shown in help.
	Summary string
	// Run receives the arguments following the subcommand name.
	Run func(ctx context.Context, args []string) error
}

// Config wires the host into the command surface.
type Config struct {
	// Name is the binary name used in usage output ("dbmgr", "myapp db").
	Name string

	// Registry is the host's migration set. Required.
	Registry *migration.Registry

	// OpenDB returns a live connection. Required. Every command that needs a
	// database calls it; the caller owns pooling and driver registration.
	OpenDB func() (*sql.DB, error)

	// OpenShadowDB returns the scratch database used to replay the ledger for
	// drift and diff. Optional — those commands report a clear error without it.
	OpenShadowDB func() (*sql.DB, error)

	// ShadowURL is the same scratch database as a postgres:// URL. `schema
	// squash` needs it because pg_dump takes connection parameters, which an
	// opened *sql.DB does not expose. Optional; --shadow-url overrides it.
	ShadowURL string

	// MigrationsDir is the on-disk migrations directory `schema squash`
	// writes the baseline into and removes the replaced files from. The
	// registry is usually embedded, so it cannot say where its files live.
	// Optional; --dir overrides it.
	MigrationsDir string

	// Validate checks the migrations on disk against the registry before planning.
	// Optional but strongly recommended; without it drifted migrations plan silently.
	Validate func(*migration.Registry) error

	// LockWriter persists the applied-state record after a successful apply.
	// Optional — nil writes nothing.
	LockWriter ledger.LockWriter

	// Build identifies the revision stamped on applied migrations.
	Build ledger.BuildInfo

	// AdvisoryLockID namespaces the Postgres advisory lock. Zero uses dbmgr's default.
	AdvisoryLockID int64

	// AppliedBy is recorded in each schema_migrations row.
	AppliedBy string

	// Schema is the introspection schema. Empty means "public".
	Schema string

	// Grouper groups the tables in `erd` and `capture show` output. Nil puts
	// them all in one "other" group.
	Grouper erd.Grouper

	// HealthInterval is the poll period for `health` in sidecar mode.
	// Zero uses 30s.
	HealthInterval time.Duration

	// Extra registers host-specific subcommands, e.g. a seed command.
	Extra map[string]Command

	// Help is appended to the usage text. The host says here how it is given
	// its database and migrations, since this package reads neither flags nor
	// the environment for them.
	Help string

	// Out and Err default to os.Stdout / os.Stderr.
	Out io.Writer
	Err io.Writer
}

func (c *Config) out() io.Writer {
	if c.Out != nil {
		return c.Out
	}
	return os.Stdout
}

func (c *Config) err() io.Writer {
	if c.Err != nil {
		return c.Err
	}
	return os.Stderr
}

func (c *Config) name() string {
	if c.Name != "" {
		return c.Name
	}
	return "dbmgr"
}

func (c *Config) schema() string {
	if c.Schema != "" {
		return c.Schema
	}
	return "public"
}

// healthInterval is the poll period shared by the two sidecar loops, `health`
// and `schema drift --watch`.
func (c *Config) healthInterval() time.Duration {
	if c.HealthInterval > 0 {
		return c.HealthInterval
	}
	return 30 * time.Second
}

func (c *Config) db() (*sql.DB, error) {
	if c.OpenDB == nil {
		return nil, fmt.Errorf("no database configured")
	}
	return c.OpenDB()
}

func (c *Config) shadow() (*sql.DB, error) {
	if c.OpenShadowDB == nil {
		return nil, fmt.Errorf("no shadow database configured — drift and diff replay the ledger into a scratch database")
	}
	return c.OpenShadowDB()
}

func (c *Config) planner(db *sql.DB) *apply.Planner {
	p := apply.NewPlanner(db, c.Registry).WithBuildInfo(c.Build)
	if c.Validate != nil {
		p = p.WithValidator(c.Validate)
	}
	return p
}

func (c *Config) runner(db *sql.DB) *apply.Runner {
	return apply.NewRunner(db, c.Registry, c.AdvisoryLockID, c.AppliedBy, nil).
		WithBuildInfo(c.Build).
		WithLockWriter(c.LockWriter)
}

// Run dispatches args (excluding the binary name) and returns a process exit
// code. It never calls os.Exit, so a host can embed it.
func Run(cfg Config, args []string) int {
	if cfg.Registry == nil {
		fmt.Fprintln(cfg.err(), "cli: no migration registry configured")
		return 2
	}
	if len(args) == 0 {
		usage(cfg)
		return 0
	}

	ctx := context.Background()
	verb := args[0]
	rest := args[1:]

	if cmd, ok := cfg.Extra[verb]; ok {
		return report(cfg, verb, cmd.Run(ctx, rest))
	}

	switch verb {
	case "-h", "--help", "help":
		usage(cfg)
		return 0
	case "init":
		return report(cfg, verb, cmdInit(ctx, cfg))
	case "schema":
		return runSchema(ctx, cfg, rest)
	case "state":
		return runState(ctx, cfg, rest)
	case "capture":
		return runCapture(ctx, cfg, rest)
	case "diff":
		return report(cfg, verb, cmdDiff(ctx, cfg, rest))
	case "drift":
		return report(cfg, verb, cmdDrift(ctx, cfg, rest))
	case "generate":
		return report(cfg, verb, cmdGenerate(ctx, cfg, rest))
	case "erd":
		return report(cfg, verb, cmdERD(ctx, cfg, rest))
	case "health":
		return report(cfg, verb, cmdHealth(ctx, cfg, rest))
	case "gate":
		return cmdGate(ctx, cfg)
	case "events":
		return report(cfg, verb, cmdEvents(ctx, cfg, rest))
	default:
		fmt.Fprintf(cfg.err(), "unknown subcommand %q\n\n", verb)
		usage(cfg)
		return 1
	}
}

func runSchema(ctx context.Context, cfg Config, args []string) int {
	if len(args) == 0 {
		usage(cfg)
		return 1
	}
	switch args[0] {
	case "plan":
		return report(cfg, "schema plan", cmdSchemaPlan(ctx, cfg, args[1:]))
	case "apply":
		return report(cfg, "schema apply", cmdSchemaApply(ctx, cfg, args[1:]))
	case "validate":
		return report(cfg, "schema validate", cmdSchemaValidate(ctx, cfg, args[1:]))
	case "drift":
		return report(cfg, "schema drift", cmdSchemaDrift(ctx, cfg, args[1:]))
	case "status":
		return report(cfg, "schema status", cmdStatus(ctx, cfg))
	case "mark-reverted":
		return report(cfg, "schema mark-reverted", cmdMarkReverted(ctx, cfg, args[1:]))
	case "squash":
		return report(cfg, "schema squash", cmdSchemaSquash(ctx, cfg, args[1:]))
	default:
		fmt.Fprintf(cfg.err(), "unknown schema subcommand %q\n\n", args[0])
		usage(cfg)
		return 1
	}
}

func runState(ctx context.Context, cfg Config, args []string) int {
	if len(args) == 0 {
		usage(cfg)
		return 1
	}
	switch args[0] {
	case "list":
		return report(cfg, "state list", cmdStateList(ctx, cfg))
	case "show":
		return report(cfg, "state show", cmdStateShow(ctx, cfg, args[1:]))
	case "pull":
		return report(cfg, "state pull", cmdStatePull(ctx, cfg, args[1:]))
	default:
		fmt.Fprintf(cfg.err(), "unknown state subcommand %q\n\n", args[0])
		usage(cfg)
		return 1
	}
}

func runCapture(ctx context.Context, cfg Config, args []string) int {
	if len(args) == 0 {
		return report(cfg, "capture", cmdCaptureCreate(ctx, cfg, nil))
	}
	switch args[0] {
	case "create":
		return report(cfg, "capture create", cmdCaptureCreate(ctx, cfg, args[1:]))
	case "list":
		return report(cfg, "capture list", cmdCaptureList(ctx, cfg))
	case "show":
		return report(cfg, "capture show", cmdCaptureShow(ctx, cfg, args[1:]))
	case "rm":
		return report(cfg, "capture rm", cmdCaptureRm(ctx, cfg, args[1:]))
	default:
		return report(cfg, "capture create", cmdCaptureCreate(ctx, cfg, args))
	}
}

// report prints err (if any) and maps it to an exit code.
//
// exitDrift is preserved as a distinct code because CI gates on it: `drift`
// exiting 2 means "differences found", not "the command failed".
func report(cfg Config, verb string, err error) int {
	if err == nil {
		return 0
	}
	if code, ok := err.(exitCode); ok {
		if code.msg != "" {
			fmt.Fprintln(cfg.out(), code.msg)
		}
		return code.code
	}
	fmt.Fprintf(cfg.err(), "%s %s: %v\n", cfg.name(), verb, err)
	return 1
}

// exitCode carries a non-error, non-zero outcome (drift found, gate blocked).
type exitCode struct {
	code int
	msg  string
}

func (e exitCode) Error() string { return e.msg }

func usage(cfg Config) {
	n := cfg.name()
	var extra []string
	for k, v := range cfg.Extra {
		extra = append(extra, fmt.Sprintf("  %-28s %s", k, v.Summary))
	}
	sort.Strings(extra)

	fmt.Fprintf(cfg.out(), `%s — database migration generation and reporting

USAGE
  %s <command> [flags]

SCHEMA
  init                         create the bookkeeping tables
  schema plan [-out FILE]      generate a signed plan artifact
  schema apply [PLANFILE]      apply pending migrations
  schema validate              verify the lock file against the registry
  schema status                per-migration ledger state
  schema drift [-out] [--watch]
                               registry vs. applied ledger; --watch polls as a sidecar
  schema mark-reverted SEQ     record an out-of-band revert
  schema squash [--dir DIR] [--shadow-url URL] [--live-url URL] [--dry-run]
                               fold every migration into one proven baseline

STATE
  state list                   applied migrations
  state show ID                one applied migration
  state pull [-out FILE]       write the lock file from live state

SCHEMA COMPARISON
  diff [-format text|json]     live schema vs. the replayed ledger
  drift                        exits 2 when differences are found
  erd [-out FILE]              introspect and emit the ERD
  capture create|list|show|rm  point-in-time schema captures
  generate --name NAME [--select T1,T2] [--write [--dir DIR] [--force]]
                               author a migration from the live-vs-ledger diff

OPERATIONS
  health [--once] [--interval] readiness check; polls as a sidecar without --once
  gate                         exit non-zero when migrations are pending
  events [-limit N]            the migration event ledger
`, n, n)

	if len(extra) > 0 {
		fmt.Fprintf(cfg.out(), "\n%s\n%s\n", strings.ToUpper(n)+" EXTRAS", strings.Join(extra, "\n"))
	}
	if cfg.Help != "" {
		fmt.Fprintf(cfg.out(), "\n%s\n", strings.TrimSpace(cfg.Help))
	}
}
