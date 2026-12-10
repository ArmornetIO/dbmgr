// Package ui serves the dbmgr console: a static SPA plus the read-only JSON API
// it reads.
//
// The bundle is built from showcase's examples/dbmgr and embedded, so
// the shipped binary is a single file with no runtime asset dependency. When
// dist/ holds only its .gitkeep — a source checkout that has not run the UI
// build — Serve still starts and reports that at the root, rather than failing.
//
// Everything here reads. Applying, reverting and generating migrations stay in
// the CLI: a browser tab is the wrong place to hold the only confirmation step
// in front of a schema change.
//
// Config arrives as parameters, never from the environment — a library must not
// know what its host's env vars are called.
package ui

import (
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/ArmornetIO/dbmgr/drift"

	"github.com/ArmornetIO/dbmgr/ledger"

	"github.com/ArmornetIO/dbmgr/erd"
	"github.com/ArmornetIO/dbmgr/migration"
)

//go:embed all:dist
var dist embed.FS

// showcaseConsole is where the bundle's source and build steps live.
const showcaseConsole = "https://github.com/ArmornetIO/showcase/tree/main/examples/dbmgr"

// Config is everything the console can be given. Every field is optional: the
// views backed by a missing piece report why they are empty instead of failing,
// because "I started the console without a shadow database" is a normal state
// and a 500 does not say that.
type Config struct {
	// DBURL is the live database being inspected.
	DBURL string

	// ShadowURL is the throwaway database the migrations are replayed into
	// to reconstruct what the schema *should* be. Drift and any compare against
	// the ledger need it; there is no way to fake it, replaying migrations
	// requires a real server.
	ShadowURL string

	// Registry holds the migrations. Nil means the console was started
	// without one — the ledger, drift and environments views say so.
	Registry *migration.Registry

	// Envs maps an environment name ("staging", "prod") to its database URL,
	// for the environments matrix.
	Envs map[string]string

	// Schema defaults to "public" when empty.
	Schema string

	// Grouper groups the diagram's tables; nil puts them all in "other".
	Grouper erd.Grouper
}

func (c Config) schema() string {
	if s := strings.TrimSpace(c.Schema); s != "" {
		return s
	}
	return "public"
}

// Serve starts the console on addr. An empty Config is valid: the SPA loads and
// each endpoint reports what it is missing, which is friendlier than refusing to
// boot over a connection string the user may be about to fix.
func Serve(addr string, cfg Config) error {
	mux := http.NewServeMux()
	mux.Handle("/api/", APIHandler(cfg))
	mux.Handle("/", SPAHandler())

	fmt.Printf("dbmgr ui: listening on %s\n", addr)
	// An explicit Server rather than ListenAndServe: the package-level helper
	// gives no way to bound the header phase, which is the Slowloris window.
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return srv.ListenAndServe()
}

// SPAHandler serves the embedded bundle, falling back to index.html so client
// routing works on a deep link.
func SPAHandler() http.Handler {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		return placeholder("dbmgr ui: embedded bundle unreadable")
	}
	if _, err := fs.Stat(sub, "index.html"); err != nil {
		return placeholder("dbmgr ui: no bundle embedded. The console is built from showcase:\n" + showcaseConsole)
	}
	files := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p == "" {
			files.ServeHTTP(w, r)
			return
		}
		if _, err := fs.Stat(sub, p); err != nil {
			r = r.Clone(r.Context())
			r.URL.Path = "/"
		}
		files.ServeHTTP(w, r)
	})
}

func placeholder(msg string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, msg)
	})
}

// Capabilities tells the console which views can hold data, so it can explain a
// disabled tab up front rather than after a failed request.
type Capabilities struct {
	Database     bool     `json:"database"`
	Shadow       bool     `json:"shadow"`
	Registry     bool     `json:"registry"`
	Environments []string `json:"environments"`
	Schema       string   `json:"schema"`
	// TakenAt is set only when serving a snapshot (SnapshotHandler): the
	// console is then showing the past, and says how far back.
	TakenAt *time.Time `json:"takenAt,omitempty"`
}

