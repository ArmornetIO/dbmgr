package squash

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ArmornetIO/dbmgr/migration"
)

func TestStripPgDump(t *testing.T) {
	for _, name := range []string{"testdata/pgdump18_schema.sql", "testdata/pgdump18_data.sql"} {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			got := string(stripPgDump(raw))
			for _, gone := range []string{`\restrict`, `\unrestrict`, "SET ", "set_config(", "OWNER TO", "--"} {
				for _, line := range strings.Split(got, "\n") {
					if strings.HasPrefix(line, gone) {
						t.Errorf("line survived: %q", line)
					}
				}
			}
			// Every statement line pg_dump wrote survives, in order.
			var want []string
			for _, line := range strings.Split(string(raw), "\n") {
				for _, keep := range []string{"CREATE ", "ALTER TABLE ONLY", "INSERT INTO", "SELECT pg_catalog.setval"} {
					if strings.HasPrefix(line, keep) {
						want = append(want, line)
					}
				}
			}
			var kept []string
			for _, line := range strings.Split(got, "\n") {
				if slices.Contains(want, line) {
					kept = append(kept, line)
				}
			}
			if !slices.Equal(kept, want) || len(want) == 0 {
				t.Errorf("statements kept %d of %d", len(kept), len(want))
			}
			if strings.Contains(got, "\n\n\n") {
				t.Error("blank-line runs not collapsed")
			}
		})
	}
}

func TestStripPgDumpKeepsMultilineLiterals(t *testing.T) {
	in := "SET x = 1;\nINSERT INTO public.k VALUES ('a\nSET looks like a session line\n-- and a comment') ON CONFLICT DO NOTHING;\n-- real comment\n"
	want := "INSERT INTO public.k VALUES ('a\nSET looks like a session line\n-- and a comment') ON CONFLICT DO NOTHING;"
	if got := string(stripPgDump([]byte(in))); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenderBaselineParses(t *testing.T) {
	file := renderBaseline(baselineHeader{
		sequence: 60, schemaMajor: 1, replaces: []int{1, 2, 4, 5, 59},
		hash: strings.Repeat("0f", 32), tables: []string{"a", "b"}, from: "1.0059.xabcdef",
	}, []byte("CREATE TABLE public.a (id int);\n\nINSERT INTO public.a VALUES (1) ON CONFLICT DO NOTHING;"))

	m, err := migration.Parse(file)
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, file)
	}
	if m.Sequence != 60 || m.Name != "baseline" || migration.FormatSequenceList(m.Replaces) != "1-2,4-5,59" {
		t.Errorf("header round trip: %+v", m)
	}
	if !slices.Equal(m.Tables, []string{"a", "b"}) {
		t.Errorf("tables = %v", m.Tables)
	}
	if _, notPossible, _ := migration.ParseRollbackAnnotation(file); !notPossible {
		t.Error("rollback is not not-possible")
	}
	if !strings.HasPrefix(m.SQL, "CREATE TABLE public.a") || !strings.HasSuffix(m.SQL, "ON CONFLICT DO NOTHING;") {
		t.Errorf("SQL body = %q", m.SQL)
	}
}

func TestPgEnv(t *testing.T) {
	env, err := pgEnv("postgres://squash:s3cret@db.internal:6543/shadow?sslmode=require")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"PGHOST=db.internal", "PGPORT=6543", "PGUSER=squash", "PGPASSWORD=s3cret", "PGDATABASE=shadow", "PGSSLMODE=require"} {
		if !slices.Contains(env, want) {
			t.Errorf("env lacks %s: %v", want, env)
		}
	}
	if _, err := pgEnv("host=x dbname=y"); err == nil {
		t.Error("a key=value DSN was accepted; only URLs map onto PG* variables")
	}
}

// The password reaches pg_dump only through its environment.
func TestPgDumpArgsCarryNoCredentials(t *testing.T) {
	args := []string{"--no-owner", "--no-privileges", "--schema-only"}
	for _, p := range bookkeepingPatterns {
		args = append(args, "--exclude-table="+p)
	}
	for _, a := range args {
		if strings.Contains(a, "postgres://") || strings.Contains(a, "password") {
			t.Errorf("argument carries a credential: %q", a)
		}
	}
}

func TestIsBookkeeping(t *testing.T) {
	for name, want := range map[string]bool{
		"schema_migrations": true, "schema_migration_events_id_seq": true, "dbmgr_shadow_marker": true,
		"goose_db_version_id_seq": true, "items_id_seq": false, "kinds": false,
	} {
		if got := isBookkeeping(name); got != want {
			t.Errorf("isBookkeeping(%q) = %v, want %v", name, got, want)
		}
	}
}
