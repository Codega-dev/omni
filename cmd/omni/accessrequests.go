package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/pluginproto"
)

// AccessRequests approvals are the transition: moving a request to
// approved carries a payload the admin chose, and the materialiser below
// runs it. Denied writes nothing, except for a plugin: its denied
// permissions become deny rules on its own role, because the server would
// otherwise ask again the next time it connects. Every approval and denial lands in the
// audit trail (see adminAuditRoutes) and bumps the principal's
// permission_version when grants change.
//
// Modes:
//
//   - {"mode":"membership"} — the role request: one Memberships row
//     (principal, group, role). The only mode valid for a role request.
//   - {"mode":"extend_role","role_id":...} — a grants request folded into
//     an existing role in that group: the missing RolePermissions rows
//     are added. The result reports how many members that role has, so
//     the UI can say "adds write on invoices to Editor, held by 12
//     users" before the admin confirms; the server also writes that
//     count into the ticket's approval comment.
//   - {"mode":"new_role"} — a grants request answered with an exception:
//     a GroupRoles row named request:<ticket short id> in that group with
//     origin = the ticket, the rules, and one membership. Admins see
//     exceptions by origin IS NOT NULL and can fold them later.
//
// A plugin request (origin = plugin) is always a grants request on
// plugin:<name>; its only mode is extend_role with that role, and the
// transition calls grantDeclared (the operator endpoint is removed; the
// function stays). POST /plugins/permissions/decide answers for some of a
// plugin's permissions at a time (see pluginpermissions.go) and closes the
// request once every one is decided.

var (
	errRequestNotFound = errors.New("unknown access request")
	errRoleMismatch    = errors.New("role is not in the request's group")
)

// accessRequest is one loaded AccessRequests ticket: the anchor's group
// and state plus the extension's typed columns.
type accessRequest struct {
	id          string
	groupID     string
	state       string
	principalID string
	roleID      string
	grants      string
	origin      string
}

func (s *pluginStore) loadAccessRequest(ctx context.Context, ticketID string) (*accessRequest, error) {
	var r accessRequest
	var roleID, grants any
	err := s.pool.QueryRow(ctx,
		`SELECT t.id::text, t.group_id::text, w.name, a.principal_id::text, a.group_role_id::text, a.grants::text, a.origin
		   FROM tickets t JOIN accessrequests_data a ON a.id = t.id
		   JOIN workflowstates w ON w.id = t.state_id
		  WHERE t.id = $1::uuid`,
		ticketID).Scan(&r.id, &r.groupID, &r.state, &r.principalID, &roleID, &grants, &r.origin)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errRequestNotFound
		}
		return nil, err
	}
	if roleID != nil {
		r.roleID = fmt.Sprint(roleID)
	}
	if grants != nil {
		r.grants = fmt.Sprint(grants)
	}
	return &r, nil
}

func (s *pluginStore) requestStateID(ctx context.Context, name string) (string, error) {
	var id string
	if err := s.pool.QueryRow(ctx,
		`SELECT id::text FROM workflowstates WHERE ticket_kind = 'accessrequests' AND name = $1 LIMIT 1`,
		name).Scan(&id); err != nil {
		return "", err
	}
	return id, nil
}

// approveComment files a human-readable comment on the ticket recording
// what the approval changed, including the member count for extend_role.
func (s *pluginStore) approveComment(ctx context.Context, r *accessRequest, body string) {
	_, _ = s.pool.Exec(ctx,
		`INSERT INTO ticketcomments (group_id, ticket_id, body) VALUES ($1::uuid, $2::uuid, $3)`,
		r.groupID, r.id, body)
}

func (s *pluginStore) moveRequestState(ctx context.Context, r *accessRequest, to string) error {
	id, err := s.requestStateID(ctx, to)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx,
		`UPDATE tickets SET state_id = $2::uuid, updated_at = now() WHERE id = $1::uuid`, r.id, id)
	return err
}

func (s *pluginStore) bumpPrincipal(ctx context.Context, principalID string) {
	_, _ = s.pool.Exec(ctx,
		`UPDATE users SET permission_version = permission_version + 1 WHERE id = $1::uuid`, principalID)
	if s.invalidate != nil {
		s.invalidate()
	}
}

// roleGroupAndName resolves a role's group and name, failing when the
// role does not exist.
func (s *pluginStore) roleGroupAndName(ctx context.Context, roleID string) (groupID, name string, err error) {
	err = s.pool.QueryRow(ctx,
		`SELECT group_id::text, name FROM grouproles WHERE id = $1::uuid`, roleID).Scan(&groupID, &name)
	return groupID, name, err
}

