package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// rootGroupPath is the ltree path of the "system" group bootstrap seeds
// (gen/bootstrap). Membership there is the root of trust: its grants reach
// every group (resolvePermissionsSQL), and the operator gate requires it.
const rootGroupPath = "system"

// identityTables decide who someone is and what they may do. Writes to them
// are row-anchored for every caller (TargetPaths); plugins authorize like
// humans, through the engine — there is no plugin bypass.
var identityTables = map[string]bool{
	"users": true, "apikeys": true, "oauthidentities": true,
	"memberships": true, "grouproles": true, "rolepermissions": true,
	"signuprules": true, "groups": true, "plans": true,
	"plugins": true, "auditevents": true,
}

// rootAnchoredTables have no group of their own, so a write to them needs a
// grant in the root group. Writing any of them is enough to become someone
// else: an email change, an API key, or an OAuth link for any user.
var rootAnchoredTables = map[string]bool{
	"users": true, "apikeys": true, "oauthidentities": true,
	"plans": true, "plugins": true, "auditevents": true,
}

// reservedRoleName is the operator role. The schema gate grants it only in
// the root group, and a role of that name elsewhere is refused outright so
// it can never look like an operator grant.
const reservedRoleName = "system_admin"

// writeScope implements engine.WriteScope over Postgres.
//
// **invariant:** a write to an identity table is authorized at the
// group it lands in (or the root group for unanchored tables), never merely
// by a grant held somewhere. Plugins authorize like humans.
//
// Both gates read the tree the same way: the permission resolver walks
// up (a grant held on an ancestor group reaches the anchored target —
// e.g. a grant on acme authorizes a write anchored at acme.sales)
// while the row-visibility resolver (groupResolver in main.go) expands
// down (a membership in acme makes acme.sales rows visible). No change
// was needed here for the subtree rule: writes were already anchored
// at the row's group with ancestor grants applying, and visibility now
// agrees with that instead of requiring an exact membership match.
type writeScope struct {
	db interface {
		QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	}
}

