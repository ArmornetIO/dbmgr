package squash

// Squash folds the whole registered chain into one baseline migration and
// proves the result before anyone writes it: a database built by the new chain
// must equal one built by the old chain in schema, in every table's rows, in
// every sequence, and in the dumped DDL text.
//
// The baseline's SQL comes from pg_dump run against a shadow replay of the
// chain, the same way a baseline would be made by hand. pg_dump is needed only
// here, never at runtime.

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ArmornetIO/dbmgr/apply"
	"github.com/ArmornetIO/dbmgr/drift"
	"github.com/ArmornetIO/dbmgr/erd"
	"github.com/ArmornetIO/dbmgr/migration"
	"github.com/lib/pq"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Options configures Squash.
type Options struct {
	// ShadowURL is the shadow database's postgres:// URL. pg_dump needs
	// connection parameters, which an *sql.DB does not expose.
	ShadowURL string
	// LiveDB, when set, must show no drift against its ledger, so the squash
	// cannot bake in a shape the live database does not actually run.
	LiveDB *sql.DB
	// Schema is the schema introspected and hashed; "" means public.
	Schema string
}

// Result is a proven (or refuted) baseline. Squash writes nothing;
// the caller writes File and removes the replaced files only if Proof.OK().
type Result struct {
	Baseline migration.Migration
	File     []byte
	Replaced []migration.Migration
	Proof    *Proof
}

// TableHash fingerprints one table's rows, or one sequence's position
// (Name prefixed "sequence ").
type TableHash struct {
	Name string
	Rows int64
	MD5  string
}

// TableHashDiff is a table whose rows differ between the two replays. A side
// with an empty Name is a table only the other side has.
type TableHashDiff struct {
	Name          string
	Before, After TableHash
}

// Proof is the comparison of the old chain's replay against the new
// chain's.
type Proof struct {
	Tables          int
	ERD             *erd.Diff
	Rows            []TableHashDiff
	SchemaTextEqual bool
	// SchemaTextLine is the first line where the dumped DDL differs; 0 when equal.
	SchemaTextLine int
}

// OK reports whether the two chains produce the same database.
func (p *Proof) OK() bool {
	for _, od := range p.ERD.Objects {
		if od.Class != erd.ChangeIdentical {
			return false
		}
	}
	return len(p.Rows) == 0 && p.SchemaTextEqual
}

// Differences lists every way the replays differ, one line each, sorted.
func (p *Proof) Differences() []string {
	var out []string
	for _, od := range p.ERD.Objects {
		if od.Class != erd.ChangeIdentical {
			out = append(out, fmt.Sprintf("table  %s  %s  %s", od.Name, od.Class, strings.Join(od.AlterSQL, "; ")))
		}
	}
	for _, d := range p.Rows {
		out = append(out, fmt.Sprintf("rows   %s  rows %d → %d  md5 %s → %s",
			d.Name, d.Before.Rows, d.After.Rows, short(d.Before.MD5), short(d.After.MD5)))
	}
	if !p.SchemaTextEqual {
		out = append(out, fmt.Sprintf("schema text differs at line %d", p.SchemaTextLine))
	}
	slices.Sort(out)
	return out
}

func short(s string) string {
	if len(s) > 8 {
		return s[:8] + "…"
	}
	return s
}