// roleMemberCount reports how many memberships a role has — the number
// the approval UI quotes before the admin confirms.
func (s *pluginStore) roleMemberCount(ctx context.Context, roleID string) int {
	var n int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM memberships WHERE group_role_id = $1::uuid`, roleID).Scan(&n); err != nil {
		return 0
	}
	return n
}

// parseGrants decodes a grants JSON array of {resource, action}.
func parseGrants(raw string) ([]pluginproto.Grant, error) {
	var grants []pluginproto.Grant
	if err := json.Unmarshal([]byte(raw), &grants); err != nil {
		return nil, err
	}
	return grants, nil
}

// approveAccessRequest validates the mode against the request shape and
// runs the materialiser, moving the ticket to approved. It returns the
// transition result the UI reports (including the member count for
// extend_role).
func (s *pluginStore) approveAccessRequest(ctx context.Context, ticketID, mode, roleID string) (map[string]any, error) {
	r, err := s.loadAccessRequest(ctx, ticketID)
	if err != nil {
		return nil, err
	}
	shape := map[string]any{"group_role_id": r.roleID, "grants": r.grants, "origin": r.origin}
	if verr := engine.ValidateAccessRequestTransition(shape, mode, roleID); verr != nil {
		return nil, verr
	}
	if r.origin == "plugin" {
		return s.approvePluginRequest(ctx, r, roleID)
	}
	switch mode {
	case "membership":
		return s.approveMembership(ctx, r)
	case "extend_role":
		return s.approveExtendRole(ctx, r, roleID)
	case "new_role":
		return s.approveNewRole(ctx, r)
	default:
		return nil, fmt.Errorf("accessrequests: unknown mode %q", mode)
	}
}

// approveMembership writes the one Memberships row a role request asks
// for. The only mode valid for a role request.
func (s *pluginStore) approveMembership(ctx context.Context, r *accessRequest) (map[string]any, error) {
	roleGroup, roleName, err := s.roleGroupAndName(ctx, r.roleID)
	if err != nil {
		return nil, errRoleMismatch
	}
	if roleGroup != r.groupID {
		return nil, errRoleMismatch
	}
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO memberships (user_id, group_id, group_role_id) SELECT $1::uuid, $2::uuid, $3::uuid WHERE NOT EXISTS (SELECT 1 FROM memberships WHERE user_id = $1::uuid AND group_id = $2::uuid AND group_role_id = $3::uuid)`,
		r.principalID, r.groupID, r.roleID); err != nil {
		return nil, err
	}
	s.bumpPrincipal(ctx, r.principalID)
	s.approveComment(ctx, r, "Approved: joined role "+roleName+".")
	if err := s.moveRequestState(ctx, r, engine.AccessRequestsApproved); err != nil {
		return nil, err
	}
	return map[string]any{"approved": true, "mode": "membership", "role": roleName}, nil
}

// approveExtendRole folds a grants request into an existing role in the
// same group, adding the missing RolePermissions rows. The result and
// the ticket comment both carry the role's member count.
func (s *pluginStore) approveExtendRole(ctx context.Context, r *accessRequest, roleID string) (map[string]any, error) {
	roleGroup, roleName, err := s.roleGroupAndName(ctx, roleID)
	if err != nil {
		return nil, errRoleMismatch
	}
	if roleGroup != r.groupID {
		return nil, errRoleMismatch
	}
	grants, err := parseGrants(r.grants)
	if err != nil || len(grants) == 0 {
		return nil, fmt.Errorf("accessrequests: grants request carries no usable grants")
	}
	added := 0
	for _, g := range grants {
		res, act := strings.ToLower(g.Resource), strings.ToLower(g.Action)
		if res == "" || act == "" {
			continue
		}
		tag, err := s.pool.Exec(ctx,
			`INSERT INTO rolepermissions (group_role_id, resource, action, effect) SELECT $1::uuid, $2, $3, 'allow' WHERE NOT EXISTS (SELECT 1 FROM rolepermissions WHERE group_role_id = $1::uuid AND resource = $2 AND action = $3)`,
			roleID, res, act)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() > 0 {
			added++
		}
	}
	members := s.roleMemberCount(ctx, roleID)
	s.bumpPrincipal(ctx, r.principalID)
	s.approveComment(ctx, r, fmt.Sprintf("Approved: adds %d rule(s) to %s, held by %d user(s).", added, roleName, members))
	if err := s.moveRequestState(ctx, r, engine.AccessRequestsApproved); err != nil {
		return nil, err
	}
	return map[string]any{"approved": true, "mode": "extend_role", "role": roleName, "added": added, "members": members}, nil
}

