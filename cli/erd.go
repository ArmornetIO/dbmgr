package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ArmornetIO/dbmgr/drift"

	"github.com/ArmornetIO/dbmgr/erd"
	"github.com/ArmornetIO/dbmgr/generate"
)

func cmdERD(ctx context.Context, cfg Config, args []string) error {
	fs := newFlags(args)
	schema := orDefault(fs.str("--schema"), cfg.schema())
	format := orDefault(fs.str("--format"), "ts")
	outPath := fs.str("--out")

	if format != "ts" && format != "json" {
		return fmt.Errorf("unknown format %q (want ts or json)", format)
	}

	db, err := cfg.db()
	if err != nil {
		return err
	}
	defer db.Close()

	e, err := erd.Introspect(ctx, db, schema)
	if err != nil {
		return err
	}
	e.ApplyGroups(cfg.Grouper)

	w, closeFn, err := openOut(cfg, outPath)
	if err != nil {
		return err
	}
	defer closeFn()

	if format == "json" {
		err = e.WriteJSON(w)
	} else {
		err = e.WriteTypeScript(w)
	}
	if err != nil {
		return err
	}
	if outPath != "" {
		fmt.Fprintf(cfg.out(), "wrote %s: %d tables, %d foreign keys (schema %s)\n",
			outPath, len(e.Tables), len(e.ForeignKeys), schema)
	}
	return nil
}

// cmdDiff compares the live schema against the ledger replayed into a shadow
// database — "what has been changed by hand since the last migration".
func cmdDiff(ctx context.Context, cfg Config, args []string) error {
	fs := newFlags(args)
	schema := orDefault(fs.str("--schema"), cfg.schema())
	format := orDefault(fs.str("--format"), "text")
	verbose := fs.bool("--verbose")
	if format != "text" && format != "json" {
		return fmt.Errorf("unknown format %q (want text or json)", format)
	}

	live, shadow, cleanup, err := cfg.livePlusShadow(fs.str("--shadow-url"))
	if err != nil {
		return err
	}
	defer cleanup()

	liveERD, err := erd.Introspect(ctx, live, schema)
	if err != nil {
		return fmt.Errorf("introspect live: %w", err)
	}
	ledgerERD, err := drift.LedgerERD(ctx, shadow, cfg.Registry, schema)
	if err != nil {
		return err
	}
	diff := erd.Compare(liveERD, ledgerERD)

	if format == "json" {
		enc := json.NewEncoder(cfg.out())
		enc.SetIndent("", "  ")
		return enc.Encode(diff)
	}
	printDiff(cfg, diff, verbose)
	return nil
}

// cmdDrift is cmdDiff with a CI contract: exit 2 when differences are found so
// a pipeline can gate on hand edits without parsing output.
func cmdDrift(ctx context.Context, cfg Config, args []string) error {
	fs := newFlags(args)
	schema := orDefault(fs.str("--schema"), cfg.schema())
	format := orDefault(fs.str("--format"), "text")
	if format != "text" && format != "json" {
		return fmt.Errorf("unknown format %q (want text or json)", format)
	}

	live, shadow, cleanup, err := cfg.livePlusShadow(fs.str("--shadow-url"))
	if err != nil {
		return err
	}
	defer cleanup()

	report, err := drift.AgainstLedger(ctx, live, shadow, cfg.Registry, schema)
	if err != nil {
		return err
	}
	if format == "json" {
		enc := json.NewEncoder(cfg.out())
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
		if report.HasDrift {
			return exitCode{code: 2}
		}
		return nil
	}
	printDiff(cfg, report.Diff, false)
	if report.HasDrift {
		return exitCode{code: 2, msg: "drift detected"}
	}
	fmt.Fprintln(cfg.out(), "no drift: live schema matches the replayed ledger")
	return nil
}

func printDiff(cfg Config, diff *erd.Diff, verbose bool) {
	if diff == nil {
		return
	}
	for _, o := range diff.Objects {
		if o.Class == erd.ChangeIdentical {
			continue
		}
		fmt.Fprintf(cfg.out(), "%-14s %s\n", o.Class, o.Name)
		if !verbose {
			continue
		}
		for _, c := range o.ColumnsAdded {
			fmt.Fprintf(cfg.out(), "                 + %s\n", c)
		}
		for _, c := range o.ColumnsRemoved {
			fmt.Fprintf(cfg.out(), "                 - %s\n", c)
		}
		for _, c := range o.ColumnsChanged {
			fmt.Fprintf(cfg.out(), "                 ~ %s\n", c)
		}
		for _, stmt := range o.AlterSQL {
			fmt.Fprintf(cfg.out(), "                   %s\n", stmt)
		}
	}
	fmt.Fprintf(cfg.out(), "\n%d different, %d live-only, %d ledger-only\n",
		diff.Summary[erd.ChangeDifferent],
		diff.Summary[erd.ChangeSourceOnly],
		diff.Summary[erd.ChangeTargetOnly])
}

