package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/pluginproto"
)

// maxSCIMBody caps a SCIM request body at 1 MiB; anything larger is
// refused with 413 before it reaches the plugin.
const maxSCIMBody = 1 << 20

// scimDispatcher is the slice of *engine.PluginRouter the SCIM route
// needs. The concrete router satisfies it; tests stub it.
type scimDispatcher interface {
	Dispatch(ctx context.Context, handler string, identity pluginproto.Identity, quota, groupQuota pluginproto.Quota, body json.RawMessage) (json.RawMessage, error)
}

// scimHandler serves /scim/v2/ by dispatching every request to the auth
// plugin's auth.scim.request handler. The server authenticates (a scim:
// service account, minted by `omni scim-token`), rate-limits, caps the
// body, and translates the envelope — all SCIM semantics live in the
// plugin. Bodies the IdP sends never reach another handler: auth.*
// stays in the plugin shim's ServerOnlyPrefixes, so /plugin/ never
// serves it.
type scimHandler struct {
	pool     adminAuditDB
	dispatch scimDispatcher
}

// scimRequest is the envelope dispatched to auth.scim.request. Path is
// relative to /scim/v2 (leading slash, no query); query is the raw query
// string; body is the raw request JSON (null when the request had none).
type scimRequest struct {
	Connection  string          `json:"connection"`
	Method      string          `json:"method"`
	Path        string          `json:"path"`
	Query       string          `json:"query"`
	ContentType string          `json:"content_type"`
	IfMatch     string          `json:"if_match"`
	Body        json.RawMessage `json:"body"`
}

// scimResponse is what auth.scim.request answers: the HTTP status to
// write, an optional ETag, and the raw SCIM+JSON body.
type scimResponse struct {
	Status int             `json:"status"`
	ETag   string          `json:"etag"`
	Body   json.RawMessage `json:"body"`
}

func (h *scimHandler) serve(w http.ResponseWriter, r *http.Request) {
	conn, ok := h.scimConnection(r.Context())
	if !ok {
		writeSCIMError(w, http.StatusForbidden, "principal is not a scim connection service account")
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, maxSCIMBody+1))
	if err != nil {
		writeSCIMError(w, http.StatusInternalServerError, "failed to read request body")
		return
	}
	if len(rawBody) > maxSCIMBody {
		writeSCIMError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1 MiB")
		return
	}
	var body json.RawMessage
	if len(bytes.TrimSpace(rawBody)) > 0 {
		if !json.Valid(rawBody) {
			writeSCIMError(w, http.StatusBadRequest, "request body is not valid JSON")
			return
		}
		body = json.RawMessage(rawBody)
	}

	rel := strings.TrimPrefix(r.URL.EscapedPath(), "/scim/v2")
	if rel == "" {
		rel = "/"
	}
	env, err := json.Marshal(scimRequest{
		Connection:  conn,
		Method:      r.Method,
		Path:        rel,
		Query:       r.URL.RawQuery,
		ContentType: r.Header.Get("Content-Type"),
		IfMatch:     r.Header.Get("If-Match"),
		Body:        body,
	})
	if err != nil {
		writeSCIMError(w, http.StatusInternalServerError, "failed to encode scim request")
		return
	}

	dctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	raw, err := h.dispatch.Dispatch(dctx, "auth.scim.request", pluginproto.ServerIdentity(), pluginproto.UnlimitedQuota(), pluginproto.UnlimitedQuota(), env)
	switch {
	case errors.Is(err, engine.ErrNoHandler):
		writeSCIMError(w, http.StatusServiceUnavailable, "auth plugin is not connected")
		return
	case err != nil:
		writeSCIMError(w, http.StatusInternalServerError, fmt.Sprintf("scim dispatch failed: %v", err))
		return
	}

	var out scimResponse
	if err := json.Unmarshal(raw, &out); err != nil || out.Status == 0 {
		writeSCIMError(w, http.StatusInternalServerError, "scim handler answered a malformed response")
		return
	}
	w.Header().Set("Content-Type", "application/scim+json")
	if out.ETag != "" {
		w.Header().Set("ETag", out.ETag)
	}
	w.WriteHeader(out.Status)
	if len(out.Body) > 0 {
		_, _ = w.Write(out.Body)
	}
}

// scimConnection resolves the request's principal to its SCIM connection
// name. Only a kind-plugin service account whose email is
// scim:<name>@localhost qualifies — human keys and other plugin accounts
// are refused.
func (h *scimHandler) scimConnection(ctx context.Context) (string, bool) {
	u, ok := auth.UserFromContext(ctx)
	if !ok || u.ID == "" {
		return "", false
	}
	var email, kind string
	if err := h.pool.QueryRow(ctx,
		`SELECT email, kind FROM users WHERE id = $1::uuid`, u.ID).Scan(&email, &kind); err != nil {
		return "", false
	}
	return scimConnectionFromEmail(email, kind)
}

// scimConnectionFromEmail parses a service-account email back into its
// connection name. Pure for tests.
func scimConnectionFromEmail(email, kind string) (string, bool) {
	if kind != "plugin" {
		return "", false
	}
	rest, ok := strings.CutPrefix(email, "scim:")
	if !ok {
		return "", false
	}
	name, ok := strings.CutSuffix(rest, "@localhost")
	if !ok {
		return "", false
	}
	if !scimConnectionName.MatchString(name) {
		return "", false
	}
	return name, true
}

// writeSCIMError answers a RFC 7644 §3.12.1 Error resource. Status rides
// as a string, per the schema.
func writeSCIMError(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/scim+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:Error"},
		"status":  fmt.Sprintf("%d", status),
		"detail":  detail,
	})
}