// approveNewRole answers a grants request with an exception role: a
// GroupRoles row named request:<ticket short id> with origin = the
// ticket, the rules, and one membership for the principal.
func (s *pluginStore) approveNewRole(ctx context.Context, r *accessRequest) (map[string]any, error) {
	grants, err := parseGrants(r.grants)
	if err != nil || len(grants) == 0 {
		return nil, fmt.Errorf("accessrequests: grants request carries no usable grants")
	}
	short := strings.ReplaceAll(r.id, "-", "")
	if len(short) > 8 {
		short = short[:8]
	}
	roleName := "request:" + short
	var roleID string
	if err := s.pool.QueryRow(ctx,
		`INSERT INTO grouproles (group_id, name, origin) VALUES ($1::uuid, $2, $3::uuid) RETURNING id::text`,
		r.groupID, roleName, r.id).Scan(&roleID); err != nil {
		return nil, err
	}
	for _, g := range grants {
		res, act := strings.ToLower(g.Resource), strings.ToLower(g.Action)
		if res == "" || act == "" {
			continue
		}
		if _, err := s.pool.Exec(ctx,
			`INSERT INTO rolepermissions (group_role_id, resource, action, effect) VALUES ($1::uuid, $2, $3, 'allow')`,
			roleID, res, act); err != nil {
			return nil, err
		}
	}
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO memberships (user_id, group_id, group_role_id) VALUES ($1::uuid, $2::uuid, $3::uuid)`,
		r.principalID, r.groupID, roleID); err != nil {
		return nil, err
	}
	s.bumpPrincipal(ctx, r.principalID)
	s.approveComment(ctx, r, "Approved: exception role "+roleName+" created (origin "+r.id+").")
	if err := s.moveRequestState(ctx, r, engine.AccessRequestsApproved); err != nil {
		return nil, err
	}
	return map[string]any{"approved": true, "mode": "new_role", "role": roleName, "role_id": roleID}, nil
}

// approvePluginRequest approves the server-filed request for a plugin's
// account: the only mode is extend_role with the plugin:<name> role, and
// the transition calls grantDeclared. A plugin request approved any
// other way is refused by validation before this runs.
func (s *pluginStore) approvePluginRequest(ctx context.Context, r *accessRequest, roleID string) (map[string]any, error) {
	pluginID, pluginName, err := s.pluginByIdentity(ctx, r.principalID)
	if err != nil {
		return nil, errRequestNotFound
	}
	var wantRole string
	if err := s.pool.QueryRow(ctx,
		`SELECT gr.id::text FROM grouproles gr JOIN groups g ON g.id = gr.group_id WHERE g.path = 'system' AND gr.name = $1`,
		pluginRoleName(pluginName)).Scan(&wantRole); err != nil {
		return nil, err
	}
	if roleID != wantRole {
		return nil, fmt.Errorf("accessrequests: a plugin request approves only onto %s", pluginRoleName(pluginName))
	}
	name, granted, found, err := s.grantDeclared(ctx, pluginID)
	if err != nil || !found {
		return nil, errRequestNotFound
	}
	s.approveComment(ctx, r, fmt.Sprintf("Approved: granted %d permission(s) to plugin %s.", granted, name))
	if err := s.moveRequestState(ctx, r, engine.AccessRequestsApproved); err != nil {
		return nil, err
	}
	return map[string]any{"approved": true, "mode": "extend_role", "plugin": name, "granted": granted}, nil
}

// denyAccessRequest moves a request to denied. It writes nothing — no
// membership, no grant, no role — and records the denial in the audit
// trail like every approval. A plugin's request is the exception: each
// permission still waiting is denied by name (decidePermissions), so a
// request some of which was approved closes as approved.
func (s *pluginStore) denyAccessRequest(ctx context.Context, ticketID, reason string) error {
	r, err := s.loadAccessRequest(ctx, ticketID)
	if err != nil {
		return err
	}
	if r.origin == "plugin" {
		settled, err := s.denyPluginRequest(ctx, r, reason)
		if settled || err != nil {
			return err
		}
	}
	if strings.TrimSpace(reason) != "" {
		s.approveComment(ctx, r, "Denied: "+strings.TrimSpace(reason))
	} else {
		s.approveComment(ctx, r, "Denied.")
	}
	return s.moveRequestState(ctx, r, engine.AccessRequestsDenied)
}

// denyPluginRequest denies what still waits on a plugin's request. settled is
// false when nothing on it can be decided by name — the plugin is gone, or no
// longer declares any of it — and the request just closes.
func (s *pluginStore) denyPluginRequest(ctx context.Context, r *accessRequest, reason string) (settled bool, err error) {
	pluginID, name, err := s.pluginByIdentity(ctx, r.principalID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var declaredRaw string
	if err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(declared_permissions::text, '') FROM plugins WHERE id = $1::uuid`, pluginID).Scan(&declaredRaw); err != nil {
		return false, err
	}
	declared, err := parseGrants(declaredRaw)
	if err != nil {
		return false, nil
	}
	missing := s.missingGrants(ctx, name, declared)
	if len(missing) == 0 {
		return false, nil
	}
	_, err = s.decidePermissions(ctx, permissionDecision{Plugin: name, Grants: missing, Reason: reason})
	return err == nil, err
}

