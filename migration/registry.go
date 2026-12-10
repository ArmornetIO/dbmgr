package migration

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/ArmornetIO/dbmgr/sqlutil"
)

// Registry holds all compile-time registered migrations.
type Registry struct {
	mu         sync.Mutex
	migrations []Migration
}

// A library must not own process state, so there is no package-level registry.
// The host declares its own and loads it from a Source — see
// model/schema in this repo, or AddSource/NewFSSource below.

// Register adds m. Panics on duplicate sequence — caught at startup.
func (r *Registry) Register(m Migration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.migrations {
		if existing.Sequence == m.Sequence {
			panic(fmt.Sprintf("dbmgr: duplicate migration sequence %d (existing: %q, new: %q)", m.Sequence, existing.Name, m.Name))
		}
	}
	r.migrations = append(r.migrations, m)
	sort.Slice(r.migrations, func(i, j int) bool {
		return r.migrations[i].Sequence < r.migrations[j].Sequence
	})
}

// All returns all registered migrations sorted by sequence.
func (r *Registry) All() []Migration {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Migration, len(r.migrations))
	copy(out, r.migrations)
	return out
}

// Through returns a new registry holding the migrations at or below n.
func (r *Registry) Through(n int) *Registry {
	out := &Registry{}
	for _, m := range r.All() {
		if m.Sequence <= n {
			out.migrations = append(out.migrations, m)
		}
	}
	return out
}

// ByTable returns migrations whose Tables slice contains table (or whose Tables is empty).
func (r *Registry) ByTable(table string) []Migration {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Migration
	for _, m := range r.migrations {
		if len(m.Tables) == 0 {
			out = append(out, m)
			continue
		}
		for _, t := range m.Tables {
			if t == table {
				out = append(out, m)
				break
			}
		}
	}
	return out
}

// Get returns the migration with the given sequence.
func (r *Registry) Get(sequence int) (Migration, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, m := range r.migrations {
		if m.Sequence == sequence {
			return m, true
		}
	}
	return Migration{}, false
}

// ParseHeader extracts fields from the @migration header line.
// Format: -- @migration sequence=N name=slug schema_major=N [tables=t1,t2]
func ParseHeader(content []byte) (sequence int, name string, schemaMajor int, tables []string, err error) {
	for _, line := range bytes.Split(content, []byte("\n")) {
		s := strings.TrimSpace(string(line))
		if !strings.Contains(s, "@migration") {
			continue
		}
		// Strip comment prefix
		s = strings.TrimPrefix(s, "--")
		s = strings.TrimSpace(s)
		s = strings.TrimPrefix(s, "@migration")
		s = strings.TrimSpace(s)

		fields := parseKV(s)
		if v, ok := fields["sequence"]; ok {
			sequence, err = strconv.Atoi(v)
			if err != nil {
				return 0, "", 0, nil, fmt.Errorf("dbmgr: invalid sequence %q: %w", v, err)
			}
		} else {
			return 0, "", 0, nil, fmt.Errorf("dbmgr: @migration header missing sequence")
		}
		if v, ok := fields["name"]; ok {
			name = v
		} else {
			return 0, "", 0, nil, fmt.Errorf("dbmgr: @migration header missing name")
		}
		if v, ok := fields["schema_major"]; ok {
			schemaMajor, err = strconv.Atoi(v)
			if err != nil {
				return 0, "", 0, nil, fmt.Errorf("dbmgr: invalid schema_major %q: %w", v, err)
			}
		} else {
			return 0, "", 0, nil, fmt.Errorf("dbmgr: @migration header missing schema_major")
		}
		if v, ok := fields["tables"]; ok && v != "" {
			for _, t := range strings.Split(v, ",") {
				if t = strings.TrimSpace(t); t != "" {
					tables = append(tables, t)
				}
			}
		}
		return sequence, name, schemaMajor, tables, nil
	}
	return 0, "", 0, nil, fmt.Errorf("dbmgr: no @migration header found")
}

// ParseKind reads the optional `kind=` field from the @migration
// header, defaulting to KindSchema. It is a separate function rather
// than another return value from ParseHeader so existing callers
// keep compiling unchanged.
//
// Format: -- @migration sequence=N name=slug schema_major=N kind=index tables=t
func ParseKind(content []byte) (Kind, error) {
	v := headerFields(content)["kind"]
	switch Kind(v) {
	case "":
		return KindSchema, nil
	case KindSchema, KindIndex:
		return Kind(v), nil
	default:
		return "", fmt.Errorf("dbmgr: unknown migration kind %q (want %q or %q)", v, KindSchema, KindIndex)
	}
}

// headerFields returns the key=value fields of the @migration header line, or
// nil when there is none.
func headerFields(content []byte) map[string]string {
	for _, line := range bytes.Split(content, []byte("\n")) {
		s := strings.TrimSpace(string(line))
		if !strings.Contains(s, "@migration") {
			continue
		}
		s = strings.TrimSpace(strings.TrimPrefix(s, "--"))
		return parseKV(strings.TrimSpace(strings.TrimPrefix(s, "@migration")))
	}
	return nil
}

var reSHA256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ParseReplaces reads a squash baseline's `replaces=` and
// `replaces_hash=` header fields. Both or neither: a list without its hash
// could be adopted by any database holding those sequences.
//
// Format: -- @migration sequence=58 name=baseline schema_major=1 replaces=1-2,4-57 replaces_hash=<sha256 hex> tables=…
func ParseReplaces(content []byte) (replaces []int, hash string, err error) {
	f := headerFields(content)
	list, hash := f["replaces"], f["replaces_hash"]
	if list == "" && hash == "" {
		return nil, "", nil
	}
	if list == "" || hash == "" {
		return nil, "", fmt.Errorf("dbmgr: replaces= and replaces_hash= must appear together")
	}
	if !reSHA256Hex.MatchString(hash) {
		return nil, "", fmt.Errorf("dbmgr: replaces_hash %q is not a lowercase SHA-256 hex digest", hash)
	}
	replaces, err = ParseSequenceList(list)
	if err != nil {
		return nil, "", err
	}
	return replaces, hash, nil
}