// APIHandler exposes the read-only endpoints the console consumes.
func APIHandler(cfg Config) http.Handler {
	mux := http.NewServeMux()

	// The missing-connection message is the whole error, not a fragment: it is
	// read by a person looking at a blank tab, and "set this and restart" is the
	// only useful thing to say.
	open := func(url, missing string) (*sql.DB, error) {
		if strings.TrimSpace(url) == "" {
			return nil, errors.New(missing)
		}
		return sql.Open("postgres", url)
	}
	openLive := func() (*sql.DB, error) {
		return open(cfg.DBURL, "no database configured (set DATABASE_URL or pass --db-url)")
	}
	openShadow := func() (*sql.DB, error) {
		return open(cfg.ShadowURL, "no shadow database configured (set SHADOW_DATABASE_URL or pass --shadow-url)")
	}
	registry := func() (*migration.Registry, error) {
		if cfg.Registry == nil {
			return nil, fmt.Errorf("no migrations loaded (pass --migrations or set DBMGR_MIGRATIONS)")
		}
		return cfg.Registry, nil
	}

	mux.HandleFunc("/api/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	mux.HandleFunc("/api/capabilities", func(w http.ResponseWriter, _ *http.Request) {
		envs := make([]string, 0, len(cfg.Envs))
		for name := range cfg.Envs {
			envs = append(envs, name)
		}
		sort.Strings(envs)
		writeJSON(w, http.StatusOK, Capabilities{
			Database:     strings.TrimSpace(cfg.DBURL) != "",
			Shadow:       strings.TrimSpace(cfg.ShadowURL) != "",
			Registry:     cfg.Registry != nil,
			Environments: envs,
			Schema:       cfg.schema(),
		})
	})

	mux.HandleFunc("/api/erd", func(w http.ResponseWriter, r *http.Request) {
		db, err := openLive()
		if err != nil {
			writeErr(w, err)
			return
		}
		defer db.Close()
		e, err := erd.Introspect(r.Context(), db, orDefault(r.URL.Query().Get("schema"), cfg.schema()))
		if err != nil {
			writeErr(w, err)
			return
		}
		e.ApplyGroups(cfg.Grouper)
		writeJSON(w, http.StatusOK, e)
	})

	mux.HandleFunc("/api/captures", func(w http.ResponseWriter, r *http.Request) {
		db, err := openLive()
		if err != nil {
			writeErr(w, err)
			return
		}
		defer db.Close()
		captures, err := erd.ListCaptures(r.Context(), db)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, captures)
	})

	mux.HandleFunc("/api/events", func(w http.ResponseWriter, r *http.Request) {
		db, err := openLive()
		if err != nil {
			writeErr(w, err)
			return
		}
		defer db.Close()
		events, err := ledger.QueryEvents(r.Context(), db, 100)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, events)
	})

	// The ledger with each migration's derived state (applied, pending,
	// reverted, checksum_drift, orphan_applied) — the migrations joined against
	// what the database says it ran.
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		reg, err := registry()
		if err != nil {
			writeErr(w, err)
			return
		}
		db, err := openLive()
		if err != nil {
			writeErr(w, err)
			return
		}
		defer db.Close()
		entries, err := ledger.Status(r.Context(), db, reg)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, entries)
	})

	// Live schema vs. the migrations replayed onto the shadow database, plus the
	// ledger states. This is the one endpoint that cannot degrade: without a
	// shadow database there is nothing to compare against.
	mux.HandleFunc("/api/drift", func(w http.ResponseWriter, r *http.Request) {
		reg, err := registry()
		if err != nil {
			writeErr(w, err)
			return
		}
		live, err := openLive()
		if err != nil {
			writeErr(w, err)
			return
		}
		defer live.Close()
		shadow, err := openShadow()
		if err != nil {
			writeErr(w, err)
			return
		}
		defer shadow.Close()
		report, err := drift.AgainstLedger(r.Context(), live, shadow, reg, cfg.schema())
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, report)
	})

	// An arbitrary pair of schema sources diffed against each other. Refs are
	// "live", "ledger", "env:<name>" and "capture:<id>" — the same vocabulary
	// the CLI's compare verb uses.
	mux.HandleFunc("/api/compare", func(w http.ResponseWriter, r *http.Request) {
		sourceRef := orDefault(r.URL.Query().Get("source"), "live")
		targetRef := orDefault(r.URL.Query().Get("target"), "ledger")

		src, err := resolveERD(r, cfg, sourceRef, openLive, openShadow, registry)
		if err != nil {
			writeErr(w, fmt.Errorf("source %q: %w", sourceRef, err))
			return
		}
		tgt, err := resolveERD(r, cfg, targetRef, openLive, openShadow, registry)
		if err != nil {
			writeErr(w, fmt.Errorf("target %q: %w", targetRef, err))
			return
		}

		// dbmgr's own bookkeeping tables exist on every side but are never part
		// of what the user is comparing — leaving them in reports drift that no
		// migration will ever resolve.
		drift.StripBookkeeping(src)
		drift.StripBookkeeping(tgt)

		writeJSON(w, http.StatusOK, erd.Compare(src, tgt))
	})

	// Which migrations each configured environment has applied, as a matrix.
	mux.HandleFunc("/api/environments", func(w http.ResponseWriter, r *http.Request) {
		reg, err := registry()
		if err != nil {
			writeErr(w, err)
			return
		}
		dbs := map[string]*sql.DB{}
		for name, url := range cfg.Envs {
			db, openErr := open(url, "no database configured")
			if openErr != nil {
				continue
			}
			defer db.Close()
			dbs[name] = db
		}
		writeJSON(w, http.StatusOK, drift.BuildEnvironments(r.Context(), dbs, reg))
	})

	return mux
}

// resolveERD turns a source ref into a schema model. It mirrors the CLI's
// vocabulary so a comparison described in the console can be reproduced on the
// command line verbatim.
func resolveERD(
	r *http.Request,
	cfg Config,
	ref string,
	openLive, openShadow func() (*sql.DB, error),
	registry func() (*migration.Registry, error),
) (*erd.ERD, error) {
	ctx := r.Context()
	schema := cfg.schema()

	switch {
	case ref == "live":
		db, err := openLive()
		if err != nil {
			return nil, err
		}
		defer db.Close()
		return erd.Introspect(ctx, db, schema)

	case ref == "ledger":
		reg, err := registry()
		if err != nil {
			return nil, err
		}
		shadow, err := openShadow()
		if err != nil {
			return nil, err
		}
		defer shadow.Close()
		return drift.LedgerERD(ctx, shadow, reg, schema)

	case strings.HasPrefix(ref, "capture:"):
		db, err := openLive()
		if err != nil {
			return nil, err
		}
		defer db.Close()
		e, _, err := erd.LoadCapture(ctx, db, strings.TrimPrefix(ref, "capture:"))
		return e, err

	case strings.HasPrefix(ref, "env:"):
		name := strings.TrimPrefix(ref, "env:")
		url, ok := cfg.Envs[name]
		if !ok {
			return nil, fmt.Errorf("unknown environment %q", name)
		}
		db, err := sql.Open("postgres", url)
		if err != nil {
			return nil, err
		}
		defer db.Close()
		return erd.Introspect(ctx, db, schema)
	}

	return nil, fmt.Errorf("unknown ref (want live, ledger, env:<name> or capture:<id>)")
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}

func orDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}
