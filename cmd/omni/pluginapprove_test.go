package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"example.com/omni/internal/engine"
)

// TestPluginApprove_VerdictFlip pins the trust-verdict endpoint:
// approve reattaches a connected dark session (never kills), reject
// still kills the live session now, unknown ids 404, and the gate
// holds.
func TestPluginApprove_VerdictFlip(t *testing.T) {
	store, _ := lifecycleStore()
	store.Registered(engine.PluginRegistration{PluginID: "c1", Name: "git"})

	var killedID, reattachedID string
	var changed []string
	h := pluginApproveHandler(testOperatorGate(t), store,
		func(id, reason string) bool { killedID = id; return true },
		func(name string) { changed = append(changed, name) },
		func(id, reason string) bool { reattachedID = id; return true })

	// Reject a connected plugin → 200, session killed, converger nudged.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/approve", testOperatorBearer, `{"id":"id-git","approved":false}`))
	if w.Code != http.StatusOK {
		t.Fatalf("reject: code=%d", w.Code)
	}
	if killedID != "c1" {
		t.Errorf("killedID = %q, want c1 (revocation still severs now)", killedID)
	}
	if reattachedID != "" {
		t.Errorf("reattachedID = %q, want empty (reject kills, never reattaches)", reattachedID)
	}
	if body := w.Body.String(); !strings.Contains(body, `"approved":false`) || !strings.Contains(body, `"stopped":true`) {
		t.Errorf("body = %s, want approved:false stopped:true", body)
	}
	if len(changed) != 1 || changed[0] != "git" {
		t.Errorf("changed = %v, want [git]", changed)
	}

	// Approve a connected dark plugin → 200, reattached, never killed.
	killedID = ""
	w = httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/approve", testOperatorBearer, `{"id":"id-git","approved":true}`))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"approved":true`) {
		t.Fatalf("approve: code=%d body=%s", w.Code, w.Body.String())
	}
	if body := w.Body.String(); !strings.Contains(body, `"reattached":true`) || strings.Contains(body, `"stopped"`) {
		t.Errorf("body = %s, want reattached:true and no stopped key", body)
	}
	if reattachedID != "c1" {
		t.Errorf("reattachedID = %q, want c1 (approve reattaches the dark session)", reattachedID)
	}
	if killedID != "" {
		t.Errorf("killedID = %q, approval must not kill", killedID)
	}

	// Approve an offline plugin → 200, nothing reattached, converger nudged.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/approve", testOperatorBearer, `{"id":"id-wiki","approved":true}`))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"approved":true`) {
		t.Fatalf("approve offline: code=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"reattached":false`) {
		t.Errorf("body = %s, want reattached:false (approval never kills)", w.Body.String())
	}

	// Unknown id → 404. Bad token → 401. Missing fields → 400. GET → 405.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/approve", testOperatorBearer, `{"id":"id-nope","approved":true}`))
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown plugin: code=%d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/approve", "Bearer nope", `{"id":"id-git","approved":true}`))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("bad token: code=%d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/approve", testOperatorBearer, `{"id":"id-git"}`))
	if w.Code != http.StatusBadRequest {
		t.Errorf("missing approved: code=%d, want 400 (absent must not default to reject)", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/plugins/approve", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: code=%d", w.Code)
	}
}

// TestPluginApprove_RebindReattaches pins the rebind path with a
// reattach closure: the live session re-registers (dark, pending)
// afresh without a process bounce — reattach, never kill.
func TestPluginApprove_RebindReattaches(t *testing.T) {
	store, _ := lifecycleStore()
	store.Registered(engine.PluginRegistration{PluginID: "c1", Name: "git"})

	var killedID, reattachedID string
	h := pluginApproveHandler(testOperatorGate(t), store,
		func(id, reason string) bool { killedID = id; return true },
		nil,
		func(id, reason string) bool { reattachedID = id; return true })

	w := httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/approve", testOperatorBearer, `{"id":"id-git","rebind":true}`))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"rebound":true`) {
		t.Fatalf("rebind: code=%d body=%s", w.Code, w.Body.String())
	}
	if reattachedID != "c1" {
		t.Errorf("reattachedID = %q, want c1 (rebind reattaches)", reattachedID)
	}
	if killedID != "" {
		t.Errorf("killedID = %q, rebind must not kill when reattach is wired", killedID)
	}
	if body := w.Body.String(); !strings.Contains(body, `"reattached":true`) || strings.Contains(body, `"stopped"`) {
		t.Errorf("body = %s, want reattached:true and no stopped key", body)
	}
}

// TestSetApproved_RejectsUnknownVerdicts pins the write guard: only the
// three known verdicts reach the row; anything else is a caller bug.
func TestSetApproved_RejectsUnknownVerdicts(t *testing.T) {
	store, _ := lifecycleStore()
	if _, _, err := store.SetApproved(context.Background(), "id-git", engine.Approval("bogus")); err == nil {
		t.Error("SetApproved(bogus) returned nil, want an error — the row must keep its verdict")
	}
	name, found, err := store.SetApproved(context.Background(), "id-git", engine.ApprovalApproved)
	if err != nil || !found || name != "git" {
		t.Errorf("SetApproved(approved) = %q %v %v, want git true nil", name, found, err)
	}
}