// cmdGenerate authors the next migration from the live-vs-ledger diff. It
// prints for review by default; --write puts the file in the migrations
// directory, and --force is needed when the generator flagged the result as
// needing review.
func cmdGenerate(ctx context.Context, cfg Config, args []string) error {
	fs := newFlags(args)
	schema := orDefault(fs.str("--schema"), cfg.schema())
	name := fs.str("--name")
	write := fs.bool("--write")
	force := fs.bool("--force")
	dir := orDefault(fs.str("--dir"), cfg.MigrationsDir)
	selected := splitCSV(fs.str("--select"))

	live, shadow, cleanup, err := cfg.livePlusShadow(fs.str("--shadow-url"))
	if err != nil {
		return err
	}
	defer cleanup()

	liveERD, err := erd.Introspect(ctx, live, schema)
	if err != nil {
		return fmt.Errorf("introspect live: %w", err)
	}
	ledgerERD, err := drift.LedgerERD(ctx, shadow, cfg.Registry, schema)
	if err != nil {
		return err
	}
	diff := erd.Compare(liveERD, ledgerERD)

	gen, err := generate.FromDiff(cfg.Registry, diff, selected, name)
	if err != nil {
		return err
	}

	fmt.Fprintf(cfg.out(), "migration %04d_%s  ·  schema_major %d\n", gen.Sequence, gen.Name, gen.SchemaMajor)
	if gen.NeedsReview {
		fmt.Fprintln(cfg.out(), "⚠ Review: rollback not auto-derivable or data-loss present")
	} else {
		fmt.Fprintln(cfg.out(), "✓ rollback auto-derived · all statements additive")
	}
	fmt.Fprintf(cfg.out(), "\n%s  ·  checksum %s\n%s\n", gen.FileName, shortSum(gen.Checksum), gen.SQLFile)
	if len(gen.Warnings) > 0 {
		fmt.Fprintln(cfg.out(), "\nfindings:")
		for _, w := range gen.Warnings {
			fmt.Fprintf(cfg.out(), "  · %s: %s\n", w.Type, w.Message)
		}
	}

	if !write {
		return nil
	}
	// --force is required to write a migration the generator itself flagged.
	// Writing one silently is how an un-reviewable rollback reaches main.
	if gen.NeedsReview && !force {
		return fmt.Errorf("--write refused — this migration needs review (rollback %q, data-loss present). Re-run with --force to write anyway", gen.Rollback)
	}
	if dir == "" {
		return fmt.Errorf("--write needs the migrations directory: pass --dir")
	}
	p, err := gen.Write(dir)
	if err != nil {
		return err
	}
	fmt.Fprintf(cfg.out(), "\nwrote %s\nnext: review the SQL, then `schema apply`.\n", p)
	return nil
}

func shortSum(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// livePlusShadow opens both connections and returns a combined closer.
// overrideURL, when set, wins over the configured shadow opener — `--shadow-url`
// lets an operator point a one-off diff at a scratch database without editing config.
func (c *Config) livePlusShadow(overrideURL string) (live, shadow *sql.DB, cleanup func(), err error) {
	l, err := c.db()
	if err != nil {
		return nil, nil, func() {}, err
	}
	var s *sql.DB
	if overrideURL != "" {
		s, err = sql.Open("postgres", overrideURL)
	} else {
		s, err = c.shadow()
	}
	if err != nil {
		_ = l.Close()
		return nil, nil, func() {}, err
	}
	return l, s, func() { _ = l.Close(); _ = s.Close() }, nil
}

func openOut(cfg Config, path string) (io.Writer, func(), error) {
	if path == "" {
		return cfg.out(), func() {}, nil
	}
	f, err := os.Create(path) // #nosec G304 -- CLI operator's output path
	if err != nil {
		return nil, func() {}, err
	}
	return f, func() { _ = f.Close() }, nil
}

func orDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}
