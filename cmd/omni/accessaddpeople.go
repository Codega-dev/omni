package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
)

// addPeopleStep is one entry's answer. There is deliberately no name
// field: the answer reveals only whether an entered address has an
// account that can be added to the group, never the account's display
// name or kind.
type addPeopleStep struct {
	Entry          string `json:"entry"`
	Kind           string `json:"kind"`
	Reason         string `json:"reason,omitempty"`
	BlockedAtGroup string `json:"blocked_at_group,omitempty"`
	ReplacesRole   string `json:"replaces_role,omitempty"`
}

type addPeopleRequest struct {
	GroupID string   `json:"group_id"`
	RoleID  string   `json:"role_id"`
	Entries []string `json:"entries"`
	DryRun  bool     `json:"dry_run"`
}

type addPeopleResponse struct {
	Written bool            `json:"written"`
	Steps   []addPeopleStep `json:"steps"`
}

// addPeopleWrite is one deferred write for a computed step.
type addPeopleWrite struct {
	kind       string // membership | invite | domain_rule
	userID     string
	groupID    string
	roleID     string
	domain     string // signup rule domain (exact address or bare domain)
	existingID string // signup rule to update, when replacing a role
}

// addPeopleHandler serves POST /access/add-people. The caller must hold
// write on memberships and write on signuprules at the group's path.
func addPeopleHandler(pool *pgxpool.Pool, authorize func(ctx context.Context, userID, resource, action, targetPath string) (bool, error), audit adminAuditDB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		u, ok := auth.UserFromContext(req.Context())
		if !ok || u.ID == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var body addPeopleRequest
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.GroupID == "" || body.RoleID == "" || len(body.Entries) == 0 {
			http.Error(w, `{"error":"group_id, role_id and entries are required"}`, http.StatusBadRequest)
			return
		}
		ctx := req.Context()
		// Validate and normalise entries exactly as sign-in does.
		type parsed struct {
			raw    string
			isDom  bool
			addr   string // normalised email, or bare domain for @domain
			domain string
		}
		entries := make([]parsed, 0, len(body.Entries))
		for _, raw := range body.Entries {
			e := strings.TrimSpace(raw)
			if strings.HasPrefix(e, "@") {
				d := normalizeEmail(e[1:])
				if !validDomain(d) {
					http.Error(w, fmt.Sprintf(`{"error":%q}`, fmt.Sprintf("invalid entry %q", raw)), http.StatusBadRequest)
					return
				}
				entries = append(entries, parsed{raw: e, isDom: true, addr: d, domain: d})
				continue
			}
			addr := normalizeEmail(e)
			if !validAddress(addr) {
				http.Error(w, fmt.Sprintf(`{"error":%q}`, fmt.Sprintf("invalid entry %q", raw)), http.StatusBadRequest)
				return
			}
			entries = append(entries, parsed{raw: e, addr: addr, domain: emailDomain(addr)})
		}
		// Group.
		var groupName, groupPath, groupKind string
		if err := pool.QueryRow(ctx, `SELECT name, path::text, kind FROM groups WHERE id = $1::uuid`, body.GroupID).Scan(&groupName, &groupPath, &groupKind); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				http.Error(w, `{"error":"unknown group"}`, http.StatusNotFound)
				return
			}
			http.Error(w, `{"error":"group lookup failed"}`, http.StatusInternalServerError)
			return
		}
		if groupKind == "personal" {
			http.Error(w, `{"error":"a personal group cannot take added people"}`, http.StatusBadRequest)
			return
		}
		// Role: must belong to the group, be a normal role, and not be
		// system_admin outside the root group.
		var roleGroup, roleName string
		var roleOrigin string
		if err := pool.QueryRow(ctx, `SELECT group_id::text, name, COALESCE(origin::text,'') FROM grouproles WHERE id = $1::uuid`, body.RoleID).Scan(&roleGroup, &roleName, &roleOrigin); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				http.Error(w, `{"error":"unknown role"}`, http.StatusNotFound)
				return
			}
			http.Error(w, `{"error":"role lookup failed"}`, http.StatusInternalServerError)
			return
		}
		if roleGroup != body.GroupID {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, fmt.Sprintf("role %q is defined in another group", roleName)), http.StatusBadRequest)
			return
		}
		if roleOrigin != "" {
			http.Error(w, `{"error":"an exception role cannot be added to"}`, http.StatusBadRequest)
			return
		}
		if roleName == reservedRoleName && groupPath != rootGroupPath {
			http.Error(w, `{"error":"system_admin is only for the root group"}`, http.StatusBadRequest)
			return
		}
		// Authorization: both writes at the group's path.
		for _, resource := range []string{"memberships", "signuprules"} {
			allowed, aerr := authorize(ctx, u.ID, resource, "write", groupPath)
			if aerr != nil {
				http.Error(w, `{"error":"authorization failed"}`, http.StatusInternalServerError)
				return
			}
			if !allowed {
				http.Error(w, `{"error":"you do not have permission to add people to this group"}`, http.StatusForbidden)
				return
			}
		}

		steps := make([]addPeopleStep, 0, len(entries))
		var writes []addPeopleWrite
		oidc := &oidcHandler{pool: pool}
		for _, e := range entries {
			if e.isDom {
				if blocked, at := denyBlocks(ctx, oidc, e.domain, "", groupPath, pool); blocked {
					steps = append(steps, addPeopleStep{Entry: e.raw, Kind: "blocked", Reason: "deny_rule", BlockedAtGroup: at})
					continue
				}
				step, wr := inviteStep(ctx, pool, e.raw, body.GroupID, body.RoleID, e.domain)
				steps = append(steps, step)
				if wr != nil {
					writes = append(writes, *wr)
				}
				continue
			}
			var userID, kind string
			err := pool.QueryRow(ctx, `SELECT id::text, kind FROM users WHERE lower(email) = $1`, e.addr).Scan(&userID, &kind)
			if err == nil {
				if kind != "human" {
					steps = append(steps, addPeopleStep{Entry: e.raw, Kind: "blocked", Reason: "cannot_add"})
					continue
				}
				var n int
				if err := pool.QueryRow(ctx, `SELECT count(*) FROM memberships WHERE user_id = $1::uuid AND group_id = $2::uuid AND group_role_id = $3::uuid`, userID, body.GroupID, body.RoleID).Scan(&n); err != nil {
					http.Error(w, `{"error":"membership lookup failed"}`, http.StatusInternalServerError)
					return
				}
				if n > 0 {
					steps = append(steps, addPeopleStep{Entry: e.raw, Kind: "already_member"})
					continue
				}
				steps = append(steps, addPeopleStep{Entry: e.raw, Kind: "membership"})
				writes = append(writes, addPeopleWrite{kind: "membership", userID: userID, groupID: body.GroupID, roleID: body.RoleID})
				continue
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				http.Error(w, `{"error":"user lookup failed"}`, http.StatusInternalServerError)
				return
			}
			if blocked, at := denyBlocks(ctx, oidc, e.domain, e.addr, groupPath, pool); blocked {
				steps = append(steps, addPeopleStep{Entry: e.raw, Kind: "blocked", Reason: "deny_rule", BlockedAtGroup: at})
				continue
			}
			step, wr := inviteStep(ctx, pool, e.raw, body.GroupID, body.RoleID, e.addr)
			steps = append(steps, step)
			if wr != nil {
				writes = append(writes, *wr)
			}
		}

		if body.DryRun {
			addPeopleJSON(w, addPeopleResponse{Written: false, Steps: steps})
			return
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			http.Error(w, `{"error":"add people failed"}`, http.StatusInternalServerError)
			return
		}
		for _, wr := range writes {
			if werr := applyAddPeopleWrite(ctx, tx, wr); werr != nil {
				_ = tx.Rollback(ctx)
				http.Error(w, `{"error":"add people failed"}`, http.StatusInternalServerError)
				return
			}
		}
		if err := tx.Commit(ctx); err != nil {
			_ = tx.Rollback(ctx)
			http.Error(w, `{"error":"add people failed"}`, http.StatusInternalServerError)
			return
		}
		counts := map[string]int{}
		for _, s := range steps {
			counts[s.Kind]++
		}
		auditAdmin(ctx, audit, nil, adminAuditEvent{
			Action: "access.add-people", ResourceType: "memberships", ResourceID: body.GroupID,
			Message: fmt.Sprintf("added people to group %s with role %s: memberships=%d already_member=%d invites=%d domain_rules=%d blocked=%d",
				groupName, roleName, counts["membership"], counts["already_member"], counts["invite"], counts["domain_rule"], counts["blocked"]),
			Source: "admin", RequestIP: req.RemoteAddr,
		})
		addPeopleJSON(w, addPeopleResponse{Written: true, Steps: steps})
	})
}

func addPeopleJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func validDomain(d string) bool {
	if d == "" || strings.ContainsAny(d, " \t@") || !strings.Contains(d, ".") {
		return false
	}
	for _, part := range strings.Split(d, ".") {
		if part == "" {
			return false
		}
	}
	return true
}

func validAddress(a string) bool {
	at := strings.LastIndex(a, "@")
	if at <= 0 || at != strings.Index(a, "@") || strings.ContainsAny(a, " \t") {
		return false
	}
	return validDomain(a[at+1:])
}

// denyBlocks reports whether a deny sign-up rule matching the candidate
// would stop an allow at targetPath, using the same matching sign-in
// uses (fetchSignupRules + pathCovers over the hierarchy). The second
// result is the blocking group's name, empty for a global deny.
func denyBlocks(ctx context.Context, oidc *oidcHandler, domain, address, targetPath string, pool *pgxpool.Pool) (bool, string) {
	rules, err := oidc.fetchSignupRules(ctx, domain, address)
	if err != nil {
		return false, ""
	}
	for _, r := range rules {
		if r.effect != "deny" || !pathCovers(r.path, targetPath) {
			continue
		}
		if r.group == "" {
			return true, ""
		}
		var name string
		if err := pool.QueryRow(ctx, `SELECT name FROM groups WHERE id = $1::uuid`, r.group).Scan(&name); err == nil {
			return true, name
		}
		return true, ""
	}
	return false, ""
}

