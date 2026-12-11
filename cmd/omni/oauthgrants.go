package main

import (
	"net/http"
	"time"

	"example.com/omni/internal/auth"
)

// grantsHandler serves the person's own OAuth grants: GET /oauth/grants and
// DELETE /oauth/grants/{id}. Both sit behind the bearer middleware and act
// only on the caller's own rows, so they need no grant — like the API-key
// self-service in revocation.go, and the tables stay root-only for writes.
type grantsHandler struct{ *oauthServer }

// ownGrant is one of the caller's grants as the list shows it. Tokens and
// their hashes are never shown.
type ownGrant struct {
	ID          string    `json:"id"`
	Client      string    `json:"client"`
	CreatedAt   time.Time `json:"created_at"`
	LastRefresh time.Time `json:"last_refresh"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// caller is the authenticated person behind r; plugins
// have no grants of their own.
func (grantsHandler) caller(r *http.Request) (auth.User, bool) {
	u, ok := auth.UserFromContext(r.Context())
	return u, ok && u.ID != "" && u.Kind == "human"
}

func (h grantsHandler) list(w http.ResponseWriter, r *http.Request) {
	u, ok := h.caller(r)
	if !ok {
		http.Error(w, "self-service is for signed-in people", http.StatusForbidden)
		return
	}
	gs, err := h.store.userGrants(r.Context(), u.ID)
	if err != nil {
		h.serverError(w, "list grants", err)
		return
	}
	out := make([]ownGrant, 0, len(gs))
	for _, g := range gs {
		// The expiry is 90 days after the last refresh (or redeem).
		out = append(out, ownGrant{ID: g.ID, Client: g.ClientName, CreatedAt: g.CreatedAt, LastRefresh: g.ExpiresAt.Add(-oauthRefreshTTL), ExpiresAt: g.ExpiresAt})
	}
	writeOAuthJSON(w, http.StatusOK, map[string]any{"grants": out})
}

func (h grantsHandler) revoke(w http.ResponseWriter, r *http.Request) {
	u, ok := h.caller(r)
	if !ok {
		http.Error(w, "self-service is for signed-in people", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	found, err := h.store.revokeUserGrant(r.Context(), u.ID, id)
	if err != nil {
		h.serverError(w, "revoke grant", err)
		return
	}
	if !found {
		// Someone else's grant and no grant at all look the same.
		http.NotFound(w, r)
		return
	}
	auditAdmin(r.Context(), h.auditDB, h.log, adminAuditEvent{Action: "oauth.revoke", ResourceType: "oauthgrants", ResourceID: id, Message: "revoked by its owner", Source: "auth", RequestIP: r.RemoteAddr, ActorID: u.ID, ActorKind: u.Kind})
	w.WriteHeader(http.StatusNoContent)
}