// Squash renders a baseline standing in for every migration in reg and proves
// it with Prove. The baseline takes the next unused sequence, so no number
// ever names two files.
func Squash(ctx context.Context, shadow *sql.DB, reg *migration.Registry, opt Options) (*Result, error) {
	ctx, span := apply.Tracer().Start(ctx, apply.SpanSquash, trace.WithAttributes(attribute.String(apply.AttrDBSystem, "postgresql")))
	defer span.End()

	schema := opt.Schema
	if schema == "" {
		schema = "public"
	}
	replaced := reg.All()
	if len(replaced) == 0 {
		return nil, fmt.Errorf("squash: the registry holds no migrations")
	}
	if len(replaced) == 1 && replaced[0].IsBaseline() {
		return nil, fmt.Errorf("squash: nothing to squash — the registry holds only baseline %d", replaced[0].Sequence)
	}
	last := replaced[len(replaced)-1]
	_, _, schemaMajor, _, err := migration.ParseHeader(last.Content)
	if err != nil {
		return nil, fmt.Errorf("squash: read schema_major from migration %d: %w", last.Sequence, err)
	}

	if err := checkPgDump(ctx, shadow); err != nil {
		return nil, err
	}
	if opt.LiveDB != nil {
		report, err := drift.AgainstLedger(ctx, opt.LiveDB, shadow, reg, schema)
		if err != nil {
			return nil, fmt.Errorf("squash: live drift check: %w", err)
		}
		if report.HasDrift {
			return nil, fmt.Errorf("squash: the live database has drifted from its ledger; resolve `schema drift` first")
		}
	}

	ledger, err := drift.LedgerERD(ctx, shadow, reg, schema)
	if err != nil {
		return nil, fmt.Errorf("squash: replay: %w", err)
	}
	// One full dump, in pg_dump's own section order: tables, then rows, then
	// keys, indexes and constraints. Rows must precede constraints: a seed row
	// written before a later migration added a NOT VALID check would fail that
	// check if inserted after it.
	body, err := pgDump(ctx, opt.ShadowURL, "--inserts", "--on-conflict-do-nothing")
	if err != nil {
		return nil, err
	}

	var seqs []int
	sums := make(map[int]string, len(replaced))
	for _, m := range replaced {
		seqs = append(seqs, m.Sequence)
		sums[m.Sequence] = m.Checksum
	}
	var tables []string
	for _, t := range ledger.Tables {
		tables = append(tables, t.Name)
	}
	slices.Sort(tables)

	file := renderBaseline(baselineHeader{
		sequence:    last.Sequence + 1,
		schemaMajor: schemaMajor,
		replaces:    seqs,
		hash:        migration.ReplacesHash(sums, seqs),
		tables:      tables,
		from:        migration.VersionString(schemaMajor, last.Sequence, last.Checksum),
	}, body)
	baseline, err := migration.Parse(file)
	if err != nil {
		return nil, fmt.Errorf("squash: the rendered baseline does not parse: %w", err)
	}

	after := &migration.Registry{}
	after.Register(baseline)
	proof, err := Prove(ctx, shadow, opt.ShadowURL, reg, after, schema)
	if err != nil {
		return nil, err
	}
	return &Result{Baseline: baseline, File: file, Replaced: replaced, Proof: proof}, nil
}

// Prove replays before and then after into the shadow database and compares
// what each built. The shadow marker makes a replay of a chain the shadow
// already holds free.
func Prove(ctx context.Context, shadow *sql.DB, shadowURL string, before, after *migration.Registry, schema string) (*Proof, error) {
	ctx, span := apply.Tracer().Start(ctx, apply.SpanSquashProve)
	defer span.End()

	a, err := captureReplay(ctx, shadow, shadowURL, before, schema)
	if err != nil {
		return nil, fmt.Errorf("squash: old chain: %w", err)
	}
	b, err := captureReplay(ctx, shadow, shadowURL, after, schema)
	if err != nil {
		return nil, fmt.Errorf("squash: new chain: %w", err)
	}
	line := firstDifferentLine(a.schemaSQL, b.schemaSQL)
	return &Proof{
		Tables:          len(a.erd.Tables),
		ERD:             erd.Compare(a.erd, b.erd),
		Rows:            diffHashes(a.hashes, b.hashes),
		SchemaTextEqual: line == 0,
		SchemaTextLine:  line,
	}, nil
}

type replayCapture struct {
	erd       *erd.ERD
	hashes    []TableHash
	schemaSQL []byte
}

func captureReplay(ctx context.Context, shadow *sql.DB, shadowURL string, reg *migration.Registry, schema string) (*replayCapture, error) {
	e, err := drift.LedgerERD(ctx, shadow, reg, schema)
	if err != nil {
		return nil, err
	}
	hashes, err := tableHashes(ctx, shadow, e, schema)
	if err != nil {
		return nil, err
	}
	schemaSQL, err := pgDump(ctx, shadowURL, "--schema-only")
	if err != nil {
		return nil, err
	}
	return &replayCapture{erd: e, hashes: hashes, schemaSQL: schemaSQL}, nil
}

