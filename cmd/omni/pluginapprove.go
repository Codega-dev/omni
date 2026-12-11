package main

import (
	"encoding/json"
	"net/http"

	"example.com/omni/internal/engine"
)

// The trust-verdict endpoint is the GUI's approval switchboard for the
// merged plugin rows: approve and reject flip the row's verdict by id.
// It shares the lifecycle endpoints' adminGate — a system_admin user's
// key — and records its audit events inline (see
// adminAuditRoutes: the coverage test requires the auditAdmin call to
// live in the handler body).
//
// Verdicts move one way per call but both directions over time: pending
// → approved starts the trust (the supervisor picks the plugin up via
// changed, converge runs on its next start), approved → rejected revokes
// it (the live session is stopped now, like disable). rejected →
// approved rehabilitates; there is no rejected → pending, approving
// directly is the single step. Upgrades never reset the verdict —
// announcements and seeds never write the column.
//
// changed, when non-nil, fires after a successful flip so the runtime
// converges without waiting for the next boot: the dev supervisor is
// nudged and the privileged converger is asked to reconcile, in both
// directions (approval starts work, rejection stops it).
//
// kill severs a rejected session terminally (the next register frame is
// refused anyway). reattach, when given, moves approve and rebind live
// sessions without a process bounce: the plugin re-registers and lands
// on the right side. Callers that pass no reattach get the legacy
// behaviour (kill on rebind, no session control on approve).
func pluginApproveHandler(gate *adminGate, store *pluginStore, kill func(pluginID, reason string) bool, changed func(string), reattach ...func(pluginID, reason string) bool) http.Handler {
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
			ID       string `json:"id"`
			Approved *bool  `json:"approved"`
			// Rebind clears the identity the row is bound to and returns it
			// to pending, for a plugin whose identity legitimately changed.
			Rebind bool `json:"rebind"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.ID == "" || (body.Approved == nil && !body.Rebind) {
			http.Error(w, `{"error":"id and one of approved or rebind are required"}`, http.StatusBadRequest)
			return
		}
		var re func(pluginID, reason string) bool
		if len(reattach) > 0 {
			re = reattach[0]
		}
		if body.Rebind {
			w.Header().Set("Content-Type", "application/json")
			name, found, err := store.Rebind(req.Context(), body.ID)
			if err != nil {
				http.Error(w, `{"error":"rebind failed"}`, http.StatusInternalServerError)
				return
			}
			if !found {
				auditAdmin(req.Context(), gate.pool, nil, adminAuditEvent{Action: "plugin.verdict", ResourceType: "plugins", Message: "rebind attempted, unknown plugin: " + body.ID, Source: "admin", RequestIP: req.RemoteAddr})
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"rebound": false, "error": "unknown plugin"})
				return
			}
			// The live session belongs to the old identity; reattach it
			// so the plugin re-registers and binds (dark, pending)
			// afresh, without a process bounce.
			auditAdmin(req.Context(), gate.pool, nil, adminAuditEvent{Action: "plugin.verdict", ResourceType: "plugins", ResourceID: body.ID, Message: "identity rebound by operator: " + name + " -> pending", Source: "admin", RequestIP: req.RemoteAddr})
			if changed != nil {
				changed(name)
			}
			if re != nil {
				reattached := false
				if connID, ok := store.ConnectedPluginID(name); ok {
					reattached = re(connID, "identity rebound by operator via /plugins/approve")
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"rebound": true, "approved": false, "reattached": reattached})
				return
			}
			stopped := false
			if connID, ok := store.ConnectedPluginID(name); ok {
				stopped = kill(connID, "identity rebound by operator via /plugins/approve")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"rebound": true, "approved": false, "stopped": stopped})
			return
		}
		verdict := engine.ApprovalRejected
		if *body.Approved {
			verdict = engine.ApprovalApproved
		}
		w.Header().Set("Content-Type", "application/json")
		name, found, err := store.SetApproved(req.Context(), body.ID, verdict)
		if err != nil {
			http.Error(w, `{"error":"verdict failed"}`, http.StatusInternalServerError)
			return
		}
		if !found {
			auditAdmin(req.Context(), gate.pool, nil, adminAuditEvent{Action: "plugin.verdict", ResourceType: "plugins", Message: "verdict attempted, unknown plugin: " + body.ID, Source: "admin", RequestIP: req.RemoteAddr})
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"approved": false, "error": "unknown plugin"})
			return
		}
		if verdict == engine.ApprovalRejected {
			// Revocation severs now: the shutdown frame drops the
			// session, the socket close unregisters its handlers, and
			// the supervisor/provision converge to stopped from the
			// flipped row. A static unit with Restart=on-failure comes
			// back only to be refused at its register frame.
			stopped := false
			if connID, ok := store.ConnectedPluginID(name); ok {
				stopped = kill(connID, "rejected by operator via /plugins/approve")
			}
			auditAdmin(req.Context(), gate.pool, nil, adminAuditEvent{Action: "plugin.verdict", ResourceType: "plugins", ResourceID: body.ID, Message: "verdict by operator: " + name + " -> " + string(verdict), Source: "admin", RequestIP: req.RemoteAddr})
			if changed != nil {
				changed(name)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"approved": false, "stopped": stopped})
			return
		}
		// Approval moves a dark session live: reattach it so the plugin
		// re-registers attached within a second instead of waiting for
		// a restart.
		auditAdmin(req.Context(), gate.pool, nil, adminAuditEvent{Action: "plugin.verdict", ResourceType: "plugins", ResourceID: body.ID, Message: "verdict by operator: " + name + " -> " + string(verdict), Source: "admin", RequestIP: req.RemoteAddr})
		if changed != nil {
			changed(name)
		}
		reattached := false
		if re != nil {
			if connID, ok := store.ConnectedPluginID(name); ok {
				reattached = re(connID, "approved by operator via /plugins/approve")
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"approved": true, "reattached": reattached})
	})
}
