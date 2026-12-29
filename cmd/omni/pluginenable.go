package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
	"example.com/omni/internal/pluginproto"
)

// The module-enable endpoint instantiates a plugin's role templates for
// one group: POST /plugins/enable {"id": "<plugin>", "group_id": "<group>"}.
// It shares the route with the lifecycle switch (pluginlifecycle.go),
// which takes {"id": "<row uuid>"} with no group_id — the combined
// handler below dispatches on the body's shape, so the GUI keeps one
// path. The two gates differ on purpose: the lifecycle switch is an
// operator decision behind the admin gate, while enabling a module for a
// group is an ordinary write — the caller needs a grant that reaches the
// group (GroupRoles anchors at its group), so an Acme admin can enable
// accounting for Acme and cannot for Globex.
//
// Instantiation is a sync, never a merge: every template becomes a
// GroupRoles row in that group (name as given, template set to
// "<plugin>/<name>") with its RolePermissions; re-enabling syncs the rows
// to the current template (adds and removes rules; never touches
// memberships). Templates are never instantiated at root. `invoke
// handler.*` in a template expands to the plugin's announced handlers at
// instantiation and on re-sync. Membership in those roles is then
// ordinary Memberships rows, written by whoever has a grant in that group.

// expandTemplateGrants resolves one instantiation's grant set: literal
// grants pass through, while `invoke handler:<prefix>.*` expands to the
// plugin's announced handlers under that prefix (`handler:*` = every
// announced handler). Announced names are bare ("accounting.list"); the
// template names handler resources ("handler:accounting.list").
//
// **Ensures:** no wildcard reaches the plugin's configuration
// ("<name>.config.describe" and "<name>.config.set", plugin/configschema.go) or its log
// ("<name>.logs.read", plugin/logs.go): they are the plugin's as a whole, for every group it serves, so a role held in one group
// has it only from a template that names the handler.
func expandTemplateGrants(tmpl pluginproto.RoleTemplate, handlers []string) []pluginproto.Grant {
	var out []pluginproto.Grant
	for _, g := range tmpl.Grants {
		res, act := strings.ToLower(g.Resource), strings.ToLower(g.Action)
		prefix, ok := handlerWildcardPrefix(res, act)
		if !ok {
			out = append(out, pluginproto.Grant{Resource: res, Action: act})
			continue
		}
		for _, h := range handlers {
			if isOperatorHandler(h) {
				continue
			}
			if strings.HasPrefix("handler:"+strings.ToLower(h), prefix) {
				out = append(out, pluginproto.Grant{Resource: "handler:" + strings.ToLower(h), Action: "invoke"})
			}
		}
	}
	return out
}

// isOperatorHandler reports whether handler is one of those the SDK serves for whoever
// runs the plugin: its configuration and its log.
func isOperatorHandler(handler string) bool {
	_, op, _ := strings.Cut(strings.ToLower(handler), ".")
	return op == "config.describe" || op == "config.set" || op == "logs.read"
}

// handlerWildcardPrefix resolves `invoke handler:<scope>.*` (or the bare
// `invoke handler:*` = every announced handler) to the handler-resource
// prefix it expands to. ok is false for literal grants.
func handlerWildcardPrefix(res, act string) (prefix string, ok bool) {
	if act != "invoke" || !strings.HasPrefix(res, "handler:") {
		return "", false
	}
	rest := res[len("handler:"):]
	switch {
	case rest == "*":
		return "handler:", true
	case strings.HasSuffix(rest, ".*"):
		return "handler:" + rest[:len(rest)-1], true
	default:
		return "", false
	}
}

