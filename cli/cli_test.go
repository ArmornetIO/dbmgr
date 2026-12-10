package cli

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/lib/pq"

	"github.com/ArmornetIO/dbmgr/migration"
)

// testConfig has a registry but no database: every command that needs one fails
// at the connection, which is exactly what makes this a routing test. If a verb
// were missing from the dispatcher it would fail with "unknown subcommand"
// instead, and that is the regression worth catching.
func testConfig() (Config, *bytes.Buffer, *bytes.Buffer) {
	var out, errBuf bytes.Buffer
	return Config{
		Name:     "dbmgr",
		Registry: &migration.Registry{},
		Out:      &out,
		Err:      &errBuf,
	}, &out, &errBuf
}

func runArgs(t *testing.T, args ...string) (string, int) {
	t.Helper()
	cfg, out, errBuf := testConfig()
	code := Run(cfg, args)
	return out.String() + errBuf.String(), code
}

// Every command the CLI has ever accepted must still route. This list is the
// contract: deleting an entry is a decision, not a refactor side effect.
func TestEveryCommandRoutes(t *testing.T) {
	commands := [][]string{
		{"init"},
		{"schema", "plan"},
		{"schema", "apply"},
		{"schema", "validate"},
		{"schema", "drift"},
		{"schema", "status"},
		{"schema", "mark-reverted", "5", "-reason", "x"},
		{"schema", "squash"},
		{"state", "list"},
		{"state", "show", "abc"},
		{"state", "pull"},
		{"capture", "create"},
		{"capture", "list"},
		{"capture", "show", "abc"},
		{"capture", "rm", "abc"},
		{"diff"},
		{"drift"},
		{"generate"},
		{"erd"},
		{"health", "--once"},
		{"gate"},
		{"events"},
	}
	for _, args := range commands {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			out, _ := runArgs(t, args...)
			if strings.Contains(out, "unknown") {
				t.Errorf("command did not route: %q", strings.TrimSpace(out))
			}
		})
	}
}

func TestUnknownCommandsAreRejected(t *testing.T) {
	for _, args := range [][]string{
		{"nonsense"},
		{"schema", "nonsense"},
		{"state", "nonsense"},
		{"users", "apply"},
	} {
		out, code := runArgs(t, args...)
		if code == 0 {
			t.Errorf("%v: exited 0", args)
		}
		if !strings.Contains(out, "unknown") {
			t.Errorf("%v: no 'unknown' in output: %q", args, out)
		}
	}
}

func TestHelpListsEveryGroup(t *testing.T) {
	for _, args := range [][]string{nil, {"help"}, {"-h"}, {"--help"}} {
		out, code := runArgs(t, args...)
		if code != 0 {
			t.Errorf("%v exited %d", args, code)
		}
		for _, want := range []string{"schema plan", "state list", "capture", "erd", "gate", "health"} {
			if !strings.Contains(out, want) {
				t.Errorf("%v: help omits %q", args, want)
			}
		}
	}
}

// Host commands are additive and must not be shadowed by built-ins.
func TestExtraCommands(t *testing.T) {
	cfg, out, _ := testConfig()
	var ran bool
	cfg.Extra = map[string]Command{
		"seed": {
			Summary: "seed fixtures",
			Run:     func(context.Context, []string) error { ran = true; return nil },
		},
	}
	if code := Run(cfg, []string{"seed"}); code != 0 {
		t.Fatalf("seed exited %d", code)
	}
	if !ran {
		t.Fatal("extra command did not run")
	}
	if code := Run(cfg, nil); code != 0 {
		t.Fatalf("usage exited %d", code)
	}
	if !strings.Contains(out.String(), "seed fixtures") {
		t.Error("extra command missing from help")
	}
}

