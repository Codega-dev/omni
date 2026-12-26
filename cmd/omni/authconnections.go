package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"example.com/omni/internal/engine"
	"example.com/omni/internal/pluginproto"
)

// authConnection is one login-page connection: the JSON shape of GET
// /auth/connections. The list is the union of the auth plugin's enabled
// connections (auth.describe) and the legacy env providers, with a plugin
// connection winning on name collision; with no plugin connected, or when
// the plugin answers nothing usable, the server lists the legacy env
// providers alone.
type authConnection struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	DisplayName string `json:"display_name"`
	Login       string `json:"login"`
}

// connectionsHandler answers GET /auth/connections: the login page's
// connection list. Unauthenticated (it is the login path) and shared with
// the email routes' per-client rate limit. Enabled plugin connections win
// on name collision; legacy env providers fill the names the plugin does
// not list. With no plugin connected, or when the plugin answers nothing
// usable, it lists the legacy env providers alone.
func (h *oidcHandler) connectionsHandler(w http.ResponseWriter, r *http.Request) {
	conns := h.listConnections(r.Context())
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"connections": conns})
}

// listConnections returns the union of the enabled plugin connections and
// the legacy env providers. A plugin connection wins on name collision
// (case-insensitive): the legacy env provider keeps serving until the
// plugin lists that name, matching login/callback's per-name fallback. It
// dispatches auth.describe on every call — deliberately uncached beyond the
// request (at most a few seconds old by construction): the plugin can be
// approved or restart at any time, and a stale list would offer dead
// buttons. Any describe fault falls back to the legacy table wholesale,
// so a half-read plugin answer never hides a working env provider.
func (h *oidcHandler) listConnections(ctx context.Context) []authConnection {
	if h.dispatch == nil {
		return h.legacyConnections()
	}
	conns, err := h.pluginConnections(ctx)
	if err != nil {
		return h.legacyConnections()
	}
	seen := make(map[string]bool, len(conns))
	for _, c := range conns {
		seen[strings.ToLower(c.Name)] = true
	}
	var extras []authConnection
	for _, l := range h.legacyConnections() {
		if name := strings.ToLower(l.Name); !seen[name] {
			seen[name] = true
			extras = append(extras, l)
		}
	}
	// Legacy extras ride the map iteration above, so sort them for a
	// deterministic list; plugin order (describe order) is preserved.
	sort.Slice(extras, func(i, j int) bool { return extras[i].Name < extras[j].Name })
	return append(conns, extras...)
}

// pluginConnectionNames reports the enabled plugin connection names, or an
// error when the plugin is absent or describes nothing usable — the caller
// then falls back to the legacy table.
func (h *oidcHandler) pluginConnectionNames(ctx context.Context) (map[string]bool, error) {
	conns, err := h.pluginConnections(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(conns))
	for _, c := range conns {
		out[c.Name] = true
	}
	return out, nil
}