// instantiateRoles instantiates (or re-syncs) every role template the
// plugin announced into the group. It returns the number of roles
// ensured and grants written. Rules sync by delete-and-rewrite within
// each template role — memberships live in Memberships and are never
// touched. The permission cache is invalidated when grants change.
func (s *pluginStore) instantiateRoles(ctx context.Context, pluginRef, groupID string) (roles, grants int, err error) {
	var name, handlersRaw, rolesRaw string
	if _, perr := uuid.Parse(pluginRef); perr == nil {
		err = s.pool.QueryRow(ctx,
			`SELECT name, COALESCE(handlers::text, '[]'), COALESCE(declared_roles::text, '[]') FROM plugins WHERE id = $1::uuid`,
			pluginRef).Scan(&name, &handlersRaw, &rolesRaw)
	} else {
		err = s.pool.QueryRow(ctx,
			`SELECT name, COALESCE(handlers::text, '[]'), COALESCE(declared_roles::text, '[]') FROM plugins WHERE name = $1`,
			pluginRef).Scan(&name, &handlersRaw, &rolesRaw)
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, 0, errPluginUnknown
		}
		return 0, 0, err
	}
	var handlers []string
	_ = json.Unmarshal([]byte(handlersRaw), &handlers)
	var tmpls []pluginproto.RoleTemplate
	if err := json.Unmarshal([]byte(rolesRaw), &tmpls); err != nil || len(tmpls) == 0 {
		return 0, 0, errNoTemplates
	}
	var groupExists string
	if err := s.pool.QueryRow(ctx,
		`SELECT id::text FROM groups WHERE id = $1::uuid`, groupID).Scan(&groupExists); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, 0, errGroupUnknown
		}
		return 0, 0, err
	}
	for _, t := range tmpls {
		templateTag := name + "/" + strings.ToLower(t.Name)
		var roleID string
		if err := s.pool.QueryRow(ctx,
			`SELECT id::text FROM grouproles WHERE group_id = $1::uuid AND name = $2`,
			groupID, strings.ToLower(t.Name)).Scan(&roleID); err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				return roles, grants, err
			}
			if err := s.pool.QueryRow(ctx,
				`INSERT INTO grouproles (group_id, name, template) VALUES ($1::uuid, $2, $3) RETURNING id::text`,
				groupID, strings.ToLower(t.Name), templateTag).Scan(&roleID); err != nil {
				return roles, grants, err
			}
		} else if _, err := s.pool.Exec(ctx,
			`UPDATE grouproles SET template = $2 WHERE id = $1::uuid`, roleID, templateTag); err != nil {
			return roles, grants, err
		}
		roles++
		if _, err := s.pool.Exec(ctx,
			`DELETE FROM rolepermissions WHERE group_role_id = $1::uuid`, roleID); err != nil {
			return roles, grants, err
		}
		for _, g := range expandTemplateGrants(t, handlers) {
			if g.Resource == "" || g.Action == "" {
				continue
			}
			if _, err := s.pool.Exec(ctx,
				`INSERT INTO rolepermissions (group_role_id, resource, action, effect) VALUES ($1::uuid, $2, $3, 'allow')`,
				roleID, g.Resource, g.Action); err != nil {
				return roles, grants, err
			}
			grants++
		}
	}
	if s.invalidate != nil {
		s.invalidate()
	}
	return roles, grants, nil
}

var (
	errPluginUnknown = errors.New("unknown plugin")
	errGroupUnknown  = errors.New("unknown group")
	errNoTemplates   = errors.New("plugin ships no role templates")
)

// moduleGate checks the ordinary write scope for module enable: the
// caller needs grouproles/write reaching the group. Main wires it to the
// permission engine; tests stub it.
type moduleGate struct {
	authorize func(ctx context.Context, userID, resource, action, targetPath string) (bool, error)
	groupPath func(ctx context.Context, groupID string) (string, error)
}

// moduleWriteGate builds the module gate both the module-enable and the
// access-approval endpoints share: the ordinary write scope (a grant
// reaching the group) over the caller's closures.
func moduleWriteGate(
	authorize func(ctx context.Context, userID, resource, action, targetPath string) (bool, error),
	groupPath func(ctx context.Context, groupID string) (string, error),
) *moduleGate {
	return &moduleGate{authorize: authorize, groupPath: groupPath}
}

