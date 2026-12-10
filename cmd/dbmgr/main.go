// Command dbmgr is the standalone DBMGR CLI: database migration generation
// and reporting.
//
// It is the same command surface a host gets by embedding dbmgr/cli, with the
// migrations loaded from a directory on disk rather than compiled in.
package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"

	_ "github.com/lib/pq"

	"github.com/ArmornetIO/dbmgr/ledger"

	"github.com/ArmornetIO/dbmgr/cli"
	"github.com/ArmornetIO/dbmgr/migration"
	"github.com/ArmornetIO/dbmgr/ui"
)

// help covers what only this binary knows: its own commands and where it
// reads its connection settings from.
const help = `
STANDALONE
  ui [--addr HOST:PORT]        serve the console (default 127.0.0.1:8090)
  version                      print the build version

CONNECTION
  --db-url URL                 database                  (env DATABASE_URL)
  --shadow-url URL             scratch database for diff, drift, generate, squash
                                                         (env SHADOW_DATABASE_URL)
  --migrations DIR             migrations directory      (env DBMGR_MIGRATIONS, default "migrations")
                               erd and capture read only the database and need none

ENVIRONMENT
  DBMGR_ACTOR                  name recorded in the ledger (default "dbmgr")
  DBMGR_ADVISORY_LOCK_ID       integer advisory lock id
  DBMGR_ENV_<NAME>=URL         extra read-only environments for the console
`

// introspectOnly are the commands that read the live schema and never the
// migrations, so a missing migrations directory must not stop them.
var introspectOnly = map[string]bool{"erd": true, "capture": true}

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	// Global flags are stripped before subcommand dispatch so every command
	// sees the same connection settings.
	var dbURL, shadowURL, migrationsDir string
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--db-url", "-db-url":
			if i+1 < len(args) {
				dbURL, i = args[i+1], i+1
			}
		case "--shadow-url", "-shadow-url":
			if i+1 < len(args) {
				shadowURL, i = args[i+1], i+1
			}
		case "--migrations", "-migrations":
			if i+1 < len(args) {
				migrationsDir, i = args[i+1], i+1
			}
		default:
			rest = append(rest, args[i])
		}
	}

	dbURL = orEnv(dbURL, "DATABASE_URL")
	shadowURL = orEnv(shadowURL, "SHADOW_DATABASE_URL")
	migrationsDir = orEnv(migrationsDir, "DBMGR_MIGRATIONS")
	if migrationsDir == "" {
		migrationsDir = "migrations"
	}

	// version and help need no migrations and no database — requiring one to print
	// usage is the kind of paper cut that makes a tool feel broken.
	if len(rest) == 0 {
		return cli.Run(cli.Config{Name: "dbmgr", Registry: &migration.Registry{}, Help: help}, nil)
	}
	switch rest[0] {
	case "ui":
		// The console reads the migrations for its ledger, drift and environments
		// views, but missing ones are not fatal: those views explain themselves
		// and the schema diagram still works off introspection alone.
		reg, regErr := loadRegistry(migrationsDir)
		if regErr != nil {
			fmt.Fprintf(os.Stderr, "dbmgr ui: %v — ledger views will be empty\n", regErr)
			reg = nil
		}
		return runUI(rest[1:], ui.Config{
			DBURL:     dbURL,
			ShadowURL: shadowURL,
			Registry:  reg,
			Envs:      envURLs(),
		})
	case "version", "--version", "-v":
		fmt.Println("dbmgr", version())
		return 0
	case "help", "-h", "--help":
		return cli.Run(cli.Config{Name: "dbmgr", Registry: &migration.Registry{}, Help: help}, rest)
	}

	registry, err := loadRegistry(migrationsDir)
	if err != nil && introspectOnly[rest[0]] {
		registry, err = &migration.Registry{}, nil
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "dbmgr: %v\n", err)
		return 2
	}

	cfg := cli.Config{
		Name:          "dbmgr",
		Help:          help,
		Registry:      registry,
		AppliedBy:     orEnv("", "DBMGR_ACTOR"),
		Build:         ledger.BuildInfo{Revision: version()},
		OpenDB:        opener(dbURL, "DATABASE_URL"),
		ShadowURL:     shadowURL,
		MigrationsDir: migrationsDir,
		Validate: func(r *migration.Registry) error {
			return migration.ValidateRegistry(r, os.DirFS(filepath.Dir(migrationsDir)), filepath.Base(migrationsDir))
		},
	}
	if cfg.AppliedBy == "" {
		cfg.AppliedBy = "dbmgr"
	}
	if shadowURL != "" {
		cfg.OpenShadowDB = opener(shadowURL, "SHADOW_DATABASE_URL")
	}
	if id := os.Getenv("DBMGR_ADVISORY_LOCK_ID"); id != "" {
		// A typo must not silently fall back to the default lock id, which
		// another deployment on the same database may be holding.
		n, convErr := strconv.ParseInt(id, 10, 64)
		if convErr != nil {
			fmt.Fprintf(os.Stderr, "dbmgr: DBMGR_ADVISORY_LOCK_ID %q is not an integer\n", id)
			return 2
		}
		cfg.AdvisoryLockID = n
	}

	return cli.Run(cfg, rest)
}

