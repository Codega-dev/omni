package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"example.com/omni/internal/engine"
	"example.com/omni/internal/pluginproto"
)

// grantDeclared writes the missing RolePermissions rows on plugin:<name>
// for the manifest recorded as declared_permissions, bumps the plugin
// user's permission_version, and flips a needs-permissions status back to
// the plugin's working state. Idempotent: re-approving grants nothing new
// and leaves the status alone. granted counts the rules it wrote. A grant
// an operator denied keeps its deny rule and is not granted here: only a
// decision on that permission by name reverses it (decidePermissions).
//
// Plan 63 rerouted approval through an AccessRequests ticket: the
// transition calls this from approvePluginRequest, and the operator
// endpoint is gone. This function stays.
func (s *pluginStore) grantDeclared(ctx context.Context, pluginID string) (name string, granted int, found bool, err error) {
	var declaredRaw string
	var identity, status string
	if err := s.pool.QueryRow(ctx,
		`SELECT name, COALESCE(identity, ''), COALESCE(declared_permissions::text, ''), COALESCE(status, '') FROM plugins WHERE id = $1::uuid`,
		pluginID).Scan(&name, &identity, &declaredRaw, &status); err != nil {
		return "", 0, false, nil
	}
	var declared []pluginproto.Grant
	if declaredRaw != "" {
		if jerr := json.Unmarshal([]byte(declaredRaw), &declared); jerr != nil {
			s.log.Warn("plugin permissions: declared manifest corrupt", "plugin", name, "err", jerr)
			return name, 0, true, nil
		}
	}
	if len(declared) == 0 {
		return name, 0, true, nil
	}
	var sysGroup string
	if err := s.pool.QueryRow(ctx,
		`SELECT id::text FROM groups WHERE path = 'system'`).Scan(&sysGroup); err != nil {
		s.log.Warn("plugin permissions: system group lookup failed", "plugin", name, "err", err)
		return name, 0, true, err
	}
	role := pluginRoleName(name)
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO grouproles (group_id, name) SELECT $1::uuid, $2 WHERE NOT EXISTS (SELECT 1 FROM grouproles WHERE group_id = $1::uuid AND name = $2)`,
		sysGroup, role); err != nil {
		return name, 0, true, err
	}
	var roleID string
	if err := s.pool.QueryRow(ctx,
		`SELECT id::text FROM grouproles WHERE group_id = $1::uuid AND name = $2`,
		sysGroup, role).Scan(&roleID); err != nil {
		return name, 0, true, err
	}
	for _, g := range declared {
		res, act := strings.ToLower(g.Resource), strings.ToLower(g.Action)
		if res == "" || act == "" {
			continue
		}
		tag, err := s.pool.Exec(ctx,
			`INSERT INTO rolepermissions (group_role_id, resource, action, effect) SELECT $1::uuid, $2, $3, 'allow' WHERE NOT EXISTS (SELECT 1 FROM rolepermissions WHERE group_role_id = $1::uuid AND resource = $2 AND action = $3)`,
			roleID, res, act)
		if err != nil {
			return name, granted, true, err
		}
		if tag.RowsAffected() > 0 {
			granted++
		}
	}
	if identity != "" {
		_, _ = s.pool.Exec(ctx,
			`UPDATE users SET permission_version = permission_version + 1 WHERE id = $1::uuid`, identity)
	}
	if s.invalidate != nil {
		s.invalidate()
	}
	if status == engine.StatusNeedsPermissions {
		s.leaveNeedsPermissions(ctx, pluginID, name)
	}
	return name, granted, true, nil
}

// leaveNeedsPermissions returns a needs-permissions row whose manifest is
// decided to its working state. A schema finding still wins when the
// fragment is unapplied.
func (s *pluginStore) leaveNeedsPermissions(ctx context.Context, pluginID, name string) {
	next := engine.StatusReady
	var proposed string
	if err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(proposed_schema, '') FROM plugins WHERE id = $1::uuid`,
		pluginID).Scan(&proposed); err == nil && proposed != "" && !s.fragmentMatches(ctx, name, proposed) {
		next = engine.StatusNeedsSchema
	}
	var id string
	if err := s.pool.QueryRow(ctx,
		`UPDATE plugins SET status = $2 WHERE id = $1::uuid RETURNING id`,
		pluginID, next).Scan(&id); err == nil {
		s.publish(ctx, "updated", id)
	}
}

var (
	errUnknownPlugin   = errors.New("unknown plugin")
	errNothingToDecide = errors.New("name at least one permission to decide")
)

// notDeclaredError refuses a decision on a permission the plugin's manifest
// does not declare: this route decides what a plugin asked for, and is not a
// way to hand it anything else.
type notDeclaredError struct{ plugin, permission string }

func (e notDeclaredError) Error() string {
	return fmt.Sprintf("the %s plugin does not declare %q", e.plugin, e.permission)
}