// FormatSequenceList renders ascending sequences with consecutive runs
// collapsed: [1 2 4 5 6] → "1-2,4-6". ParseSequenceList is its inverse.
func FormatSequenceList(seqs []int) string {
	var parts []string
	for i := 0; i < len(seqs); {
		j := i
		for j+1 < len(seqs) && seqs[j+1] == seqs[j]+1 {
			j++
		}
		if j == i {
			parts = append(parts, strconv.Itoa(seqs[i]))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", seqs[i], seqs[j]))
		}
		i = j + 1
	}
	return strings.Join(parts, ",")
}

// ParseSequenceList parses FormatSequenceList's output. It rejects anything
// FormatSequenceList would not produce, so a header has one spelling.
func ParseSequenceList(s string) ([]int, error) {
	if s == "" {
		return nil, fmt.Errorf("dbmgr: empty sequence list")
	}
	var out []int
	for _, part := range strings.Split(s, ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(lo)
		if err != nil || a < 1 {
			return nil, fmt.Errorf("dbmgr: sequence list %q: bad sequence %q", s, lo)
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(hi); err != nil || b <= a {
				return nil, fmt.Errorf("dbmgr: sequence list %q: bad range %q", s, part)
			}
		}
		if len(out) > 0 && a <= out[len(out)-1]+1 {
			return nil, fmt.Errorf("dbmgr: sequence list %q: %q is not ascending or should join the previous run", s, part)
		}
		for n := a; n <= b; n++ {
			out = append(out, n)
		}
	}
	return out, nil
}

// ReplacesHash is the digest a baseline records over the chain it replaces
// and adoption recomputes from a database's applied checksums. Same line shape
// as drift.LedgerHash.
func ReplacesHash(seqChecksums map[int]string, seqs []int) string {
	sorted := slices.Sorted(slices.Values(seqs))
	h := sha256.New()
	for _, seq := range sorted {
		fmt.Fprintf(h, "%d:%s\n", seq, seqChecksums[seq])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// reIndexStatement matches the only statements a KindIndex migration
// may contain. Anything else — an ALTER, an UPDATE, a CREATE TABLE — is
// rejected, because those cannot be applied safely outside a transaction and
// have no defined recovery if they fail partway.
var reIndexStatement = regexp.MustCompile(`(?is)^\s*(CREATE\s+(UNIQUE\s+)?INDEX|DROP\s+INDEX)\s`)

// ValidateIndex enforces the KindIndex contract: every
// statement must be index DDL, and must carry CONCURRENTLY. A non-concurrent
// index build has no reason to leave the transaction, so requiring it here
// turns the planner's advisory `missing_concurrently` warning into a hard rule
// for exactly the migrations that opted in.
func ValidateIndex(sql string) error {
	stmts := sqlutil.SplitStatements(sql)
	if len(stmts) == 0 {
		return fmt.Errorf("dbmgr: kind=index migration has no statements")
	}
	for _, stmt := range stmts {
		if !reIndexStatement.MatchString(stmt) {
			return fmt.Errorf("dbmgr: kind=index migration may only contain CREATE/DROP INDEX, got: %s", sqlutil.TruncateStmt(stmt))
		}
		if !strings.Contains(strings.ToUpper(stmt), "CONCURRENTLY") {
			return fmt.Errorf("dbmgr: kind=index statement must use CONCURRENTLY (that is the only reason to run outside a transaction): %s", sqlutil.TruncateStmt(stmt))
		}
	}
	return nil
}

// ParseRollbackAnnotation finds the @rollback annotation in a migration file.
func ParseRollbackAnnotation(content []byte) (rollbackSQL string, notPossible bool, found bool) {
	for _, line := range bytes.Split(content, []byte("\n")) {
		s := strings.TrimSpace(string(line))
		if !strings.Contains(s, "@rollback") {
			continue
		}
		s = strings.TrimPrefix(s, "--")
		s = strings.TrimSpace(s)
		if !strings.HasPrefix(s, "@rollback:") {
			continue
		}
		val := strings.TrimSpace(strings.TrimPrefix(s, "@rollback:"))
		if val == "not-possible" {
			return "", true, true
		}
		return val, false, true
	}
	return "", false, false
}

// extractSQL returns the SQL body of a migration file, stripping header comment lines.
func extractSQL(content []byte) string {
	var lines []string
	inHeader := true
	for _, line := range bytes.Split(content, []byte("\n")) {
		s := strings.TrimSpace(string(line))
		if inHeader && (strings.HasPrefix(s, "--") || s == "") {
			continue
		}
		inHeader = false
		lines = append(lines, string(line))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// ComputeChecksum returns the SHA-256 hex digest of content.
func ComputeChecksum(content []byte) string {
	h := sha256.Sum256(content)
	return hex.EncodeToString(h[:])
}

// parseKV parses "key=value key2=value2" from a header line.
func parseKV(s string) map[string]string {
	result := map[string]string{}
	for _, part := range strings.Fields(s) {
		idx := strings.IndexByte(part, '=')
		if idx < 0 {
			continue
		}
		result[part[:idx]] = part[idx+1:]
	}
	return result
}
