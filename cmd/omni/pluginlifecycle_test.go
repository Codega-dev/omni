package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"example.com/omni/internal/engine"
)

// lifecycleDB steers the store's id lookups: which row uuids resolve,
// to what name, and what the switch says. Everything else delegates to
// the recorder.
type lifecycleDB struct {
	*recordingDB
	rows map[string]lifecycleRow
}

type lifecycleRow struct {
	name    string
	enabled bool
}

func (d *lifecycleDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	switch {
	// ResolvePlugin reads name + switch by row id.
	case strings.Contains(sql, "FROM plugins WHERE id ="):
		return fakeRow{scan: func(dest ...any) error {
			row, ok := d.rows[args[0].(string)]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(*string) = row.name
			*dest[1].(*bool) = row.enabled
			return nil
		}}
	case strings.Contains(sql, "UPDATE plugins SET enabled"):
		return fakeRow{scan: func(dest ...any) error {
			row, ok := d.rows[args[0].(string)]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(*string) = "row-" + row.name
			*dest[1].(*string) = row.name
			return nil
		}}
	case strings.Contains(sql, "UPDATE plugins SET approved"), strings.Contains(sql, "UPDATE plugins SET identity = NULL"):
		return fakeRow{scan: func(dest ...any) error {
			row, ok := d.rows[args[0].(string)]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(*string) = "row-" + row.name
			*dest[1].(*string) = row.name
			return nil
		}}
	default:
		return d.recordingDB.QueryRow(context.Background(), sql, args...)
	}
}

func lifecycleStore() (*pluginStore, *lifecycleDB) {
	db := &lifecycleDB{recordingDB: &recordingDB{}, rows: map[string]lifecycleRow{
		"id-git":  {name: "git", enabled: true},
		"id-wiki": {name: "wiki", enabled: true},
	}}
	return newPluginStore(db, slog.Default()), db
}

func lifecycleRequest(path, auth, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	return r
}

func TestPluginEnable_SwitchAndGate(t *testing.T) {
	store, _ := lifecycleStore()
	var changed []string
	var reattachedID string
	h := pluginEnableHandler(testOperatorGate(t), store,
		func(name string) { changed = append(changed, name) },
		func(id, reason string) bool { reattachedID = id; return true })

	// Wrong token → 401, no switch write, no converge nudge.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/enable", "Bearer nope", `{"id":"id-git"}`))
	if w.Code != http.StatusUnauthorized || len(changed) != 0 {
		t.Fatalf("bad token: code=%d changed=%v", w.Code, changed)
	}

	// Unknown id → 404.
	store404, _ := lifecycleStore()
	store404.pool.(*lifecycleDB).rows = map[string]lifecycleRow{}
	h404 := pluginEnableHandler(testOperatorGate(t), store404, nil)
	w = httptest.NewRecorder()
	h404.ServeHTTP(w, lifecycleRequest("/plugins/enable", testOperatorBearer, `{"id":"id-nope"}`))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown plugin: code=%d", w.Code)
	}

	// Known id, offline → 200, switch flipped, converger nudged, nothing reattached.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/enable", testOperatorBearer, `{"id":"id-git"}`))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"enabled":true`) {
		t.Fatalf("enable: code=%d body=%s", w.Code, w.Body.String())
	}
	if len(changed) != 1 || changed[0] != "git" {
		t.Fatalf("changed = %v, want [git]", changed)
	}
	if !strings.Contains(w.Body.String(), `"reattached":false`) {
		t.Errorf("body = %s, want reattached:false (offline)", w.Body.String())
	}

	// Known id, connected dark session → reattach moves it live.
	store.Registered(engine.PluginRegistration{PluginID: "c1", Name: "git"})
	w = httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/enable", testOperatorBearer, `{"id":"id-git"}`))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"reattached":true`) {
		t.Fatalf("enable connected: code=%d body=%s", w.Code, w.Body.String())
	}
	if reattachedID != "c1" {
		t.Errorf("reattachedID = %q, want c1 (enable reattaches the dark session)", reattachedID)
	}

	// Missing id → 400; GET → 405.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/enable", testOperatorBearer, `{}`))
	if w.Code != http.StatusBadRequest {
		t.Errorf("empty id: code=%d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/plugins/enable", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: code=%d", w.Code)
	}
}