// permissionDecision is one operator decision on some of a plugin's
// declared permissions.
type permissionDecision struct {
	Plugin  string
	Approve bool
	Grants  []pluginproto.Grant
	Reason  string // optional, written on the open request
	By      string // the person deciding: the comment's author
}

// decidePermissions records one decision on some of a plugin's declared
// permissions, as rules on its plugin:<name> role: approve leaves an allow
// rule, deny leaves a deny rule. The deny rule is what remembers the
// decision, so the permission is not asked for again (missingGrants) and
// the engine refuses it. Deciding again reverses the rule.
//
// The plugin's open request keeps everything it asked for and closes once
// nothing on it waits (settlePluginRequest). waiting is how many declared
// permissions are still undecided.
//
// **invariant:** the new rule is written before the opposite one is
// removed, so a failure in between leaves both, and deny wins.
func (s *pluginStore) decidePermissions(ctx context.Context, d permissionDecision) (waiting int, err error) {
	var id, identity, status, proposed, declaredRaw string
	if err := s.pool.QueryRow(ctx,
		`SELECT id::text, COALESCE(identity, ''), COALESCE(status, ''), COALESCE(proposed_schema, ''), COALESCE(declared_permissions::text, '') FROM plugins WHERE name = $1`,
		d.Plugin).Scan(&id, &identity, &status, &proposed, &declaredRaw); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, errUnknownPlugin
		}
		return 0, err
	}
	var declared []pluginproto.Grant
	if declaredRaw != "" {
		if err := json.Unmarshal([]byte(declaredRaw), &declared); err != nil {
			return 0, fmt.Errorf("the %s plugin's manifest is unreadable: %w", d.Plugin, err)
		}
	}
	if len(d.Grants) == 0 {
		return 0, errNothingToDecide
	}
	grants := make([]pluginproto.Grant, 0, len(d.Grants))
	for _, g := range d.Grants {
		g = foldGrant(g)
		if !containsGrant(declared, g) {
			return 0, notDeclaredError{d.Plugin, grantText(g)}
		}
		grants = append(grants, g)
	}
	var sysGroup, roleID string
	if err := s.pool.QueryRow(ctx,
		`SELECT id::text FROM groups WHERE path = 'system'`).Scan(&sysGroup); err != nil {
		return 0, err
	}
	if err := s.pool.QueryRow(ctx,
		`SELECT id::text FROM grouproles WHERE group_id = $1::uuid AND name = $2`,
		sysGroup, pluginRoleName(d.Plugin)).Scan(&roleID); err != nil {
		return 0, fmt.Errorf("role %s: %w", pluginRoleName(d.Plugin), err)
	}
	effect, opposite := "deny", "allow"
	if d.Approve {
		effect, opposite = "allow", "deny"
	}
	for _, g := range grants {
		if _, err := s.pool.Exec(ctx,
			`INSERT INTO rolepermissions (group_role_id, resource, action, effect) SELECT $1::uuid, $2, $3, $4 WHERE NOT EXISTS (SELECT 1 FROM rolepermissions WHERE group_role_id = $1::uuid AND resource = $2 AND action = $3 AND effect = $4 AND conditions IS NULL)`,
			roleID, g.Resource, g.Action, effect); err != nil {
			return 0, err
		}
		if _, err := s.pool.Exec(ctx,
			`DELETE FROM rolepermissions WHERE group_role_id = $1::uuid AND resource = $2 AND action = $3 AND effect = $4 AND conditions IS NULL`,
			roleID, g.Resource, g.Action, opposite); err != nil {
			return 0, err
		}
	}
	if identity != "" {
		s.bumpPrincipal(ctx, identity)
	}
	missing := s.missingGrants(ctx, d.Plugin, declared)
	if len(missing) == 0 && status == engine.StatusNeedsPermissions {
		s.leaveNeedsPermissions(ctx, id, d.Plugin)
	}
	if err := s.settlePluginRequest(ctx, sysGroup, identity, roleID, missing, decisionComment(d, grants), d.By); err != nil {
		return len(missing), err
	}
	return len(missing), nil
}

