package main

import (
	"context"
	"encoding/json"
	"net/http"
)

// The plugin lifecycle endpoints are the GUI's operator switchboard for
// the merged plugin rows (cmd/omni/plugins_roster.go): enable and disable flip
// the row's switch by id, restart bounces a live plugin. All three share
// the kill endpoint's adminGate — a system_admin user's key — and each
// records its audit event inline (see
// adminAuditRoutes: the coverage test requires the auditAdmin call to
// live in the handler body).
//
// changed, when non-nil, fires after a successful switch flip so the
// runtime converges without waiting for the next boot: in dev it nudges
// the in-process supervisor, everywhere it drops the converge-request
// trigger the privileged converger watches. A nil changed keeps the
// endpoints pure desired-state writes (tests).
//
// Every endpoint addresses the row uuid the page holds — never the
// plugin name. Names identify entities across installs; rows are what
// the switch lives on.
//
// lifecycleReattach, when non-nil, is the WS reattach func main wires
// to the engine's registration sessions. pluginEnableHandler falls back
// to it when the caller passed no explicit reattach closure — the
// combined /plugins/enable handler (pluginenable.go) constructs the
// lifecycle handler without one, and the DB flip plus this reattach is
// what makes the switch real there too.
var lifecycleReattach func(pluginID, reason string) bool

// lifecycleID decodes the {"id": ...} body shared by the three
// endpoints, reporting 400 when it is missing or malformed.
func lifecycleID(w http.ResponseWriter, req *http.Request) (string, bool) {
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.ID == "" {
		http.Error(w, `{"error":"id is required"}`, http.StatusBadRequest)
		return "", false
	}
	return body.ID, true
}

// pluginEnableHandler serves POST /plugins/enable {"id":"<uuid>"}:
// flips the row's switch on, then reattaches any live dark session so
// it re-registers and lands attached within a second instead of
// waiting for a restart. The reattach closure rides explicitly when
// given, else the main-wired lifecycleReattach fallback.
func pluginEnableHandler(gate *adminGate, store *pluginStore, changed func(string), reattach ...func(pluginID, reason string) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !gate.allowed(req) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		id, ok := lifecycleID(w, req)
		if !ok {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		name, found, err := store.SetEnabled(req.Context(), id, true)
		if err != nil {
			http.Error(w, `{"error":"switch failed"}`, http.StatusInternalServerError)
			return
		}
		if !found {
			auditAdmin(req.Context(), gate.pool, nil, adminAuditEvent{Action: "plugin.enable", ResourceType: "plugins", Message: "enable attempted, unknown plugin: " + id, Source: "admin", RequestIP: req.RemoteAddr})
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"enabled": false, "error": "unknown plugin"})
			return
		}
		re := lifecycleReattach
		if len(reattach) > 0 && reattach[0] != nil {
			re = reattach[0]
		}
		reattached := false
		if re != nil {
			if connID, ok := store.ConnectedPluginID(name); ok {
				reattached = re(connID, "enabled by operator via /plugins/enable")
			}
		}
		auditAdmin(req.Context(), gate.pool, nil, adminAuditEvent{Action: "plugin.enable", ResourceType: "plugins", Message: "enabled by operator: " + name, Source: "admin", RequestIP: req.RemoteAddr})
		if changed != nil {
			changed(name)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"enabled": true, "reattached": reattached})
	})
}

// pluginDisableHandler serves POST /plugins/disable {"id":"<uuid>"}:
// flips the row's switch off, then reattaches the live session when one
// is connected so it re-registers dark within a second. The DB flip is
// the enforcement — convergence stopping the unit is a courtesy, and no
// process bounce happens inline (under any always-restart supervisor a
// kill would be a pointless bounce).
func pluginDisableHandler(gate *adminGate, store *pluginStore, reattach func(pluginID, reason string) bool, changed func(string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !gate.allowed(req) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		id, ok := lifecycleID(w, req)
		if !ok {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		name, found, err := store.SetEnabled(req.Context(), id, false)
		if err != nil {
			http.Error(w, `{"error":"switch failed"}`, http.StatusInternalServerError)
			return
		}
		if !found {
			auditAdmin(req.Context(), gate.pool, nil, adminAuditEvent{Action: "plugin.disable", ResourceType: "plugins", Message: "disable attempted, unknown plugin: " + id, Source: "admin", RequestIP: req.RemoteAddr})
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"enabled": false, "error": "unknown plugin"})
			return
		}
		reattached := false
		if reattach != nil {
			if connID, ok := store.ConnectedPluginID(name); ok {
				reattached = reattach(connID, "disabled by operator via /plugins/disable")
			}
		}
		auditAdmin(req.Context(), gate.pool, nil, adminAuditEvent{Action: "plugin.disable", ResourceType: "plugins", Message: "disabled by operator: " + name, Source: "admin", RequestIP: req.RemoteAddr})
		if changed != nil {
			changed(name)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"enabled": false, "reattached": reattached})
	})
}

// pluginRestartHandler serves POST /plugins/restart {"id":"<uuid>"}: the
// bounce behind the plugins page Restart action. A disabled plugin is a
// 409 — restarting it would fight the operator's switch — and a
// disconnected one is a 404, the same benign race /plugins/kill reports.
// The restart itself is delivered by whoever supervises the process
// (systemd in prod, the dev supervisor in dev), never inline here.
func pluginRestartHandler(gate *adminGate, store *pluginStore, kill func(pluginID, reason string) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !gate.allowed(req) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		id, ok := lifecycleID(w, req)
		if !ok {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		status, says := restartPlugin(req.Context(), gate.pool, store, kill, id, req.RemoteAddr)
		w.WriteHeader(status)
		if says != "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"restarted": false, "error": says})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"restarted": true})
	})
}

// restartPlugin ends the connection of the plugin with this id, and its supervisor starts it
// again. It answers as HTTP does, with what is wrong in says, "" when it is restarting.
func restartPlugin(ctx context.Context, audit adminAuditDB, store *pluginStore, kill func(pluginID, reason string) bool, id, ip string) (status int, says string) {
	name, enabled, found, err := store.ResolvePlugin(ctx, id)
	if err != nil {
		return http.StatusInternalServerError, "switch read failed"
	}
	event := adminAuditEvent{Action: "plugin.restart", ResourceType: "plugins", Source: "admin", RequestIP: ip}
	switch connID, connected := store.ConnectedPluginID(name); {
	case !found:
		event.Message, status, says = "restart attempted, unknown plugin: "+id, http.StatusNotFound, "unknown plugin"
	case !enabled:
		event.Message, status, says = "restart refused, plugin disabled: "+name, http.StatusConflict, "plugin is disabled"
	case !connected || !kill(connID, "restarted by operator via /plugins/restart"):
		event.Message, status, says = "restart attempted, plugin not connected: "+name, http.StatusNotFound, "plugin not connected"
	default:
		event.Message, status = "restarted by operator: "+name, http.StatusOK
	}
	auditAdmin(ctx, audit, nil, event)
	return status, says
}