func (s writeScope) TargetPaths(ctx context.Context, table string, id any, values map[string]any) ([]string, error) {
	switch {
	case rootAnchoredTables[table]:
		if table == "users" {
			if v, ok := values["billing_group_id"]; ok && v != nil {
				if s.isPersonalGroup(ctx, fmt.Sprint(v)) {
					return nil, fmt.Errorf("users: billing_group_id cannot name a personal group")
				}
			}
		}
		return []string{rootGroupPath}, nil
	case table == "webapps" || table == "webappversions" || table == "webappfiles":
		// Web app tables anchor at the row's group like the other
		// group-anchored tables: a grant held in that group or an
		// ancestor reaches the write. live_version_id (WebApps) and
		// published_at (WebAppVersions) are server columns — only the
		// publish route writes them — so a client that sets either is
		// refused before the anchor is resolved.
		if err := rejectAppServerColumns(table, values); err != nil {
			return nil, err
		}
		return s.groupColumnPaths(ctx, table, id, values)
	case table == "memberships":
		if err := s.checkRoleInOwnGroup(ctx, table, id, values, "group_role_id"); err != nil {
			return nil, err
		}
		return s.groupColumnPaths(ctx, table, id, values)
	case table == "signuprules":
		if err := s.checkRoleInOwnGroup(ctx, table, id, values, "role_id"); err != nil {
			return nil, err
		}
		return s.groupColumnPaths(ctx, table, id, values)
	case table == "groupmappings":
		if err := s.checkRoleInOwnGroup(ctx, table, id, values, "group_role_id"); err != nil {
			return nil, err
		}
		return s.groupColumnPaths(ctx, table, id, values)
	case table == "accessrequests":
		// AccessRequests anchors at the row's group like Memberships:
		// the anchor's group_id routes the request, so a Sales admin
		// sees Sales requests and a root admin sees system requests.
		// Table arrives lower-cased (the engine lower-cases before the
		// call); the view answers the anchor lookup either way.
		return s.groupColumnPaths(ctx, table, id, values)
	case table == "grouproles":
		if err := s.checkReservedRole(ctx, id, values); err != nil {
			return nil, err
		}
		if err := s.checkRoleMove(ctx, id, values); err != nil {
			return nil, err
		}
		if err := rejectServerColumns(values); err != nil {
			return nil, err
		}
		return s.groupColumnPaths(ctx, table, id, values)
	case table == "rolepermissions":
		return s.rolePermissionPaths(ctx, id, values)
	case table == "groups":
		for _, col := range []string{"owner_user_id", "org_id"} {
			if v, ok := values[col]; ok && v != nil && fmt.Sprint(v) != "" {
				return nil, fmt.Errorf("groups: %s is server-written and cannot be set by clients", col)
			}
		}
		if v, ok := values["kind"]; ok && v != nil && fmt.Sprint(v) == "personal" {
			return nil, fmt.Errorf("groups: kind is server-written and cannot be set to personal by clients")
		}
		if id != nil {
			var curKind *string
			_ = s.db.QueryRow(ctx,
				`SELECT kind FROM groups WHERE id = $1::uuid`, fmt.Sprint(id)).Scan(&curKind)
			if curKind != nil && *curKind == "personal" {
				if p := stringOrNil(values["path"]); p != nil {
					return nil, fmt.Errorf("groups: a personal group cannot be moved")
				}
			}
		}
		if p := stringOrNil(values["path"]); p != nil && *p != "" {
			if s.hasPersonalAncestor(ctx, *p) {
				return nil, fmt.Errorf("groups: a group cannot be placed at or under a personal group")
			}
		}
		return s.groupPaths(ctx, id, values)
	}
	// A write that names a group — the row's own group on update or
	// delete, a requested group_id on create — is anchored at that
	// group for every caller when the table carries a group_id column:
	// only a grant held in the row's group, in a group above it, or in
	// the root group allows the write. The permission engine's bound
	// check also applies to a bound caller only when the write is
	// authorized at the row's group, so anchoring here is what keeps a
	// bound caller inside its bound. Permission hooks run before the
	// scoped hooks, so a create naming no group is left to the
	// table-level check: the scoped fill that runs afterwards can only
	// fill the caller's own group or refuse.
	gid, _ := values["group_id"].(string)
	if id != nil || gid != "" {
		has, err := s.hasGroupColumn(ctx, table)
		if err != nil {
			return nil, err
		}
		if has {
			return s.groupColumnPaths(ctx, table, id, values)
		}
	}
	return nil, nil
}

// hasGroupColumn reports whether the table carries a group_id column, so a
// bound caller's write to it can be anchored at the row's group. One indexed
// read per write; the answer cannot change under a running server without a
// schema reload. A database error is returned so the write is refused.
func (s writeScope) hasGroupColumn(ctx context.Context, table string) (bool, error) {
	var one int
	err := s.db.QueryRow(ctx,
		`SELECT 1 FROM information_schema.columns WHERE table_name = $1 AND column_name = 'group_id' LIMIT 1`,
		table).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// groupColumnPaths anchors a row by its group_id: the existing row's group
// on update or delete, and the requested group when the write sets one. A
// missing stored row adds no anchor (the table-level check decides), while
// a NULL group on a stored row (a global signup rule) anchors at the root.
func (s writeScope) groupColumnPaths(ctx context.Context, table string, id any, values map[string]any) ([]string, error) {
	if table == "memberships" || table == "grouproles" {
		if id != nil {
			var g *string
			if err := s.db.QueryRow(ctx,
				fmt.Sprintf(`SELECT group_id::text FROM %s WHERE id = $1::uuid`, table),
				fmt.Sprint(id)).Scan(&g); err == nil && g != nil && *g != "" {
				if s.isPersonalGroup(ctx, *g) {
					return nil, fmt.Errorf("%s: a personal group cannot hold memberships or roles", table)
				}
			}
		}
		if v, ok := values["group_id"]; ok && v != nil {
			if s.isPersonalGroup(ctx, fmt.Sprint(v)) {
				return nil, fmt.Errorf("%s: a personal group cannot hold memberships or roles", table)
			}
		}
	}
	var groups []*string
	if id != nil {
		// table comes from the switch above or the bound-caller branch,
		// never from a request.
		var g *string
		err := s.db.QueryRow(ctx,
			fmt.Sprintf(`SELECT group_id::text FROM %s WHERE id = $1::uuid`, table),
			fmt.Sprint(id)).Scan(&g)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("anchor %s write: %w", table, err)
		}
		// A missing stored row adds no anchor: the write goes to the
		// table-level check, exactly as an id that does not exist should.
		// Anchoring at root (via a nil group) would leak existence to a
		// caller whose grant is only in a sibling group.
		if err == nil {
			groups = append(groups, g)
		}
	}
	if v, ok := values["group_id"]; ok {
		groups = append(groups, stringOrNil(v))
	} else if id == nil {
		groups = append(groups, nil) // created with no group: global
	}
	return s.pathsOf(ctx, groups)
}