// settlePluginRequest writes the decision on the plugin's open request and
// closes the request once none of what it asks for is missing: approved when
// the plugin holds any of it, denied when it holds none. A plugin with no
// open request has nothing to settle.
func (s *pluginStore) settlePluginRequest(ctx context.Context, sysGroup, identity, roleID string, missing []pluginproto.Grant, comment, by string) error {
	openID, openGrants, err := s.openPluginRequest(ctx, sysGroup, identity)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO ticketcomments (group_id, ticket_id, author_id, body) VALUES ($1::uuid, $2::uuid, $3::uuid, $4)`,
		sysGroup, openID, nullIfEmpty(by), comment); err != nil {
		return err
	}
	asked, err := parseGrants(openGrants)
	if err != nil {
		return fmt.Errorf("the request's permissions are unreadable: %w", err)
	}
	state := engine.AccessRequestsDenied
	for _, g := range asked {
		g = foldGrant(g)
		if containsGrant(missing, g) {
			return nil // still waiting on this one
		}
		var held bool
		if err := s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM rolepermissions WHERE group_role_id = $1::uuid AND resource = $2 AND action = $3 AND effect = 'allow')`,
			roleID, g.Resource, g.Action).Scan(&held); err != nil {
			return err
		}
		if held {
			state = engine.AccessRequestsApproved
		}
	}
	return s.moveRequestState(ctx, &accessRequest{id: openID, groupID: sysGroup}, state)
}

func decisionComment(d permissionDecision, grants []pluginproto.Grant) string {
	names := make([]string, len(grants))
	for i, g := range grants {
		names[i] = grantText(g)
	}
	verb := "Denied: "
	if d.Approve {
		verb = "Approved: "
	}
	text := verb + strings.Join(names, ", ") + "."
	if reason := strings.TrimSpace(d.Reason); reason != "" {
		text += " " + reason
	}
	return text
}

// grantText writes a permission the way a manifest line does.
func grantText(g pluginproto.Grant) string { return g.Action + " " + g.Resource }

func foldGrant(g pluginproto.Grant) pluginproto.Grant {
	return pluginproto.Grant{Resource: strings.ToLower(g.Resource), Action: strings.ToLower(g.Action)}
}

func containsGrant(list []pluginproto.Grant, want pluginproto.Grant) bool {
	want = foldGrant(want)
	for _, g := range list {
		if foldGrant(g) == want {
			return true
		}
	}
	return false
}

// pluginPermissionsDecideHandler serves POST /plugins/permissions/decide
// {"plugin","decision":"approve"|"deny","grants":[{"resource","action"}],
// "reason"}: one decision on some of a plugin's declared permissions. The
// gate is the access requests' own: a signed-in person with a grant reaching
// the system group plus transition on accessrequests. main mounts it behind
// authenticator.Middleware, which attaches the caller.
func pluginPermissionsDecideHandler(store *pluginStore, mod *moduleGate, audit adminAuditDB) http.Handler {
	const event = "plugin.permissions.decide"
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		u, ok := accessApprover(req)
		if !ok {
			refuseNonHuman(w, req, audit, event)
			return
		}
		var body struct {
			Plugin   string              `json:"plugin"`
			Decision string              `json:"decision"`
			Grants   []pluginproto.Grant `json:"grants"`
			Reason   string              `json:"reason"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Plugin == "" ||
			(body.Decision != "approve" && body.Decision != "deny") {
			http.Error(w, `{"error":"plugin and a decision of approve or deny are required"}`, http.StatusBadRequest)
			return
		}
		var sysGroup string
		if err := store.pool.QueryRow(req.Context(),
			`SELECT id::text FROM groups WHERE path = 'system'`).Scan(&sysGroup); err != nil {
			http.Error(w, `{"error":"group lookup failed"}`, http.StatusInternalServerError)
			return
		}
		record := func(result, message string) {
			auditAdmin(req.Context(), audit, nil, adminAuditEvent{Action: event, ResourceType: "plugins", ResourceID: body.Plugin, Result: result, Message: message, Source: "admin", RequestIP: req.RemoteAddr})
		}
		allowed, _, err := mod.allowed(req.Context(), u.ID, sysGroup)
		if err == nil && allowed {
			allowed, err = checkTicketTransition(req.Context(), mod, u.ID, sysGroup)
		}
		if err != nil {
			http.Error(w, `{"error":"permission check failed"}`, http.StatusInternalServerError)
			return
		}
		if !allowed {
			record("denied", "decide refused: not authorized to decide plugin permissions")
			http.Error(w, `{"error":"not authorized to decide plugin permissions"}`, http.StatusForbidden)
			return
		}
		d := permissionDecision{Plugin: body.Plugin, Approve: body.Decision == "approve", Grants: body.Grants, Reason: body.Reason, By: u.ID}
		waiting, err := store.decidePermissions(req.Context(), d)
		if err != nil {
			record("denied", "decide refused: "+err.Error())
			code := http.StatusInternalServerError
			var undeclared notDeclaredError
			switch {
			case errors.Is(err, errUnknownPlugin):
				code = http.StatusNotFound
			case errors.Is(err, errNothingToDecide), errors.As(err, &undeclared):
				code = http.StatusBadRequest
			}
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]any{"decided": 0, "error": err.Error()})
			return
		}
		record("", decisionComment(d, body.Grants))
		_ = json.NewEncoder(w).Encode(map[string]any{"decided": len(body.Grants), "waiting": waiting})
	})
}
