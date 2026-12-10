package ui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ArmornetIO/dbmgr/drift"
	"github.com/ArmornetIO/dbmgr/erd"
)

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

func snapshotOf(s *drift.Snapshot) http.Handler {
	return SnapshotHandler(func(context.Context) (*drift.Snapshot, error) { return s, nil }, nil)
}

// The false green this handler exists to prevent: a snapshot taken without a
// shadow database must not answer the drift view with "no drift".
func TestMissingDriftIsAnErrorWithItsReasonNotAnEmptyReport(t *testing.T) {
	h := snapshotOf(&drift.Snapshot{
		Erd:     &erd.ERD{},
		Missing: map[string]string{drift.SectionDrift: "no shadow database configured"},
	})
	w := get(t, h, "/api/drift")
	if w.Code == http.StatusOK || !strings.Contains(w.Body.String(), "no shadow database configured") {
		t.Fatalf("drift: %d %s — want an error naming the reason", w.Code, w.Body)
	}
	var caps Capabilities
	_ = json.Unmarshal(get(t, h, "/api/capabilities").Body.Bytes(), &caps)
	if caps.Shadow || !caps.Database || caps.TakenAt == nil {
		t.Fatalf("capabilities = %+v, want database, no shadow, a takenAt", caps)
	}
}

func TestNoSnapshotYetDisablesEveryViewWithoutFailingCapabilities(t *testing.T) {
	h := SnapshotHandler(func(context.Context) (*drift.Snapshot, error) {
		return nil, errors.New("no snapshot has been taken yet")
	}, nil)
	if w := get(t, h, "/api/capabilities"); w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"database":true`) {
		t.Fatalf("capabilities: %d %s", w.Code, w.Body)
	}
	if w := get(t, h, "/api/erd"); !strings.Contains(w.Body.String(), "no snapshot has been taken yet") {
		t.Fatalf("erd: %d %s — want the load error", w.Code, w.Body)
	}
}

// Comparing an ERD with itself strips bookkeeping twice from one source; it
// must stay identical, and must not rewrite the snapshot it was served from.
func TestCompareLiveAgainstItselfIsIdenticalAndLeavesTheSnapshotAlone(t *testing.T) {
	e := &erd.ERD{
		Tables: []erd.Table{{Name: "schema_migrations"}, {Name: "widgets"}, {Name: "gadgets"}},
		Groups: map[string]erd.Group{},
	}
	h := snapshotOf(&drift.Snapshot{Erd: e, TakenAt: time.Now()})
	w := get(t, h, "/api/compare?source=live&target=live")
	if w.Code != http.StatusOK {
		t.Fatalf("compare: %d %s", w.Code, w.Body)
	}
	if len(e.Tables) != 3 || e.Tables[0].Name != "schema_migrations" {
		t.Fatalf("snapshot ERD was rewritten: %+v", e.Tables)
	}
	if strings.Contains(w.Body.String(), "source_only") || strings.Contains(w.Body.String(), "target_only") {
		t.Fatalf("live vs live reported differences: %s", w.Body)
	}
}