// inviteStep computes the invite/domain_rule step for a domain value
// (an exact address for invite, a bare domain for domain_rule) and the
// write it needs, if any.
func inviteStep(ctx context.Context, pool *pgxpool.Pool, raw, groupID, roleID, domain string) (addPeopleStep, *addPeopleWrite) {
	kind := "invite"
	if !strings.Contains(domain, "@") {
		kind = "domain_rule"
	}
	var existingID, existingRole string
	err := pool.QueryRow(ctx, `SELECT id::text, COALESCE(role_id::text,'') FROM signuprules WHERE group_id = $1::uuid AND domain = $2 AND effect = 'allow'`, groupID, domain).Scan(&existingID, &existingRole)
	if err == nil {
		if existingRole == roleID {
			return addPeopleStep{Entry: raw, Kind: kind}, nil
		}
		oldName := existingRole
		if oldName != "" {
			_ = pool.QueryRow(ctx, `SELECT name FROM grouproles WHERE id = $1::uuid`, existingRole).Scan(&oldName)
		}
		return addPeopleStep{Entry: raw, Kind: kind, ReplacesRole: oldName}, &addPeopleWrite{kind: kind, groupID: groupID, roleID: roleID, domain: domain, existingID: existingID}
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		// Treat lookup failure as a fresh invite; the write will surface
		// any real problem in the transaction.
	}
	return addPeopleStep{Entry: raw, Kind: kind}, &addPeopleWrite{kind: kind, groupID: groupID, roleID: roleID, domain: domain}
}

func applyAddPeopleWrite(ctx context.Context, tx pgx.Tx, wr addPeopleWrite) error {
	switch wr.kind {
	case "membership":
		_, err := tx.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid, $2::uuid, $3::uuid)`, wr.userID, wr.groupID, wr.roleID)
		return err
	case "invite", "domain_rule":
		if wr.existingID != "" {
			_, err := tx.Exec(ctx, `UPDATE signuprules SET role_id = $2::uuid WHERE id = $1::uuid`, wr.existingID, wr.roleID)
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO signuprules(group_id, domain, effect, role_id) VALUES ($1::uuid, $2, 'allow', $3::uuid)`, wr.groupID, wr.domain, wr.roleID)
		return err
	}
	return fmt.Errorf("unknown write kind %q", wr.kind)
}

// addPeopleAuthorize wires the handler's authorize closure to the
// permission engine.
func addPeopleAuthorize(eng *permissions.Engine) func(ctx context.Context, userID, resource, action, targetPath string) (bool, error) {
	return func(ctx context.Context, userID, resource, action, targetPath string) (bool, error) {
		return eng.Authorize(ctx, permissions.Request{UserID: userID, ResourceType: resource, Action: action, TargetPath: targetPath})
	}
}