// loadRegistry reads the migrations from disk; a host embedding dbmgr/cli
// compiles its migrations in instead.
func loadRegistry(dir string) (*migration.Registry, error) {
	if _, err := os.Stat(dir); err != nil { // #nosec G703 -- operator's --migrations directory
		return nil, fmt.Errorf("migrations directory %q: %w (use --migrations or DBMGR_MIGRATIONS)", dir, err)
	}
	reg := &migration.Registry{}
	src := migration.NewFSSource(os.DirFS(filepath.Dir(dir)), filepath.Base(dir))
	if err := reg.AddSource(src); err != nil {
		return nil, fmt.Errorf("load migrations from %q: %w", dir, err)
	}
	return reg, nil
}

func opener(url, envName string) func() (*sql.DB, error) {
	return func() (*sql.DB, error) {
		if url == "" {
			return nil, fmt.Errorf("%s is required (or pass --db-url)", envName)
		}
		return sql.Open("postgres", url)
	}
}

func runUI(args []string, cfg ui.Config) int {
	// Loopback by default: the console has no login, and a GET on drift wipes
	// and refills the shadow database.
	addr := "127.0.0.1:8090"
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--addr", "-addr":
			if i+1 < len(args) {
				addr, i = args[i+1], i+1
			}
		case "--schema", "-schema":
			if i+1 < len(args) {
				cfg.Schema, i = args[i+1], i+1
			}
		}
	}
	if err := ui.Serve(addr, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "dbmgr ui: %v\n", err)
		return 1
	}
	return 0
}

// envURLs reads the environments matrix from the environment, as
// DBMGR_ENV_<NAME>=<url>. A map of connection strings is the kind of thing a
// flag cannot carry legibly, and the console only ever reads from them.
func envURLs() map[string]string {
	const prefix = "DBMGR_ENV_"
	envs := map[string]string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, prefix) {
			continue
		}
		name, url, ok := strings.Cut(strings.TrimPrefix(kv, prefix), "=")
		if !ok || strings.TrimSpace(url) == "" {
			continue
		}
		envs[strings.ToLower(name)] = url
	}
	return envs
}

// orEnv returns v when set, otherwise the environment variable key.
func orEnv(v, key string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv(key))
}

// version reads what the toolchain stamped into the binary: the module version
// for `go install …@v`, the commit for a build from a checkout. Never git at
// runtime, which would report whatever repo the binary happens to run in.
func version() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	for _, s := range bi.Settings {
		if s.Key == "vcs.revision" && len(s.Value) >= 7 {
			return s.Value[:7]
		}
	}
	return "dev"
}
