package ui

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"sort"
	"strings"

	"github.com/ArmornetIO/dbmgr/drift"
	"github.com/ArmornetIO/dbmgr/erd"
)

// SnapshotHandler serves the console's API from a snapshot taken elsewhere
// (drift.TakeSnapshot) instead of from a live connection — for a host that
// must not hold database credentials itself. Same routes and shapes as
// APIHandler, so the bundle cannot tell which it is talking to.
//
// load is called per request so the host decides freshness. Views the
// snapshot does not hold answer with the reason it was not taken. g groups the
// diagram; nil puts every table in "other".
func SnapshotHandler(load func(context.Context) (*drift.Snapshot, error), g erd.Grouper) http.Handler {
	mux := http.NewServeMux()

	with := func(fn func(http.ResponseWriter, *http.Request, *drift.Snapshot)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			s, err := load(r.Context())
			if err != nil {
				writeErr(w, err)
				return
			}
			fn(w, r, s)
		}
	}
	missing := func(w http.ResponseWriter, s *drift.Snapshot, section string) {
		writeErr(w, fmt.Errorf("%s: not in the reported snapshot: %s", section, s.Missing[section]))
	}

	mux.HandleFunc("/api/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	// With no snapshot yet every view is simply unavailable, which is what
	// the console already explains per tab — not a failed request.
	mux.HandleFunc("/api/capabilities", func(w http.ResponseWriter, r *http.Request) {
		s, err := load(r.Context())
		if err != nil {
			writeJSON(w, http.StatusOK, Capabilities{Environments: []string{}})
			return
		}
		envs := make([]string, 0, len(s.EnvErds))
		for name := range s.EnvErds {
			envs = append(envs, name)
		}
		sort.Strings(envs)
		taken := s.TakenAt
		writeJSON(w, http.StatusOK, Capabilities{
			Database:     s.Erd != nil,
			Shadow:       s.Drift != nil,
			Registry:     s.Ledger != nil,
			Environments: envs,
			Schema:       s.Schema,
			TakenAt:      &taken,
		})
	})

	mux.HandleFunc("/api/erd", with(func(w http.ResponseWriter, _ *http.Request, s *drift.Snapshot) {
		if s.Erd == nil {
			writeJSON(w, http.StatusOK, s.Erd)
			return
		}
		// A clone: load may hand every request the same cached snapshot.
		e := cloneERD(s.Erd)
		e.ApplyGroups(g)
		writeJSON(w, http.StatusOK, e)
	}))
	mux.HandleFunc("/api/captures", with(func(w http.ResponseWriter, _ *http.Request, s *drift.Snapshot) {
		if s.Captures == nil {
			missing(w, s, drift.SectionCaptures)
			return
		}
		writeJSON(w, http.StatusOK, s.Captures)
	}))
	mux.HandleFunc("/api/events", with(func(w http.ResponseWriter, _ *http.Request, s *drift.Snapshot) {
		if s.Events == nil {
			missing(w, s, drift.SectionEvents)
			return
		}
		writeJSON(w, http.StatusOK, s.Events)
	}))
	mux.HandleFunc("/api/status", with(func(w http.ResponseWriter, _ *http.Request, s *drift.Snapshot) {
		if s.Ledger == nil {
			missing(w, s, drift.SectionLedger)
			return
		}
		writeJSON(w, http.StatusOK, s.Ledger)
	}))
	mux.HandleFunc("/api/drift", with(func(w http.ResponseWriter, _ *http.Request, s *drift.Snapshot) {
		if s.Drift == nil {
			missing(w, s, drift.SectionDrift)
			return
		}
		writeJSON(w, http.StatusOK, s.Drift)
	}))
	mux.HandleFunc("/api/environments", with(func(w http.ResponseWriter, _ *http.Request, s *drift.Snapshot) {
		if s.Environments == nil {
			missing(w, s, drift.SectionEnvironments)
			return
		}
		writeJSON(w, http.StatusOK, s.Environments)
	}))
	mux.HandleFunc("/api/compare", with(func(w http.ResponseWriter, r *http.Request, s *drift.Snapshot) {
		sourceRef := orDefault(r.URL.Query().Get("source"), "live")
		targetRef := orDefault(r.URL.Query().Get("target"), "ledger")
		src, err := snapshotERD(s, sourceRef)
		if err != nil {
			writeErr(w, fmt.Errorf("source %q: %w", sourceRef, err))
			return
		}
		tgt, err := snapshotERD(s, targetRef)
		if err != nil {
			writeErr(w, fmt.Errorf("target %q: %w", targetRef, err))
			return
		}
		// Clones: StripBookkeeping compacts in place, and src and tgt may be the
		// same ERD (live against live).
		srcCopy, tgtCopy := cloneERD(src), cloneERD(tgt)
		drift.StripBookkeeping(srcCopy)
		drift.StripBookkeeping(tgtCopy)
		writeJSON(w, http.StatusOK, erd.Compare(srcCopy, tgtCopy))
	}))

	return mux
}

// cloneERD copies the parts StripBookkeeping rewrites.
func cloneERD(e *erd.ERD) *erd.ERD {
	c := *e
	c.Tables = append([]erd.Table(nil), e.Tables...)
	c.ForeignKeys = append([]erd.ForeignKey(nil), e.ForeignKeys...)
	c.Groups = make(map[string]erd.Group, len(e.Groups))
	maps.Copy(c.Groups, e.Groups)
	return &c
}

// snapshotERD resolves a compare ref against what the snapshot carries. The
// vocabulary is resolveERD's; a capture is the one ref a snapshot cannot answer,
// because captures are stored in the database and only their index travels.
func snapshotERD(s *drift.Snapshot, ref string) (*erd.ERD, error) {
	switch {
	case ref == "live":
		return s.Erd, nil
	case ref == "ledger":
		if s.LedgerErd == nil {
			return nil, fmt.Errorf("not in the reported snapshot: %s", s.Missing[drift.SectionDrift])
		}
		return s.LedgerErd, nil
	case strings.HasPrefix(ref, "env:"):
		if e, ok := s.EnvErds[strings.TrimPrefix(ref, "env:")]; ok {
			return e, nil
		}
		return nil, fmt.Errorf("unknown environment %q", strings.TrimPrefix(ref, "env:"))
	case strings.HasPrefix(ref, "capture:"):
		return nil, errors.New("captures are not carried in a reported snapshot; compare them with `dbmgr ui` beside the database")
	}
	return nil, errors.New("unknown ref (want live, ledger, env:<name> or capture:<id>)")
}