// pluginConnections dispatches auth.describe and filters to enabled
// connections. An absent plugin (ErrNoHandler), an UNSUPPORTED answer, or
// any fault returns an error so the caller falls back to the legacy list
// rather than offering a half-read one.
func (h *oidcHandler) pluginConnections(ctx context.Context) ([]authConnection, error) {
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := h.dispatch.Dispatch(dctx, "auth.describe", pluginproto.ServerIdentity(), pluginproto.UnlimitedQuota(), pluginproto.UnlimitedQuota(), json.RawMessage(`{}`))
	if err != nil {
		return nil, err
	}
	var out struct {
		Connections []struct {
			Name        string `json:"name"`
			Type        string `json:"type"`
			Enabled     bool   `json:"enabled"`
			DisplayName string `json:"display_name"`
			Login       string `json:"login"`
		} `json:"connections"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	var conns []authConnection
	for _, c := range out.Connections {
		name := strings.ToLower(strings.TrimSpace(c.Name))
		if name == "" || !c.Enabled {
			continue
		}
		display := strings.TrimSpace(c.DisplayName)
		if display == "" {
			display = name
		}
		conns = append(conns, authConnection{
			Name:        name,
			Type:        strings.TrimSpace(c.Type),
			DisplayName: display,
			Login:       strings.TrimSpace(c.Login),
		})
	}
	if conns == nil {
		conns = []authConnection{}
	}
	return conns, nil
}

// legacyConnections lists the env-configured providers for the names the
// plugin does not serve yet. Deprecated: move each connection into the
// auth plugin (see the cutover runbook).
func (h *oidcHandler) legacyConnections() []authConnection {
	conns := []authConnection{}
	for name := range h.providers {
		conns = append(conns, authConnection{
			Name:        name,
			Type:        "oidc",
			DisplayName: legacyDisplayName(name),
			Login:       "oidc",
		})
	}
	return conns
}

// legacyDisplayName is the login-button label for an env provider.
func legacyDisplayName(name string) string {
	if strings.EqualFold(name, "google") {
		return "Google"
	}
	if name == "" {
		return name
	}
	return strings.ToUpper(name[:1]) + name[1:]
}

// callbackRedirectURL is the server-owned callback URL handed to the
// plugin's auth.oidc.begin per flow (the server owns OAUTH_REDIRECT_BASE).
func (h *oidcHandler) callbackRedirectURL(name string) string {
	return strings.TrimRight(h.redirectBase, "/") + "/auth/" + name + "/callback"
}

// beginPluginFlow dispatches auth.oidc.begin and returns the provider's
// consent URL. An absent plugin (ErrNoHandler) or UNSUPPORTED answer is
// returned as-is so the caller can fall back to the legacy table. fresh asks
// the plugin to make the provider authenticate the person again; a plugin
// that predates the field ignores it, so the caller checks the URL.
func (h *oidcHandler) beginPluginFlow(ctx context.Context, connection, state, verifier, redirectURL string, fresh bool) (string, error) {
	req := map[string]any{
		"connection":   connection,
		"state":        state,
		"verifier":     verifier,
		"redirect_url": redirectURL,
	}
	if fresh {
		req["fresh"] = true
	}
	body, _ := json.Marshal(req)
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	raw, err := h.dispatch.Dispatch(dctx, "auth.oidc.begin", pluginproto.ServerIdentity(), pluginproto.UnlimitedQuota(), pluginproto.UnlimitedQuota(), body)
	if err != nil {
		return "", err
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || strings.TrimSpace(out.URL) == "" {
		return "", errors.New("oidc: auth.oidc.begin answered without a url")
	}
	return out.URL, nil
}

// pluginIdentity is the verified identity auth.oidc.complete answers with
// — never a user; resolution (auth.resolve) and minting stay server-side.
type pluginIdentity struct {
	Provider    string `json:"provider"`
	Subject     string `json:"subject"`
	Email       string `json:"email"`
	Verified    bool   `json:"verified"`
	LinkByEmail bool   `json:"link_by_email"`
	// The ID token's name claims, "" for one it lacks or a plugin that predates
	// them. Only a sign-in reads them (fillEmptyName).
	Name       string `json:"name"`
	GivenName  string `json:"given_name"`
	FamilyName string `json:"family_name"`
	// AuthTime is the ID token's auth_time (Unix seconds); 0 when the
	// provider omitted it or the plugin predates the field. Sign-in ignores
	// it; only a signing flow reads it.
	AuthTime int64 `json:"auth_time"`
}

// completePluginFlow dispatches auth.oidc.complete. A verification failure
// arrives as an error, never a partial identity. ErrNoHandler/UNSUPPORTED
// pass through so the caller can fall back.
func (h *oidcHandler) completePluginFlow(ctx context.Context, connection, code, verifier, redirectURL string) (pluginIdentity, error) {
	body, _ := json.Marshal(map[string]any{
		"connection":   connection,
		"code":         code,
		"verifier":     verifier,
		"redirect_url": redirectURL,
	})
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	raw, err := h.dispatch.Dispatch(dctx, "auth.oidc.complete", pluginproto.ServerIdentity(), pluginproto.UnlimitedQuota(), pluginproto.UnlimitedQuota(), body)
	if err != nil {
		return pluginIdentity{}, err
	}
	var out pluginIdentity
	if err := json.Unmarshal(raw, &out); err != nil || strings.TrimSpace(out.Subject) == "" {
		return pluginIdentity{}, errors.New("oidc: auth.oidc.complete answered without an identity")
	}
	return out, nil
}

// isPluginAbsent reports whether err means "no plugin serves this" —
// either no handler is registered or the plugin declines the subject —
// so the caller falls back to the legacy table instead of failing.
func isPluginAbsent(err error) bool {
	return errors.Is(err, engine.ErrNoHandler) || pluginErrorCode(err) == pluginproto.CodeUnsupported
}