// rolePermissionPaths anchors a permission at the group its role lives in.
func (s writeScope) rolePermissionPaths(ctx context.Context, id any, values map[string]any) ([]string, error) {
	var roles []*string
	if id != nil {
		var r *string
		if err := s.db.QueryRow(ctx,
			`SELECT group_role_id::text FROM rolepermissions WHERE id = $1::uuid`,
			fmt.Sprint(id)).Scan(&r); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("anchor rolepermissions write: %w", err)
		}
		roles = append(roles, r)
	}
	if v, ok := values["group_role_id"]; ok {
		roles = append(roles, stringOrNil(v))
	}
	var groups []*string
	for _, r := range roles {
		if r == nil {
			groups = append(groups, nil)
			continue
		}
		var g *string
		if err := s.db.QueryRow(ctx,
			`SELECT group_id::text FROM grouproles WHERE id = $1::uuid`, *r).Scan(&g); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("anchor rolepermissions write: %w", err)
		}
		groups = append(groups, g)
	}
	return s.pathsOf(ctx, groups)
}

// groupPaths anchors a group by where it sits now and where it is going: an
// update or delete needs a grant covering the group itself, and setting a
// path needs one covering the new parent. A group with no path yet (garnish
// creates first and places second) is anchored only once it is placed.
func (s writeScope) groupPaths(ctx context.Context, id any, values map[string]any) ([]string, error) {
	var paths []string
	if id != nil {
		var cur *string
		if err := s.db.QueryRow(ctx,
			`SELECT path::text FROM groups WHERE id = $1::uuid`, fmt.Sprint(id)).Scan(&cur); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("anchor groups write: %w", err)
		}
		if cur != nil && *cur != "" {
			paths = append(paths, *cur)
		}
	}
	if p := stringOrNil(values["path"]); p != nil && *p != "" {
		paths = append(paths, parentPath(*p))
	}
	return paths, nil
}

// rejectServerColumns refuses a client write that sets the GroupRoles
// columns only the server writes: template (the "<plugin>/<name>" tag
// the module-enable sync stamps) and origin (the AccessRequests ticket
// that created an exception role). Both are display and sync metadata;
// the engine ignores them, and forging them would fake a template's
// provenance or an exception's ticket. The server writes them through
// SQL underneath GraphQL, which never passes this gate.
func rejectServerColumns(values map[string]any) error {
	for _, col := range []string{"template", "origin"} {
		if v, ok := values[col]; ok && v != nil && fmt.Sprint(v) != "" {
			return fmt.Errorf("grouproles: %s is server-written and cannot be set by clients", col)
		}
	}
	return nil
}

// rejectAppServerColumns refuses a client write that sets a web app
// table's server-written columns: WebApps.live_version_id (the version
// the publish route put live) and WebAppVersions.published_at (the
// timestamp the publish route stamps). Both describe the publish
// transition, and the publish route writes them through SQL underneath
// GraphQL, which never passes this gate.
func rejectAppServerColumns(table string, values map[string]any) error {
	var cols []string
	switch table {
	case "webapps":
		cols = []string{"live_version_id"}
	case "webappversions":
		cols = []string{"published_at"}
	}
	for _, col := range cols {
		if v, ok := values[col]; ok && v != nil && fmt.Sprint(v) != "" {
			return fmt.Errorf("%s: %s is server-written and cannot be set by clients", table, col)
		}
	}
	return nil
}

