package drift

import (
	"context"
	"testing"

	"github.com/ArmornetIO/dbmgr/internal/pgtest"

	"github.com/ArmornetIO/dbmgr/migration"
)

func TestSnapshotNamesWhatItCouldNotTake(t *testing.T) {
	live := scratchDB(t, pgtest.Open(t))
	ctx := context.Background()
	if _, err := live.ExecContext(ctx, `CREATE TABLE widgets (id int PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}

	s, err := TakeSnapshot(ctx, SnapshotSources{Live: live, Registry: &migration.Registry{}})
	if err != nil {
		t.Fatalf("TakeSnapshot: %v", err)
	}
	if s.Erd == nil || len(s.Erd.Tables) != 1 || s.Erd.Tables[0].Name != "widgets" {
		t.Fatalf("erd = %+v, want the one table", s.Erd)
	}
	if s.Drift != nil || s.Missing[SectionDrift] == "" {
		t.Fatalf("no shadow was given, yet drift = %+v, missing = %q", s.Drift, s.Missing[SectionDrift])
	}
	if s.Missing[SectionEnvironments] == "" {
		t.Fatal("no environments were given, yet none is reported missing")
	}
}