// tableHashes fingerprints every table's rows, ordered by their text form so
// the physical order later UPDATEs leave behind does not matter, plus every
// sequence's position. Shadow tables hold seed data only, so hashing every row
// is cheap.
func tableHashes(ctx context.Context, db *sql.DB, e *erd.ERD, schema string) ([]TableHash, error) {
	var out []TableHash
	for _, t := range e.Tables {
		h := TableHash{Name: t.Name}
		q := `SELECT count(*), coalesce(md5(string_agg(t::text, E'\n' ORDER BY t::text)), '') FROM ` +
			pq.QuoteIdentifier(schema) + `.` + pq.QuoteIdentifier(t.Name) + ` t` // #nosec G202 -- identifiers from introspection, quoted
		if err := db.QueryRowContext(ctx, q).Scan(&h.Rows, &h.MD5); err != nil {
			return nil, fmt.Errorf("hash rows of %s: %w", t.Name, err)
		}
		out = append(out, h)
	}
	rows, err := db.QueryContext(ctx, `
		SELECT sequencename, coalesce(last_value::text, 'unset')
		FROM pg_sequences WHERE schemaname = $1`, schema)
	if err != nil {
		return nil, fmt.Errorf("read sequences: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, last string
		if err := rows.Scan(&name, &last); err != nil {
			return nil, err
		}
		if isBookkeeping(name) {
			continue
		}
		out = append(out, TableHash{Name: "sequence " + name, MD5: last})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b TableHash) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// isBookkeeping matches dbmgr's own tables and their sequences, which differ
// between any two replays and are never part of a baseline.
func isBookkeeping(name string) bool {
	for _, t := range drift.BookkeepingTables() {
		if name == t || strings.HasPrefix(name, t+"_") {
			return true
		}
	}
	return false
}

func diffHashes(before, after []TableHash) []TableHashDiff {
	b := make(map[string]TableHash, len(before))
	for _, h := range before {
		b[h.Name] = h
	}
	a := make(map[string]TableHash, len(after))
	for _, h := range after {
		a[h.Name] = h
	}
	var out []TableHashDiff
	for name := range b {
		if b[name] != a[name] {
			out = append(out, TableHashDiff{Name: name, Before: b[name], After: a[name]})
		}
	}
	for name := range a {
		if _, ok := b[name]; !ok {
			out = append(out, TableHashDiff{Name: name, After: a[name]})
		}
	}
	slices.SortFunc(out, func(x, y TableHashDiff) int { return strings.Compare(x.Name, y.Name) })
	return out
}

// firstDifferentLine is 1-based; 0 means equal.
func firstDifferentLine(a, b []byte) int {
	if bytes.Equal(a, b) {
		return 0
	}
	al, bl := bytes.Split(a, []byte("\n")), bytes.Split(b, []byte("\n"))
	for i := 0; i < len(al) && i < len(bl); i++ {
		if !bytes.Equal(al[i], bl[i]) {
			return i + 1
		}
	}
	return min(len(al), len(bl)) + 1
}

type baselineHeader struct {
	sequence    int
	schemaMajor int
	replaces    []int
	hash        string
	tables      []string
	from        string
}

func renderBaseline(h baselineHeader, body []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "-- @migration sequence=%d name=baseline schema_major=%d replaces=%s replaces_hash=%s tables=%s\n",
		h.sequence, h.schemaMajor, migration.FormatSequenceList(h.replaces), h.hash, strings.Join(h.tables, ","))
	b.WriteString("-- @rollback: not-possible\n\n")
	fmt.Fprintf(&b, "-- Generated by dbmgr schema squash from ledger %s. Do not edit; squash again.\n", h.from)
	fmt.Fprintf(&b, "-- Stands in for migrations %s: a database that applied exactly those adopts\n", migration.FormatSequenceList(h.replaces))
	b.WriteString("-- it without running it, and a fresh database runs it. Order is pg_dump's:\n")
	b.WriteString("-- tables, then the rows a replay into an empty database leaves behind, then\n")
	b.WriteString("-- keys, indexes and constraints.\n\n")
	b.Write(body)
	b.WriteString("\n")
	return b.Bytes()
}

// bookkeepingPatterns are the pg_dump exclusions for dbmgr's own tables and
// the sequences they own.
var bookkeepingPatterns = []string{
	"public.schema_migration*",
	"public." + drift.ShadowMarkerTable,
	"public.goose_db_version*",
}

// pgDump runs pg_dump against the shadow with ownership, grants and
// bookkeeping tables left out, and strips what is not plain SQL. The
// connection travels in the child's environment: a password on argv is
// readable by every local user.
func pgDump(ctx context.Context, shadowURL string, mode ...string) ([]byte, error) {
	env, err := pgEnv(shadowURL)
	if err != nil {
		return nil, err
	}
	args := append([]string{"--no-owner", "--no-privileges"}, mode...)
	for _, p := range bookkeepingPatterns {
		args = append(args, "--exclude-table="+p)
	}
	cmd := exec.CommandContext(ctx, "pg_dump", args...) // #nosec G204 -- fixed binary; args are this file's constants
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("squash: pg_dump %s: %w: %s", strings.Join(mode, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stripPgDump(out), nil
}

// pgEnv maps a postgres:// URL onto libpq's environment variables.
func pgEnv(rawURL string) ([]string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return nil, fmt.Errorf("squash: the shadow URL must be a postgres:// URL")
	}
	env := []string{"PGDATABASE=" + strings.TrimPrefix(u.Path, "/"), "PGAPPNAME=dbmgr-squash"}
	if h := u.Hostname(); h != "" {
		env = append(env, "PGHOST="+h)
	}
	if p := u.Port(); p != "" {
		env = append(env, "PGPORT="+p)
	}
	if u.User != nil {
		env = append(env, "PGUSER="+u.User.Username())
		if pw, ok := u.User.Password(); ok {
			env = append(env, "PGPASSWORD="+pw)
		}
	}
	for _, p := range []struct{ param, env string }{
		{"sslmode", "PGSSLMODE"}, {"sslrootcert", "PGSSLROOTCERT"}, {"sslcert", "PGSSLCERT"},
		{"sslkey", "PGSSLKEY"}, {"connect_timeout", "PGCONNECT_TIMEOUT"},
	} {
		if v := u.Query().Get(p.param); v != "" {
			env = append(env, p.env+"="+v)
		}
	}
	slices.Sort(env)
	return env, nil
}

var rePgDumpVersion = regexp.MustCompile(`\(PostgreSQL\) (\d+)`)

// checkPgDump refuses before any replay when pg_dump is missing or older than
// the server, which pg_dump would otherwise refuse only after a full replay.
func checkPgDump(ctx context.Context, db *sql.DB) error {
	out, err := exec.CommandContext(ctx, "pg_dump", "--version").Output()
	if err != nil {
		return fmt.Errorf("squash: pg_dump not runnable (it must be on PATH, at the server's major version or newer): %w", err)
	}
	m := rePgDumpVersion.FindSubmatch(out)
	if m == nil {
		return fmt.Errorf("squash: unrecognised pg_dump version %q", strings.TrimSpace(string(out)))
	}
	client, _ := strconv.Atoi(string(m[1]))
	var serverNum int
	if err := db.QueryRowContext(ctx, `SELECT current_setting('server_version_num')::int`).Scan(&serverNum); err != nil {
		return fmt.Errorf("squash: read server version: %w", err)
	}
	if server := serverNum / 10000; client < server {
		return fmt.Errorf("squash: pg_dump %d is older than the shadow's Postgres %d", client, server)
	}
	return nil
}

// stripPgDump drops what pg_dump writes for psql rather than for a migration:
// comments, session SETs, the search_path reset (session-wide; it would leak
// into every later migration on the connection), \restrict guards and any
// OWNER TO. It also drops the public schema's comment, which pg_dump emits
// only because the shadow wipe recreated public, and which needs schema
// ownership a migration role may not have. Lines inside a single-quoted
// literal are kept, so a seed value that happens to start with "SET " survives.
// ponytail: tracks single quotes only; a dollar-quoted function body containing
// such a line would be cut. No migration defines a function today.
func stripPgDump(dump []byte) []byte {
	var out []string
	inString := false
	for _, line := range strings.Split(string(dump), "\n") {
		if !inString && dropDumpLine(line) {
			continue
		}
		if strings.Count(line, "'")%2 == 1 {
			inString = !inString
		}
		if line == "" && (len(out) == 0 || out[len(out)-1] == "") {
			continue
		}
		out = append(out, line)
	}
	return []byte(strings.TrimSpace(strings.Join(out, "\n")))
}

func dropDumpLine(line string) bool {
	switch {
	case strings.HasPrefix(line, "--"),
		strings.HasPrefix(line, `\restrict`),
		strings.HasPrefix(line, `\unrestrict`),
		strings.HasPrefix(line, "SET "),
		strings.HasPrefix(line, "SELECT pg_catalog.set_config("),
		strings.HasPrefix(line, "COMMENT ON SCHEMA public IS "),
		strings.HasPrefix(line, "ALTER ") && strings.Contains(line, " OWNER TO "):
		return true
	}
	return false
}