// A validated format is rejected before the database is touched, so a typo
// fails fast instead of after a connection timeout.
func TestFormatValidation(t *testing.T) {
	for _, tc := range []struct{ args []string }{
		{[]string{"erd", "--format", "bogus"}},
		{[]string{"diff", "--format", "bogus"}},
		{[]string{"drift", "--format", "bogus"}},
	} {
		out, code := runArgs(t, tc.args...)
		if code == 0 {
			t.Errorf("%v exited 0", tc.args)
		}
		if !strings.Contains(out, "unknown format") {
			t.Errorf("%v: got %q", tc.args, out)
		}
	}
}

// Not-yet-implemented flags must fail loudly. Accepting one silently would
// look like it worked and quietly skip the operation.
func TestUnimplementedFlagsFailLoudly(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"schema", "apply", "--rollback"}, "not yet implemented"},
		{[]string{"schema", "plan", "--revert", "5"}, "not yet implemented"},
	} {
		out, code := runArgs(t, tc.args...)
		if code == 0 {
			t.Errorf("%v exited 0", tc.args)
		}
		if !strings.Contains(out, tc.want) {
			t.Errorf("%v: got %q", tc.args, out)
		}
	}
}

func TestRunRejectsMissingRegistry(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := Run(Config{Out: &out, Err: &errBuf}, []string{"schema", "status"})
	if code != 2 {
		t.Errorf("exit = %d, want 2", code)
	}
}

// Commands needing a shadow database must say so, not fail with a nil pointer.
// A live opener is supplied because the live connection is checked first —
// without one the error would (correctly) be about the primary database.
func TestShadowRequiredCommandsExplainThemselves(t *testing.T) {
	for _, verb := range [][]string{{"diff"}, {"drift"}, {"generate"}, {"schema", "squash", "--dir", "."}} {
		cfg, out, errBuf := testConfig()
		// sql.Open is lazy: it validates the DSN and returns without dialing,
		// so this gets past the live check without needing a server.
		cfg.OpenDB = func() (*sql.DB, error) { return sql.Open("postgres", "postgres://unused/db") }
		code := Run(cfg, verb)
		got := out.String() + errBuf.String()
		if code == 0 {
			t.Errorf("%s exited 0 with no shadow configured", verb)
		}
		if !strings.Contains(got, "shadow") {
			t.Errorf("%s: error does not mention the shadow database: %q", verb, got)
		}
	}
}

// `schema drift` carries two flags that CI and the k8s sidecar depend on, and
// both are easy to drop silently in a refactor: without --watch the sidecar
// exits after one pass, and without -out its report goes nowhere. The
// documented contract is docs/development/db-state-manager.md.
func TestSchemaDriftReportsToFileAndStdout(t *testing.T) {
	cfg, out, _ := testConfig()
	drifts := []string{"seq 12 (foo): checksum mismatch"}

	if err := reportDrift(cfg, drifts, ""); err != nil {
		t.Fatalf("reportDrift to stdout: %v", err)
	}
	if !strings.Contains(out.String(), "checksum mismatch") {
		t.Errorf("stdout report = %q", out.String())
	}

	path := filepath.Join(t.TempDir(), "drift.yaml")
	if err := reportDrift(cfg, drifts, path); err != nil {
		t.Fatalf("reportDrift to file: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	if !strings.Contains(string(b), "checksum mismatch") {
		t.Errorf("file report = %q", b)
	}

	// An empty run still rewrites the file, so a --watch sidecar's output
	// reflects the current state rather than the last run that found drift.
	if err := reportDrift(cfg, nil, path); err != nil {
		t.Fatalf("reportDrift empty: %v", err)
	}
	if b, err = os.ReadFile(path); err != nil {
		t.Fatalf("re-read report: %v", err)
	}
	if strings.Contains(string(b), "checksum mismatch") {
		t.Errorf("stale drift left in report: %q", b)
	}
}

func TestHelpAdvertisesDriftWatch(t *testing.T) {
	out, _ := runArgs(t, "help")
	if !strings.Contains(out, "--watch") {
		t.Error("help omits `schema drift --watch`")
	}
}
