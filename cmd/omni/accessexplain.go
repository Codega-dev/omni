package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/permissions"
)

// accessExplainDB is the database surface POST /access/explain needs.
// *pgxpool.Pool satisfies it; tests supply a fake.
type accessExplainDB interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

type explainRequest struct {
	UserID   string `json:"user_id"`
	Resource string `json:"resource"`
	Action   string `json:"action"`
	GroupID  string `json:"group_id"`
}

type explainRole struct {
	RoleID    string `json:"role_id"`
	RoleName  string `json:"role_name"`
	GroupID   string `json:"group_id"`
	GroupPath string `json:"group_path"`
	Origin    string `json:"origin"`
	Reaches   bool   `json:"reaches"`
}

type explainRule struct {
	RoleID      string `json:"role_id"`
	RoleName    string `json:"role_name"`
	GroupPath   string `json:"group_path"`
	Effect      string `json:"effect"`
	Conditional bool   `json:"conditional"`
}

type explainRows struct {
	Scoped           bool   `json:"scoped"`
	Visible          bool   `json:"visible"`
	ThroughRole      string `json:"through_role"`
	ThroughGroupPath string `json:"through_group_path"`
}

type explainResponse struct {
	Verdict    string        `json:"verdict"`
	Reason     string        `json:"reason"`
	AnchoredAt string        `json:"anchored_at"`
	Roles      []explainRole `json:"roles"`
	Rules      []explainRule `json:"rules"`
	Rows       explainRows   `json:"rows"`
}

// accessExplain is the dependency bundle for POST /access/explain.
type accessExplain struct {
	db          accessExplainDB
	eng         *permissions.Engine
	schema      ir.Schema
	groupSetFor func(ctx context.Context, u auth.User) (engine.GroupSet, error)
	owner       func(handler string) string
}

// explainMembershipsSQL lists every membership a user holds with the
// role and group it came through.
const explainMembershipsSQL = `
SELECT gr.id::text, gr.name, g.id::text, g.path::text, COALESCE(m.origin, '')
FROM memberships m
JOIN grouproles gr ON gr.id = m.group_role_id
JOIN groups g ON g.id = m.group_id
WHERE m.user_id = $1::uuid
ORDER BY g.path, gr.name
`

// The Visible set comes from groupSetForUser — the same code
// groupResolver uses — asked for the explained user, not the caller.

// explainGroupPath looks up a group's ltree path.
func explainGroupPath(ctx context.Context, db accessExplainDB, groupID string) (string, error) {
	var path string
	err := db.QueryRow(ctx, `SELECT path::text FROM groups WHERE id = $1::uuid`, groupID).Scan(&path)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", explainErrGroupUnknown
	}
	if err != nil {
		return "", err
	}
	return path, nil
}

// explainErrGroupUnknown marks an unknown group_id.
var explainErrGroupUnknown = errors.New("unknown group")

// explainUserDisabled reports whether userID is a disabled account
// and whether the user exists at all.
func explainUserDisabled(ctx context.Context, db accessExplainDB, userID string) (disabled bool, exists bool, err error) {
	var version int
	var d bool
	err = db.QueryRow(ctx, accountStateSQL, userID).Scan(&version, &d)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return d, true, nil
}

// explainReaches reports whether a membership at groupPath
// contributes rules to a question anchored at anchoredAt — the same
// reach rule resolvePermissionsSQL applies: the membership's group
// is an ancestor of (or equal to) the anchor, or it is the root
// "system" group. An empty anchor reaches every membership.
func explainReaches(groupPath, anchoredAt string) bool {
	if anchoredAt == "" {
		return true
	}
	if groupPath == rootGroupPath {
		return true
	}
	return groupPath == anchoredAt || strings.HasPrefix(anchoredAt, groupPath+".")
}

