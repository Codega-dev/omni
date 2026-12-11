package main

import (
	"encoding/json"
	"net/http"
)

// pluginKillHandler serves POST /plugins/kill {"id":"<uuid>"} — the GUI's
// way to bounce a plugin. Operator-gated (same adminGate as /schema/*).
// The server sends a terminal shutdown frame down the plugin's
// registration connection and closes it; the SDK exits non-zero and
// systemd's Restart=on-failure brings up a fresh process. The normal
// disconnect path then records connected=false and publishes the
// plugins.updated event, so subscribed cards flip without
// any extra plumbing here.
//
// kill is Engine.KillPlugin; the row id resolves to the announced name
// for the live-session lookup. 404 means "no such row, or not connected
// right now" — the GUI hides the kill affordance on disconnected cards
// (no dead controls), so hitting it is a race with a crash, not an
// error worth distinguishing.
func pluginKillHandler(gate *adminGate, store *pluginStore, kill func(pluginID, reason string) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !gate.allowed(req) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var body struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.ID == "" {
			http.Error(w, `{"error":"id is required"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		name, _, found, err := store.ResolvePlugin(req.Context(), body.ID)
		if err != nil {
			http.Error(w, `{"error":"lookup failed"}`, http.StatusInternalServerError)
			return
		}
		var connID string
		connected := false
		if found {
			connID, connected = store.ConnectedPluginID(name)
		}
		if !found || !connected || !kill(connID, "killed by operator via /plugins/kill") {
			reason := "plugin not connected"
			if !found {
				reason = "unknown plugin"
			}
			auditAdmin(req.Context(), gate.pool, nil, adminAuditEvent{Action: "plugin.kill", ResourceType: "plugins", Message: "kill attempted, " + reason + ": " + body.ID, Source: "admin", RequestIP: req.RemoteAddr})
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"killed": false, "error": reason})
			return
		}
		auditAdmin(req.Context(), gate.pool, nil, adminAuditEvent{Action: "plugin.kill", ResourceType: "plugins", ResourceID: connID, Message: "killed by operator: " + name, Source: "admin", RequestIP: req.RemoteAddr})
		_ = json.NewEncoder(w).Encode(map[string]any{"killed": true})
	})
}