// checkReservedRole refuses a system_admin role outside the root group.
func (s writeScope) checkReservedRole(ctx context.Context, id any, values map[string]any) error {
	name, group := stringOrNil(values["name"]), stringOrNil(values["group_id"])
	if id != nil && (name == nil || group == nil) {
		var curName, curGroup *string
		if err := s.db.QueryRow(ctx,
			`SELECT name, group_id::text FROM grouproles WHERE id = $1::uuid`,
			fmt.Sprint(id)).Scan(&curName, &curGroup); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("check grouproles write: %w", err)
		}
		if name == nil {
			name = curName
		}
		if group == nil {
			group = curGroup
		}
	}
	if name == nil || *name != reservedRoleName {
		return nil
	}
	paths, err := s.pathsOf(ctx, []*string{group})
	if err != nil {
		return err
	}
	if len(paths) != 1 || paths[0] != rootGroupPath {
		return fmt.Errorf("the %s role exists only in the root group", reservedRoleName)
	}
	return nil
}

// checkRoleInOwnGroup refuses a membership, sign-up rule or group
// mapping whose role is defined in another group than the row's
// group_id. The message is a plain sentence naming the role and both
// groups, e.g. `memberships: role "editor" is defined in group acme,
// not in acme.sales`. A row naming no role, or (for a sign-up rule) no
// group, has nothing to pair and passes; a role that does not exist is
// left to the foreign key. The boot-installed trigger enforces the same
// invariant on every non-GraphQL write path.
func (s writeScope) checkRoleInOwnGroup(ctx context.Context, table string, id any, values map[string]any, roleCol string) error {
	roleID := stringOrNil(values[roleCol])
	groupID := stringOrNil(values["group_id"])
	if id != nil {
		var curGroup, curRole *string
		// The row's current pairing is the fallback for a column the
		// update does not set.
		q := fmt.Sprintf(`SELECT group_id::text, %s::text FROM %s WHERE id = $1::uuid`, roleCol, table)
		if err := s.db.QueryRow(ctx, q, fmt.Sprint(id)).Scan(&curGroup, &curRole); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("check %s role group: %w", table, err)
		}
		if groupID == nil {
			groupID = curGroup
		}
		if roleID == nil {
			roleID = curRole
		}
	}
	if roleID == nil || *roleID == "" || groupID == nil || *groupID == "" {
		return nil
	}
	var roleGroupID, roleName *string
	if err := s.db.QueryRow(ctx,
		`SELECT group_id::text, name FROM grouproles WHERE id = $1::uuid`, *roleID).Scan(&roleGroupID, &roleName); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("check %s role group: %w", table, err)
	}
	if roleGroupID == nil || *roleGroupID == *groupID {
		return nil
	}
	paths, err := s.pathsOf(ctx, []*string{roleGroupID, groupID})
	if err != nil {
		return err
	}
	rolePath, rowPath := paths[0], paths[1]
	name := ""
	if roleName != nil {
		name = *roleName
	}
	return fmt.Errorf(`%s: role "%s" is defined in group %s, not in %s`, table, name, rolePath, rowPath)
}

