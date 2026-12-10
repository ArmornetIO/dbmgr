package cli

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ArmornetIO/dbmgr/migration"

	"github.com/ArmornetIO/dbmgr/squash"
)

// cmdSchemaSquash folds the registry into one baseline, and writes it and
// removes the replaced files only after squash.Squash has proven it. Git keeps
// the history; the squash is one reviewable diff.
func cmdSchemaSquash(ctx context.Context, cfg Config, args []string) error {
	fs := newFlags(args)
	dir := orDefault(fs.str("--dir"), cfg.MigrationsDir)
	shadowURL := orDefault(fs.str("--shadow-url"), cfg.ShadowURL)
	dryRun := fs.bool("--dry-run")
	if shadowURL == "" {
		return fmt.Errorf("no shadow database configured — squash replays the chain into a scratch database; pass --shadow-url")
	}
	if dir == "" && !dryRun {
		return fmt.Errorf("no migrations directory configured; pass --dir")
	}
	// A squash of a registry that disagrees with its files would bake the
	// disagreement into the baseline.
	if cfg.Validate != nil {
		if err := cfg.Validate(cfg.Registry); err != nil {
			return err
		}
	}

	shadow, err := sql.Open("postgres", shadowURL)
	if err != nil {
		return err
	}
	defer shadow.Close()
	opt := squash.Options{ShadowURL: shadowURL, Schema: cfg.schema()}
	if liveURL := fs.str("--live-url"); liveURL != "" {
		live, err := sql.Open("postgres", liveURL)
		if err != nil {
			return err
		}
		defer live.Close()
		opt.LiveDB = live
	}

	res, err := squash.Squash(ctx, shadow, cfg.Registry, opt)
	if err != nil {
		return err
	}
	out := cfg.out()
	fmt.Fprintf(out, "squash: replayed %s (%d migrations) into the shadow\n",
		migration.FormatSequenceList(res.Baseline.Replaces), len(res.Replaced))
	if !res.Proof.OK() {
		for _, d := range res.Proof.Differences() {
			fmt.Fprintln(out, d)
		}
		return fmt.Errorf("proof failed — nothing written")
	}
	fmt.Fprintf(out, "squash: proof ok — %d tables identical, every table's rows and every sequence equal, schema text equal\n", res.Proof.Tables)

	name := fmt.Sprintf("%04d_%s.sql", res.Baseline.Sequence, res.Baseline.Name)
	if dryRun {
		fmt.Fprintf(out, "squash: dry run — would write %s and remove %d files\n", name, len(res.Replaced))
		return nil
	}
	replaced, err := replacedFiles(dir, res.Replaced)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) // #nosec G302 G304 -- committed migration source; operator's --dir
	if err != nil {
		return err
	}
	if _, err := f.Write(res.File); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	fmt.Fprintf(out, "squash: wrote %s\n", path)
	for _, p := range replaced {
		if err := os.Remove(p); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "squash: removed %d files (%s … %s)\n", len(replaced),
		filepath.Base(replaced[0]), filepath.Base(replaced[len(replaced)-1]))
	return nil
}

// replacedFiles maps every replaced migration to its file in dir by header
// sequence, refusing unless the directory holds exactly the registry. A
// registry composed from several sources cannot be squashed from one directory.
func replacedFiles(dir string, replaced []migration.Migration) ([]string, error) {
	want := make(map[int]bool, len(replaced))
	for _, m := range replaced {
		want[m.Sequence] = true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		content, err := os.ReadFile(p) // #nosec G304 -- operator's --dir
		if err != nil {
			return nil, err
		}
		seq, _, _, _, err := migration.ParseHeader(content)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		if !want[seq] {
			return nil, fmt.Errorf("%s (sequence %d) is not in the registry; --dir must hold exactly the registered migrations", p, seq)
		}
		delete(want, seq)
		out = append(out, p)
	}
	if len(want) > 0 {
		return nil, fmt.Errorf("%d registered migrations have no file in %s; --dir must hold exactly the registered migrations", len(want), dir)
	}
	return out, nil
}
