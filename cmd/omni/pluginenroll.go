package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"example.com/omni/internal/auth"
)

// Remote plugin enrolment: a human stops handling keys. An operator
// mints a short-lived one-time token for a plugin name (admin-gated,
// audited); the remote plugin redeems it once over HTTPS for a
// server-issued API key that expires in 90 days and is renewed down
// the registration socket it already holds open (see RotatePlugin and
// the SDK's credentials frame). Bootstrap identities (in-memory keys,
// no apikeys row) are never rotated.
//
// The enrol route is unauthenticated — a remote plugin reaches the
// HTTPS listener with nothing but the token — and is covered by the
// existing auth IP rate limiter at mount time (like the email
// sign-in routes). A used, expired, or unknown token is a 403 with
// one audit event. The identity stays pending until approved, so the
// key can do nothing until then (the rank gate in middleware.go,
// unchanged).

// pluginEnrollTokenHandler serves POST /plugins/enroll-token
// {"name":"<x>"} — the operator path to minting a one-time enrolment
// token. Admin-gated (same adminGate as /plugins/kill) and audited.
// The row is upserted pending with no package/unit when absent, so a
// token can precede the plugin's first registration.
func pluginEnrollTokenHandler(gate *adminGate, store *pluginStore) http.Handler {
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
			Name string `json:"name"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&body); err != nil || strings.TrimSpace(body.Name) == "" {
			http.Error(w, `{"error":"name is required"}`, http.StatusBadRequest)
			return
		}
		name := strings.TrimSpace(body.Name)
		token, err := store.IssueEnrollToken(req.Context(), name)
		if err != nil {
			http.Error(w, `{"error":"issue failed"}`, http.StatusInternalServerError)
			return
		}
		auditAdmin(req.Context(), store.audit, nil, adminAuditEvent{Action: "plugin.enroll_token", ResourceType: "plugins", Message: "enroll token issued: " + name, Source: "admin", RequestIP: req.RemoteAddr})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"token": token})
	})
}

// pluginEnrollHandler serves POST /plugin/enroll {"name","token"} —
// the remote plugin's unauthenticated redemption path, mounted on the
// default mux so both the plain and the HTTPS listeners serve it. It
// consumes the token (single use, 24h expiry), ensures the service
// account under the existing <name>@localhost email convention so a
// plugin moving between hosts keeps its identity, binds identity on
// the row if unbound, and issues a random key with expires_at = now()
// + 90 days and name "enrolled".
func pluginEnrollHandler(store *pluginStore) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Name  string `json:"name"`
			Token string `json:"token"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&body); err != nil ||
			strings.TrimSpace(body.Name) == "" || strings.TrimSpace(body.Token) == "" {
			http.Error(w, `{"error":"name and token are required"}`, http.StatusBadRequest)
			return
		}
		name := strings.TrimSpace(body.Name)
		deny := func(reason string) {
			auditAdmin(req.Context(), store.audit, nil, adminAuditEvent{Action: "plugin.enroll", ResourceType: "plugins", Result: "denied", Message: "enroll refused for " + name + ": " + reason, Source: "auth", RequestIP: req.RemoteAddr})
			http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		}
		// A plugin enrols under its account name, "<plugin>-plugin", while an
		// operator mints the token for the plugin as the plugins page names
		// it. Both mean the same row.
		row := name
		ok, err := store.ConsumeEnrollToken(req.Context(), row, body.Token)
		if short := strings.TrimSuffix(name, "-plugin"); err == nil && !ok && short != name && short != "" {
			row = short
			ok, err = store.ConsumeEnrollToken(req.Context(), row, body.Token)
		}
		if err != nil {
			http.Error(w, `{"error":"enroll failed"}`, http.StatusInternalServerError)
			return
		}
		if !ok {
			deny("unknown, used, or expired token")
			return
		}
		userID, err := ensureBootstrapPluginUser(req.Context(), store.pool, name)
		if err != nil {
			http.Error(w, `{"error":"enroll failed"}`, http.StatusInternalServerError)
			return
		}
		// The first identity binds the row; later enrolments never
		// move it (ConsumeEnrollToken already proved the token, and a
		// bound row keeps the identity the operator approved).
		if _, err := store.pool.Exec(req.Context(),
			`UPDATE plugins SET identity = $2 WHERE name = $1 AND (identity IS NULL OR identity = '')`,
			row, userID); err != nil {
			http.Error(w, `{"error":"enroll failed"}`, http.StatusInternalServerError)
			return
		}
		raw, hash, err := auth.GenerateAPIKey()
		if err != nil {
			http.Error(w, `{"error":"enroll failed"}`, http.StatusInternalServerError)
			return
		}
		var expires time.Time
		if err := store.pool.QueryRow(req.Context(),
			`INSERT INTO apikeys (user_id, key_hash, name, expires_at)
			      VALUES ($1::uuid, $2, 'enrolled', now() + interval '90 days')
			 RETURNING expires_at`, userID, hash).Scan(&expires); err != nil {
			http.Error(w, `{"error":"enroll failed"}`, http.StatusInternalServerError)
			return
		}
		if expires.IsZero() {
			expires = time.Now().Add(90 * 24 * time.Hour)
		}
		auditAdmin(req.Context(), store.audit, nil, adminAuditEvent{Action: "plugin.enroll", ResourceType: "apikeys", Message: "plugin enrolled: " + name, Source: "auth", RequestIP: req.RemoteAddr, ActorID: userID, ActorKind: "plugin", ActorName: name})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"api_key":    raw,
			"expires_at": expires.UTC().Format(time.RFC3339),
		})
	})
}