// recordTransitionDenied files a best-effort TicketLog denied row for a
// refused state move through the direct-SQL path (which bypasses the
// GraphQL hooks that file it for mutation paths). Failures are dropped:
// the denial itself is never masked.
func (s *pluginStore) recordTransitionDenied(ctx context.Context, r *accessRequest, message string) {
	_, _ = s.pool.Exec(ctx,
		`INSERT INTO ticketlog (group_id, ticket_id, kind, status, message) VALUES ($1::uuid, $2::uuid, 'transition', 'denied', $3)`,
		r.groupID, r.id, message)
}

// checkTicketTransition authorizes the transition action on accessrequests
// at the request's group path: the caller needs a transition grant reaching
// the group (deny wins inside the engine).
func checkTicketTransition(ctx context.Context, mod *moduleGate, userID, groupID string) (bool, error) {
	if mod == nil {
		return false, nil
	}
	// Reuse the module gate's group lookup, then ask for transition
	// instead of the grouproles/write the module gate checks.
	path, err := mod.groupPath(ctx, groupID)
	if err != nil {
		return false, err
	}
	return mod.authorize(ctx, userID, "accessrequests", "transition", path)
}

// accessApprover returns the signed-in person deciding an access request.
// Approval and denial are human-only: a plugin key could otherwise approve
// requests (its own included) with nothing but grants. A delegated
// token is refused too: it is a plugin acting for the person, not the
// person deciding. The routes' authenticator.Middleware already refuses the
// delegated audience; the Actor check holds even if a mount changes.
func accessApprover(req *http.Request) (auth.User, bool) {
	u, ok := auth.UserFromContext(req.Context())
	return u, ok && u.ID != "" && u.Kind == "human" && u.Agent() == ""
}

// refuseNonHuman answers 403 for a caller accessApprover refused and
// records the attempt: a non-person trying to decide access is a security
// event worth a trail row.
func refuseNonHuman(w http.ResponseWriter, req *http.Request, audit adminAuditDB, action string) {
	auditAdmin(req.Context(), audit, nil, adminAuditEvent{Action: action, ResourceType: "accessrequests", Result: "denied", Message: action + " refused: access requests are decided by signed-in people only", Source: "admin", RequestIP: req.RemoteAddr})
	http.Error(w, `{"error":"access requests are decided by signed-in people only"}`, http.StatusForbidden)
}