// explainRules runs the engine's rule query with the role and group
// columns, for the explained user at the anchor.
func explainRules(ctx context.Context, db accessExplainDB, userID, resource, action, anchoredAt string) ([]explainRule, error) {
	rows, err := db.Query(ctx, resolvePermissionsSQL, userID, resource, action, anchoredAt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []explainRule
	for rows.Next() {
		var (
			effect     string
			conditions []byte
			depth      int32
			roleID     string
			roleName   string
			groupID    string
			groupPath  string
		)
		if err := rows.Scan(&effect, &conditions, &depth, &roleID, &roleName, &groupID, &groupPath); err != nil {
			return nil, err
		}
		_ = depth
		_ = groupID
		out = append(out, explainRule{
			RoleID:      roleID,
			RoleName:    roleName,
			GroupPath:   groupPath,
			Effect:      effect,
			Conditional: len(conditions) > 0 && string(conditions) != "null",
		})
	}
	return out, rows.Err()
}

// explainRowsFor reports the row reach for a resource: whether it is
// an @scoped table, whether the group is in the user's Visible set,
// and one membership that makes it visible. The Visible set comes
// from groupSetForUser, the same code groupResolver uses, asked for
// the explained user.
func explainRowsFor(ctx context.Context, x *accessExplain, userID, groupID, groupPath string, roles []explainRole, scoped bool) (explainRows, error) {
	if !scoped {
		return explainRows{Scoped: false, Visible: true}, nil
	}
	set, err := x.groupSetFor(ctx, auth.User{ID: userID, Kind: "human"})
	if err != nil {
		return explainRows{}, err
	}
	for _, gid := range set.Visible {
		if gid == groupID {
			// The membership that makes the group visible is one
			// whose group is an ancestor of (or equal to) the
			// group: Visible expands downward from memberships.
			for _, r := range roles {
				if r.GroupPath == groupPath || strings.HasPrefix(groupPath, r.GroupPath+".") {
					return explainRows{Scoped: true, Visible: true, ThroughRole: r.RoleName, ThroughGroupPath: r.GroupPath}, nil
				}
			}
			return explainRows{Scoped: true, Visible: true}, nil
		}
	}
	return explainRows{Scoped: true, Visible: false}, nil
}

// explainScoped reports whether resource names an @scoped table in
// the schema.
func explainScoped(schema ir.Schema, resource string) bool {
	for _, t := range schema.Tables {
		if strings.ToLower(t.Name) == resource {
			return t.Directives.Scoped
		}
	}
	return false
}

// explainDecide applies the verdict order of step 4: disabled first,
// then an unconditional deny, then no allow, then rows out of reach,
// then depends, otherwise allowed.
func explainDecide(disabled bool, rules []explainRule, scoped, visible bool) (verdict, reason string) {
	if disabled {
		return "no", "account_disabled"
	}
	hasAllow, hasUncondDeny, hasCondDeny := false, false, false
	uncondAllow, condAllow := false, false
	for _, r := range rules {
		switch {
		case r.Effect == "deny" && !r.Conditional:
			hasUncondDeny = true
		case r.Effect == "deny" && r.Conditional:
			hasCondDeny = true
		case r.Effect == "allow":
			hasAllow = true
			if r.Conditional {
				condAllow = true
			} else {
				uncondAllow = true
			}
		}
	}
	if hasUncondDeny {
		return "no", "deny_rule"
	}
	if !hasAllow {
		return "no", "no_rule"
	}
	if scoped && !visible {
		return "no", "rows_out_of_reach"
	}
	if hasCondDeny || (condAllow && !uncondAllow) {
		return "depends", "depends_on_row"
	}
	return "yes", "allowed"
}

// pluginMayAsk reports whether caller, a plugin account, may ask about
// another user's access to a handler it serves: the action is invoke and
// resource is handler:<name>, where the server's plugin registrations name
// caller's account as the handler's owner. The spelling of the name grants
// nothing; an unregistered name, another plugin's handler and the server's
// own omni.* handlers all fail here.
func (x *accessExplain) pluginMayAsk(caller auth.User, resource, action string) bool {
	if caller.ID == "" || caller.Kind != "plugin" || action != "invoke" || x.owner == nil {
		return false
	}
	handler, ok := strings.CutPrefix(resource, "handler:")
	if !ok || handler == "" {
		return false
	}
	return x.owner(handler) == caller.ID
}

// accessExplainHandler serves POST /access/explain {"user_id",
// "resource", "action", "group_id"}. The caller must be the user
// asked about or hold write on memberships at the group's path.
//
// A plugin account that is neither may also ask whether another user may
// invoke a handler the plugin itself serves: the account kind is plugin,
// the action is invoke, and the resource is handler:<name> where the
// server's plugin registrations name the caller's account as the handler's
// owner. That answer carries only verdict, reason and anchored_at; roles
// and rules are empty arrays and rows is the zero value, because the
// plugin has no right to read the user's memberships. The verdict follows
// the same order as any other caller's.
//
// Mounted behind authenticator.Middleware (session or API key; no
// OAuth audience).
func accessExplainHandler(x *accessExplain) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		caller, ok := auth.UserFromContext(req.Context())
		if !ok {
			http.Error(w, `{"error":"not authenticated"}`, http.StatusUnauthorized)
			return
		}
		var body explainRequest
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.UserID == "" || body.Resource == "" || body.Action == "" || body.GroupID == "" {
			http.Error(w, `{"error":"user_id, resource, action and group_id are required"}`, http.StatusBadRequest)
			return
		}
		resource := strings.ToLower(body.Resource)
		action := strings.ToLower(body.Action)
		if !permissions.IsValidAction(action) {
			http.Error(w, fmt.Sprintf(`{"error":"unknown action %q: want one of read, write, delete, subscribe, invoke, transition, assign, change_owner"}`, body.Action), http.StatusBadRequest)
			return
		}
		ctx := req.Context()
		groupPath, err := explainGroupPath(ctx, x.db, body.GroupID)
		if err != nil {
			if errors.Is(err, explainErrGroupUnknown) {
				http.Error(w, `{"error":"unknown group"}`, http.StatusNotFound)
				return
			}
			http.Error(w, `{"error":"group lookup failed"}`, http.StatusInternalServerError)
			return
		}
		disabled, exists, err := explainUserDisabled(ctx, x.db, body.UserID)
		if err != nil {
			http.Error(w, `{"error":"user lookup failed"}`, http.StatusInternalServerError)
			return
		}
		if !exists {
			http.Error(w, `{"error":"unknown user"}`, http.StatusNotFound)
			return
		}
		pluginAsk := false
		if caller.ID != body.UserID {
			allowed, aerr := x.eng.Authorize(ctx, permissions.Request{
				UserID:       caller.ID,
				ResourceType: "memberships",
				Action:       "write",
				TargetPath:   groupPath,
			})
			if aerr != nil || !allowed {
				if !x.pluginMayAsk(caller, resource, action) {
					http.Error(w, `{"error":"you may only explain your own access, or access in a group you manage"}`, http.StatusForbidden)
					return
				}
				pluginAsk = true
			}
		}
		anchoredAt, err := explainAnchoredAt(ctx, writeScope{db: x.db}, body.GroupID, groupPath, resource, action)
		if err != nil {
			http.Error(w, `{"error":"anchor lookup failed"}`, http.StatusInternalServerError)
			return
		}
		var roles []explainRole
		if pluginAsk {
			roles = []explainRole{}
		} else {
			mrows, err := x.db.Query(ctx, explainMembershipsSQL, body.UserID)
			if err != nil {
				http.Error(w, `{"error":"membership lookup failed"}`, http.StatusInternalServerError)
				return
			}
			for mrows.Next() {
				var r explainRole
				if err := mrows.Scan(&r.RoleID, &r.RoleName, &r.GroupID, &r.GroupPath, &r.Origin); err != nil {
					mrows.Close()
					http.Error(w, `{"error":"membership lookup failed"}`, http.StatusInternalServerError)
					return
				}
				r.Reaches = explainReaches(r.GroupPath, anchoredAt)
				roles = append(roles, r)
			}
			mrows.Close()
			if err := mrows.Err(); err != nil {
				http.Error(w, `{"error":"membership lookup failed"}`, http.StatusInternalServerError)
				return
			}
			if roles == nil {
				roles = []explainRole{}
			}
		}
		rules, err := explainRules(ctx, x.db, body.UserID, resource, action, anchoredAt)
		if err != nil {
			http.Error(w, `{"error":"rule lookup failed"}`, http.StatusInternalServerError)
			return
		}
		scoped := false
		rowsInfo := explainRows{}
		if !pluginAsk {
			scoped = explainScoped(x.schema, resource)
			rowsInfo, err = explainRowsFor(ctx, x, body.UserID, body.GroupID, groupPath, roles, scoped)
			if err != nil {
				http.Error(w, `{"error":"visibility lookup failed"}`, http.StatusInternalServerError)
				return
			}
		}
		verdict, reason := explainDecide(disabled, rules, scoped, rowsInfo.Visible)
		if rules == nil || pluginAsk {
			rules = []explainRule{}
		}
		sort.SliceStable(rules, func(i, j int) bool {
			return rules[i].GroupPath > rules[j].GroupPath
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(explainResponse{
			Verdict:    verdict,
			Reason:     reason,
			AnchoredAt: anchoredAt,
			Roles:      roles,
			Rules:      rules,
			Rows:       rowsInfo,
		})
	})
}

// accessExplainFor wires POST /access/explain over the pool and the
// permission engine. The Visible set for the explained user comes
// from groupSetForUser, the same code groupResolver uses.
func accessExplainFor(pool *pgxpool.Pool, eng *permissions.Engine, schema ir.Schema, owner func(handler string) string) *accessExplain {
	return &accessExplain{
		db:     pool,
		eng:    eng,
		schema: schema,
		owner:  owner,
		groupSetFor: func(ctx context.Context, u auth.User) (engine.GroupSet, error) {
			return groupSetForUser(ctx, pool, u)
		},
	}
}