// pluginRotateHandler serves POST /plugins/rotate {"id":"<row uuid>"}
// — the operator path to renewing a remote plugin's key outside the
// automatic socket rotation. Admin-gated and audited. It inserts the
// fresh enrolled key (90-day expiry), moves the old keys' expiry to
// ten minutes out, and pushes the replacement down the plugin's live
// registration session when it is connected (the SDK swaps it in and
// persists it). A bootstrap identity — an in-memory key with no
// apikeys row — has nothing to rotate and answers 409.
//
// rotate delivers the new key to the live session; it is
// WebSocketHandler.RotatePlugin in production, a stub in tests.
func pluginRotateHandler(gate *adminGate, store *pluginStore, rotate func(pluginID, key string, expires time.Time) bool) http.Handler {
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
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || strings.TrimSpace(body.ID) == "" {
			http.Error(w, `{"error":"id is required"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		name, _, found, err := store.ResolvePlugin(req.Context(), body.ID)
		if err != nil {
			http.Error(w, `{"error":"lookup failed"}`, http.StatusInternalServerError)
			return
		}
		if !found {
			auditAdmin(req.Context(), store.audit, nil, adminAuditEvent{Action: "plugin.rotate", ResourceType: "apikeys", Result: "denied", Message: "rotate attempted, unknown plugin: " + body.ID, Source: "admin", RequestIP: req.RemoteAddr})
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"rotated": false, "error": "unknown plugin"})
			return
		}
		identity, found, err := store.IdentityForID(req.Context(), body.ID)
		if err != nil {
			http.Error(w, `{"error":"lookup failed"}`, http.StatusInternalServerError)
			return
		}
		if !found || identity == "" {
			auditAdmin(req.Context(), store.audit, nil, adminAuditEvent{Action: "plugin.rotate", ResourceType: "apikeys", Result: "denied", Message: "rotate refused, no stored key: " + name, Source: "admin", RequestIP: req.RemoteAddr})
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"rotated": false, "error": "no stored key to rotate"})
			return
		}
		raw, expires, err := store.RotateKey(req.Context(), identity)
		if err != nil {
			if errors.Is(err, errPluginNoStoredKey) {
				auditAdmin(req.Context(), store.audit, nil, adminAuditEvent{Action: "plugin.rotate", ResourceType: "apikeys", Result: "denied", Message: "rotate refused, bootstrap identity: " + name, Source: "admin", RequestIP: req.RemoteAddr})
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"rotated": false, "error": "no stored key to rotate"})
				return
			}
			http.Error(w, `{"error":"rotate failed"}`, http.StatusInternalServerError)
			return
		}
		delivered := false
		if connID, ok := store.ConnectedPluginID(name); ok && rotate != nil {
			delivered = rotate(connID, raw, expires)
		}
		auditAdmin(req.Context(), store.audit, nil, adminAuditEvent{Action: "plugin.rotate", ResourceType: "apikeys", Message: "key rotated: " + name, Source: "admin", RequestIP: req.RemoteAddr})
		_ = json.NewEncoder(w).Encode(map[string]any{"rotated": true, "delivered": delivered})
	})
}

// IdentityForID reads one row's bound service-account identity for the
// rotate endpoint. found is false for unknown (or malformed) ids; an
// unbound row reads found with an empty identity, which the caller
// refuses like a bootstrap identity (nothing stored to rotate).
func (s *pluginStore) IdentityForID(ctx context.Context, id string) (identity string, found bool, err error) {
	bctx, cancel := context.WithTimeout(ctx, registrationDBTimeout)
	defer cancel()
	var ident *string
	if err := s.pool.QueryRow(bctx,
		`SELECT identity FROM plugins WHERE id = $1::uuid`, id).Scan(&ident); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		s.log.Error("plugin registrations: identity lookup", "err", err)
		return "", false, err
	}
	if ident == nil || *ident == "" {
		return "", true, nil
	}
	return *ident, true, nil
}