// accessRequestsApproveHandler serves POST /accessrequests/approve
// {"id","mode","role_id"}: validates the mode against the request shape
// and runs the materialiser. The caller must be a signed-in person
// (accessApprover) with a grant reaching the request's group (the module
// gate) plus transition on accessrequests; denied shapes are 400. main
// mounts it behind authenticator.Middleware, which attaches the caller.
func accessRequestsApproveHandler(store *pluginStore, mod *moduleGate, audit adminAuditDB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		u, ok := accessApprover(req)
		if !ok {
			refuseNonHuman(w, req, audit, "accessrequests.approve")
			return
		}
		var body struct {
			ID     string `json:"id"`
			Mode   string `json:"mode"`
			RoleID string `json:"role_id"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.ID == "" || body.Mode == "" {
			http.Error(w, `{"error":"id and mode are required"}`, http.StatusBadRequest)
			return
		}
		r, err := store.loadAccessRequest(req.Context(), body.ID)
		if err != nil {
			if errors.Is(err, errRequestNotFound) {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"approved": false, "error": "unknown request"})
				return
			}
			http.Error(w, `{"error":"load failed"}`, http.StatusInternalServerError)
			return
		}
		allowed, _, gerr := mod.allowed(req.Context(), u.ID, r.groupID)
		if gerr != nil {
			http.Error(w, `{"error":"group lookup failed"}`, http.StatusNotFound)
			return
		}
		if !allowed {
			http.Error(w, `{"error":"no grant reaching the group"}`, http.StatusForbidden)
			return
		}
		tok, terr := checkTicketTransition(req.Context(), mod, u.ID, r.groupID)
		if terr != nil {
			http.Error(w, `{"error":"group lookup failed"}`, http.StatusNotFound)
			return
		}
		if !tok {
			auditAdmin(req.Context(), audit, nil, adminAuditEvent{Action: "accessrequests.approve", ResourceType: "accessrequests", ResourceID: body.ID, Result: "denied", Message: "approve refused: not authorized to transition accessrequests", Source: "admin", RequestIP: req.RemoteAddr})
			store.recordTransitionDenied(req.Context(), r, "not authorized to transition accessrequests")
			http.Error(w, `{"error":"not authorized to transition accessrequests"}`, http.StatusForbidden)
			return
		}
		res, err := store.approveAccessRequest(req.Context(), body.ID, body.Mode, body.RoleID)
		if err != nil {
			auditAdmin(req.Context(), audit, nil, adminAuditEvent{Action: "accessrequests.approve", ResourceType: "accessrequests", ResourceID: body.ID, Result: "denied", Message: "approve refused: " + err.Error(), Source: "admin", RequestIP: req.RemoteAddr})
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"approved": false, "error": err.Error()})
			return
		}
		auditAdmin(req.Context(), audit, nil, adminAuditEvent{Action: "accessrequests.approve", ResourceType: "accessrequests", ResourceID: body.ID, Message: "access approved by operator", Source: "admin", RequestIP: req.RemoteAddr})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	})
}

// accessRequestsDenyHandler serves POST /accessrequests/deny
// {"id","reason"}: moves the request to denied behind the same gate,
// human-only like approval. Denied writes nothing.
func accessRequestsDenyHandler(store *pluginStore, mod *moduleGate, audit adminAuditDB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		u, ok := accessApprover(req)
		if !ok {
			refuseNonHuman(w, req, audit, "accessrequests.deny")
			return
		}
		var body struct {
			ID     string `json:"id"`
			Reason string `json:"reason"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.ID == "" {
			http.Error(w, `{"error":"id is required"}`, http.StatusBadRequest)
			return
		}
		r, err := store.loadAccessRequest(req.Context(), body.ID)
		if err != nil {
			if errors.Is(err, errRequestNotFound) {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"denied": false, "error": "unknown request"})
				return
			}
			http.Error(w, `{"error":"load failed"}`, http.StatusInternalServerError)
			return
		}
		allowed, _, gerr := mod.allowed(req.Context(), u.ID, r.groupID)
		if gerr != nil {
			http.Error(w, `{"error":"group lookup failed"}`, http.StatusNotFound)
			return
		}
		if !allowed {
			http.Error(w, `{"error":"no grant reaching the group"}`, http.StatusForbidden)
			return
		}
		tok, terr := checkTicketTransition(req.Context(), mod, u.ID, r.groupID)
		if terr != nil {
			http.Error(w, `{"error":"group lookup failed"}`, http.StatusNotFound)
			return
		}
		if !tok {
			auditAdmin(req.Context(), audit, nil, adminAuditEvent{Action: "accessrequests.deny", ResourceType: "accessrequests", ResourceID: body.ID, Result: "denied", Message: "deny refused: not authorized to transition accessrequests", Source: "admin", RequestIP: req.RemoteAddr})
			store.recordTransitionDenied(req.Context(), r, "not authorized to transition accessrequests")
			http.Error(w, `{"error":"not authorized to transition accessrequests"}`, http.StatusForbidden)
			return
		}
		if err := store.denyAccessRequest(req.Context(), body.ID, body.Reason); err != nil {
			http.Error(w, `{"error":"deny failed"}`, http.StatusInternalServerError)
			return
		}
		auditAdmin(req.Context(), audit, nil, adminAuditEvent{Action: "accessrequests.deny", ResourceType: "accessrequests", ResourceID: body.ID, Message: "access denied by operator", Source: "admin", RequestIP: req.RemoteAddr})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"denied": true})
	})
}