// writeScopeGate wires the module gate to the permission engine and the
// groups table: grouproles/write reaching the request's group path.
func writeScopeGate(pool *pgxpool.Pool, eng *permissions.Engine) *moduleGate {
	return moduleWriteGate(
		func(ctx context.Context, userID, resource, action, targetPath string) (bool, error) {
			return eng.Authorize(ctx, permissions.Request{
				UserID:       userID,
				ResourceType: resource,
				Action:       action,
				TargetPath:   targetPath,
			})
		},
		func(ctx context.Context, groupID string) (string, error) {
			var path string
			if err := pool.QueryRow(ctx,
				`SELECT path::text FROM groups WHERE id = $1::uuid`, groupID).Scan(&path); err != nil {
				return "", err
			}
			return path, nil
		},
	)
}

func (g *moduleGate) allowed(ctx context.Context, userID, groupID string) (bool, string, error) {
	path, err := g.groupPath(ctx, groupID)
	if err != nil {
		return false, "", err
	}
	ok, err := g.authorize(ctx, userID, "grouproles", "write", path)
	if err != nil {
		return false, "", err
	}
	return ok, path, nil
}

// pluginEnableOrModuleHandler serves POST /plugins/enable for both
// shapes: {"id", "group_id"} instantiates the plugin's role templates
// for the group behind the module gate (an ordinary write-scope check),
// while {"id"} alone is the lifecycle switch and delegates to
// pluginEnableHandler behind the admin gate.
func pluginEnableOrModuleHandler(gate *adminGate, store *pluginStore, changed func(string), mod *moduleGate) http.Handler {
	lifecycle := pluginEnableHandler(gate, store, changed)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			http.Error(w, `{"error":"unreadable body"}`, http.StatusBadRequest)
			return
		}
		req.Body = io.NopCloser(bytes.NewReader(raw))
		var shape struct {
			ID      string `json:"id"`
			GroupID string `json:"group_id"`
		}
		if jerr := json.Unmarshal(raw, &shape); jerr != nil || shape.GroupID == "" {
			req.Body = io.NopCloser(bytes.NewReader(raw))
			lifecycle.ServeHTTP(w, req)
			return
		}
		u, ok := auth.UserFromContext(req.Context())
		if !ok || u.ID == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		// Every caller goes through the module gate: a root system_admin
		// enables a module for a descendant group through the grant model,
		// like anyone else — there is no bypass.
		allowed, _, gerr := mod.allowed(req.Context(), u.ID, shape.GroupID)
		if gerr != nil {
			http.Error(w, `{"error":"group lookup failed"}`, http.StatusNotFound)
			return
		}
		if !allowed {
			http.Error(w, `{"error":"no grant reaching the group"}`, http.StatusForbidden)
			return
		}
		roles, grants, ierr := store.instantiateRoles(req.Context(), shape.ID, shape.GroupID)
		if ierr != nil {
			switch {
			case errors.Is(ierr, errPluginUnknown), errors.Is(ierr, errGroupUnknown):
				auditAdmin(req.Context(), gate.pool, nil, adminAuditEvent{Action: "plugin.module.enable", ResourceType: "plugins", Message: "module enable attempted, unknown plugin or group", Source: "admin", RequestIP: req.RemoteAddr})
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"enabled": false, "error": ierr.Error()})
			case errors.Is(ierr, errNoTemplates):
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"enabled": false, "error": ierr.Error()})
			default:
				http.Error(w, `{"error":"enable failed"}`, http.StatusInternalServerError)
			}
			return
		}
		auditAdmin(req.Context(), gate.pool, nil, adminAuditEvent{Action: "plugin.module.enable", ResourceType: "plugins", ResourceID: shape.ID, Message: "module enabled by operator", Source: "admin", RequestIP: req.RemoteAddr})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"enabled": true, "roles": roles, "grants": grants})
	})
}