func TestPluginDisable_ReattachesLiveSession(t *testing.T) {
	store, _ := lifecycleStore()
	store.Registered(engine.PluginRegistration{PluginID: "c1", Name: "git"})

	var reattachedID string
	var changed []string
	h := pluginDisableHandler(testOperatorGate(t), store,
		func(id, reason string) bool { reattachedID = id; return true },
		func(name string) { changed = append(changed, name) })

	w := httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/disable", testOperatorBearer, `{"id":"id-git"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("disable: code=%d", w.Code)
	}
	if reattachedID != "c1" {
		t.Errorf("reattachedID = %q, want c1 (disable reattaches, never shutdown)", reattachedID)
	}
	if body := w.Body.String(); !strings.Contains(body, `"reattached":true`) || strings.Contains(body, `"stopped"`) {
		t.Errorf("body = %s, want reattached:true and no stopped key", body)
	}
	if len(changed) != 1 {
		t.Errorf("changed = %v, want one converge nudge", changed)
	}

	// Offline plugin disables cleanly with reattached:false.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/disable", testOperatorBearer, `{"id":"id-wiki"}`))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"reattached":false`) {
		t.Fatalf("offline disable: code=%d body=%s", w.Code, w.Body.String())
	}
}

func TestPluginRestart_Guards(t *testing.T) {
	newHandler := func(rows map[string]lifecycleRow) (*pluginStore, *lifecycleDB, http.Handler) {
		store, db := lifecycleStore()
		db.rows = rows
		var killed string
		h := pluginRestartHandler(testOperatorGate(t), store,
			func(id, reason string) bool { killed = id; return true })
		_ = killed
		return store, db, h
	}

	// Disabled → 409, kill never invoked.
	store, _, h := newHandler(map[string]lifecycleRow{"id-git": {name: "git", enabled: false}})
	store.Registered(engine.PluginRegistration{PluginID: "c1", Name: "git"})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/restart", testOperatorBearer, `{"id":"id-git"}`))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "disabled") {
		t.Fatalf("disabled restart: code=%d body=%s", w.Code, w.Body.String())
	}

	// Unknown id → 404.
	_, _, h = newHandler(map[string]lifecycleRow{})
	w = httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/restart", testOperatorBearer, `{"id":"id-nope"}`))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown restart: code=%d, want 404", w.Code)
	}

	// Enabled but offline → 404 (the benign race, like kill).
	_, _, h = newHandler(map[string]lifecycleRow{"id-git": {name: "git", enabled: true}})
	w = httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/restart", testOperatorBearer, `{"id":"id-git"}`))
	if w.Code != http.StatusNotFound {
		t.Fatalf("offline restart: code=%d, want 404", w.Code)
	}

	// Enabled and connected → bounce.
	store, _, h = newHandler(map[string]lifecycleRow{"id-git": {name: "git", enabled: true}})
	store.Registered(engine.PluginRegistration{PluginID: "c9", Name: "git"})
	w = httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/restart", testOperatorBearer, `{"id":"id-git"}`))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"restarted":true`) {
		t.Fatalf("restart: code=%d body=%s", w.Code, w.Body.String())
	}
}

func TestResolvePlugin_UnknownID(t *testing.T) {
	store, db := lifecycleStore()
	db.rows = map[string]lifecycleRow{}
	_, _, found, err := store.ResolvePlugin(context.Background(), "id-nope")
	if err != nil || found {
		t.Fatalf("ResolvePlugin = (found %v, err %v), want not-found", found, err)
	}
}