// checkRoleMove refuses moving a role to another group while any
// membership, sign-up rule or group mapping names it, saying how many
// rows hold it. The boot-installed trigger enforces the same rule on
// direct SQL writes.
func (s writeScope) checkRoleMove(ctx context.Context, id any, values map[string]any) error {
	if id == nil {
		return nil
	}
	groupID := stringOrNil(values["group_id"])
	if groupID == nil || *groupID == "" {
		return nil
	}
	var curGroup *string
	if err := s.db.QueryRow(ctx,
		`SELECT group_id::text FROM grouproles WHERE id = $1::uuid`, fmt.Sprint(id)).Scan(&curGroup); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("check grouproles move: %w", err)
	}
	if curGroup == nil || *curGroup == *groupID {
		return nil
	}
	var n int
	if err := s.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM memberships WHERE group_role_id = $1::uuid)
		+ (SELECT count(*) FROM signuprules WHERE role_id = $1::uuid)
		+ (SELECT count(*) FROM groupmappings WHERE group_role_id = $1::uuid)`, fmt.Sprint(id)).Scan(&n); err != nil {
		return fmt.Errorf("check grouproles move: %w", err)
	}
	if n > 0 {
		return fmt.Errorf("grouproles: cannot move this role while %d row(s) hold it", n)
	}
	return nil
}

// isPersonalGroup reports whether groupID names a personal group.
func (s writeScope) isPersonalGroup(ctx context.Context, groupID string) bool {
	if groupID == "" {
		return false
	}
	var kind *string
	if err := s.db.QueryRow(ctx,
		`SELECT kind FROM groups WHERE id = $1::uuid`, groupID).Scan(&kind); err == nil {
		return kind != nil && *kind == "personal"
	}
	return false
}

// hasPersonalAncestor reports whether path sits at or under any personal group.
func (s writeScope) hasPersonalAncestor(ctx context.Context, path string) bool {
	if path == "" {
		return false
	}
	var one int
	if err := s.db.QueryRow(ctx,
		`SELECT 1 FROM groups WHERE kind = 'personal' AND path @> $1::ltree LIMIT 1`, path).Scan(&one); err == nil {
		return true
	}
	return false
}

// pathsOf resolves group ids to their paths. A nil id, or a group with no
// path, anchors at the root: neither has a place in the tree a subgroup
// grant could cover.
func (s writeScope) pathsOf(ctx context.Context, groups []*string) ([]string, error) {
	var paths []string
	for _, g := range groups {
		if g == nil || *g == "" {
			paths = append(paths, rootGroupPath)
			continue
		}
		var p *string
		if err := s.db.QueryRow(ctx,
			`SELECT path::text FROM groups WHERE id = $1::uuid`, *g).Scan(&p); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, fmt.Errorf("unknown group %s", *g)
			}
			return nil, fmt.Errorf("resolve group path: %w", err)
		}
		if p == nil || *p == "" {
			paths = append(paths, rootGroupPath)
			continue
		}
		paths = append(paths, *p)
	}
	return paths, nil
}

// explainAnchoredAt returns the target path POST /access/explain
// authorizes a request for (resource, action) at for a row in groupID,
// or "" when the question is authorized anywhere. It derives the
// answer from TargetPaths — the same classification the write gate
// uses — so the two cannot drift: reads, subscribes and invokes
// never anchor; a write anchors only where TargetPaths names a path
// for a row in the group. The schema and shared-filter
// pseudo-resources anchor at the group like their write gates do.
func explainAnchoredAt(ctx context.Context, s writeScope, groupID, groupPath, resource, action string) (string, error) {
	switch action {
	case "read", "subscribe", "invoke":
		return "", nil
	case "transition", "assign", "change_owner":
		// Ticket actions authorize at the ticket's group.
		return groupPath, nil
	case "write":
		switch resource {
		case "schema", "sharedfilters":
			return groupPath, nil
		}
	}
	if groupID == "" {
		return "", nil
	}
	// The write gate calls TargetPaths with the row's group_id;
	// explain has only the group, so it names that group and reads
	// the classification off the result: a root-anchored table
	// answers rootGroupPath, a group-anchored table answers the
	// group's own path, and an unanchored table answers empty.
	// Some tables refuse on a create that names no row (grouproles
	// checks, groups checks); those refusals mean "not anchored
	// here", not an error for the explain answer.
	paths, err := s.TargetPaths(ctx, resource, nil, map[string]any{"group_id": groupID})
	if err != nil {
		// A personal group named in group_id is refused by
		// TargetPaths for memberships/grouproles: the explain
		// question still has an anchor, the group itself.
		if strings.Contains(err.Error(), "personal group") {
			return groupPath, nil
		}
		return "", err
	}
	if len(paths) == 0 {
		return "", nil
	}
	return paths[0], nil
}

// parentPath is the ltree parent of p; a top-level path's parent is the
// root group, since only the root may create a new tree.
func parentPath(p string) string {
	i := strings.LastIndex(p, ".")
	if i < 0 {
		return rootGroupPath
	}
	return p[:i]
}

func stringOrNil(v any) *string {
	if v == nil {
		return nil
	}
	s := fmt.Sprint(v)
	return &s
}
