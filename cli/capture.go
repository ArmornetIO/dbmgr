package cli

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/ArmornetIO/dbmgr/erd"
)

func cmdCaptureCreate(ctx context.Context, cfg Config, args []string) error {
	fs := newFlags(args)
	schema := orDefault(fs.str("--schema"), cfg.schema())
	label := fs.str("--label")
	if label == "" {
		label = fs.str("-label")
	}
	if label == "" {
		label = fs.positional()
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
	meta, err := erd.CreateCapture(ctx, db, e, erd.CaptureMeta{
		Label:      label,
		SchemaName: schema,
		CapturedBy: cfg.AppliedBy,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(cfg.out(), "capture %s created: %d tables (schema %s)\n",
		meta.ID, len(e.Tables), schema)
	return nil
}

func cmdCaptureList(ctx context.Context, cfg Config) error {
	db, err := cfg.db()
	if err != nil {
		return err
	}
	defer db.Close()

	captures, err := erd.ListCaptures(ctx, db)
	if err != nil {
		return err
	}
	for _, c := range captures {
		fmt.Fprintf(cfg.out(), "%s  %-20s %-10s %s\n", c.ID, c.Label, c.SchemaName, c.CapturedBy)
	}
	fmt.Fprintf(cfg.out(), "\n%d capture(s)\n", len(captures))
	return nil
}

func cmdCaptureShow(ctx context.Context, cfg Config, args []string) error {
	id := newFlags(args).positional()
	if id == "" {
		return fmt.Errorf("usage: capture show ID")
	}

	db, err := cfg.db()
	if err != nil {
		return err
	}
	defer db.Close()

	e, meta, err := erd.LoadCapture(ctx, db, id)
	if err != nil {
		return err
	}
	e.ApplyGroups(cfg.Grouper)
	fmt.Fprintf(cfg.out(), "# capture %s  label=%q schema=%s actor=%s\n",
		meta.ID, meta.Label, meta.SchemaName, meta.CapturedBy)
	enc := json.NewEncoder(cfg.out())
	enc.SetIndent("", "  ")
	return enc.Encode(e)
}

func cmdCaptureRm(ctx context.Context, cfg Config, args []string) error {
	id := newFlags(args).positional()
	if id == "" {
		return fmt.Errorf("usage: capture rm ID")
	}

	db, err := cfg.db()
	if err != nil {
		return err
	}
	defer db.Close()

	if err := erd.DeleteCapture(ctx, db, id); err != nil {
		return err
	}
	fmt.Fprintf(cfg.out(), "capture %s deleted\n", id)
	return nil
}
