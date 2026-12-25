package main

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"example.com/omni/internal/auth"
)

// scopeDB answers writeScope's lookups from fixed tables.
type scopeDB struct {
	groupPath      map[string]*string    // groups.id -> path
	groupKind      map[string]string     // groups.id -> kind
	groupKindP     map[string]*string    // groups.id -> kind (nullable)
	personalGroups map[string]bool       // groups.id -> personal
	personal       map[string]bool       // groups.id -> personal
	personalGroup  map[string]bool       // groups.id -> personal
	isPersonal     map[string]bool       // groups.id -> personal
	memberGroup    map[string]string     // memberships.id -> group_id
	roleHolders    map[string]int        // grouproles.id -> rows naming it
	roles          map[string][2]*string // grouproles.id -> (name, group_id)
	permRole       map[string]string     // rolepermissions.id -> group_role_id
	groupColumns   map[string]bool       // table -> carries a group_id column
	rowGroup       map[string]string     // row id -> group_id (generic row anchor)
}

func strp(s string) *string { return &s }

func (d *scopeDB) groupKindOf(id string) string {
	if d.groupKind != nil {
		if k, ok := d.groupKind[id]; ok {
			return k
		}
	}
	if d.groupKindP != nil {
		if k, ok := d.groupKindP[id]; ok && k != nil {
			return *k
		}
	}
	for _, m := range []map[string]bool{d.personalGroups, d.personal, d.personalGroup, d.isPersonal} {
		if m != nil && m[id] {
			return "personal"
		}
	}
	return ""
}

func (d *scopeDB) isPersonalPathAncestor(path string) bool {
	for id, p := range d.groupPath {
		if p == nil {
			continue
		}
		if d.groupKindOf(id) != "personal" {
			continue
		}
		// ancestor or equal
		if *p == path || strings.HasPrefix(path, *p+".") {
			return true
		}
	}
	return false
}

func (d *scopeDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	key := ""
	if len(args) > 0 {
		key = args[0].(string)
	}
	scan := func(f func(dest ...any) error) pgx.Row { return fakeRow{scan: f} }
	switch {
	case strings.Contains(sql, "path::text") && strings.Contains(sql, "kind") && strings.Contains(sql, "FROM groups"):
		return scan(func(dest ...any) error {
			p, ok := d.groupPath[key]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(**string) = p
			k := d.groupKindOf(key)
			if k == "" {
				return pgx.ErrNoRows
			}
			*dest[1].(**string) = strp(k)
			return nil
		})
	case strings.Contains(sql, "kind = 'personal'") && strings.Contains(sql, "path @>"):
		return scan(func(dest ...any) error {
			if len(args) == 0 {
				return pgx.ErrNoRows
			}
			target := fmt.Sprint(args[0])
			if !d.isPersonalPathAncestor(target) {
				return pgx.ErrNoRows
			}
			*dest[0].(*int) = 1
			return nil
		})
	case strings.Contains(sql, "kind") && strings.Contains(sql, "FROM groups") && strings.Contains(sql, "WHERE id"):
		return scan(func(dest ...any) error {
			k := d.groupKindOf(key)
			if k == "" {
				return pgx.ErrNoRows
			}
			*dest[0].(**string) = strp(k)
			return nil
		})
	case strings.Contains(sql, "path::text FROM groups"):
		return scan(func(dest ...any) error {
			p, ok := d.groupPath[key]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(**string) = p
			return nil
		})
	case strings.Contains(sql, "SELECT group_id::text, name FROM grouproles"):
		// The role's own (group_id, name) for checkRoleInOwnGroup.
		return scan(func(dest ...any) error {
			r, ok := d.roles[key]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(**string), *dest[1].(**string) = r[1], r[0]
			return nil
		})
	case strings.Contains(sql, "SELECT group_id::text,") && strings.Contains(sql, "WHERE id"):
		// Current (group_id, role-column) of a membership / signuprule /
		// groupmapping row for checkRoleInOwnGroup.
		return scan(func(dest ...any) error {
			if d.memberGroup != nil {
				if g, ok := d.memberGroup[key]; ok {
					*dest[0].(**string) = strp(g)
					*dest[1].(**string) = nil
					return nil
				}
			}
			return pgx.ErrNoRows
		})
	case strings.Contains(sql, "SELECT (SELECT count(*) FROM memberships"):
		return scan(func(dest ...any) error {
			*dest[0].(*int) = d.roleHolders[key]
			return nil
		})
	case strings.Contains(sql, "FROM memberships"):
		return scan(func(dest ...any) error {
			g, ok := d.memberGroup[key]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(**string) = strp(g)
			return nil
		})
	case strings.Contains(sql, "SELECT name, group_id::text FROM grouproles"):
		return scan(func(dest ...any) error {
			r, ok := d.roles[key]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(**string), *dest[1].(**string) = r[0], r[1]
			return nil
		})
	case strings.Contains(sql, "SELECT group_id::text, name FROM grouproles"):
		return scan(func(dest ...any) error {
			r, ok := d.roles[key]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(**string), *dest[1].(**string) = r[1], r[0]
			return nil
		})
	case strings.Contains(sql, "group_id::text FROM grouproles"):
		return scan(func(dest ...any) error {
			r, ok := d.roles[key]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(**string) = r[1]
			return nil
		})
	case strings.Contains(sql, "FROM rolepermissions"):
		return scan(func(dest ...any) error {
			r, ok := d.permRole[key]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(**string) = strp(r)
			return nil
		})
	case strings.Contains(sql, "group_id::text FROM") && strings.Contains(sql, "WHERE id"):
		return scan(func(dest ...any) error {
			g, ok := d.rowGroup[key]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(**string) = strp(g)
			return nil
		})
	case strings.Contains(sql, "information_schema.columns"):
		return scan(func(dest ...any) error {
			if !d.groupColumns[key] {
				return pgx.ErrNoRows
			}
			*dest[0].(*int) = 1
			return nil
		})
	}
	return scan(func(...any) error { return pgx.ErrNoRows })
}

func testScope() writeScope {
	return writeScope{db: &scopeDB{
		groupPath: map[string]*string{
			"g-root": strp("system"), "g-acme": strp("system.acme"),
			"g-team": strp("system.acme.team"), "g-other": strp("system.other"),
			"g-unplaced": nil,
		},
		groupKind:   map[string]string{},
		memberGroup: map[string]string{"m-1": "g-team"},
		roleHolders: map[string]int{"r-editor": 3},
		roles: map[string][2]*string{
			"r-admin":  {strp("system_admin"), strp("g-root")},
			"r-editor": {strp("editor"), strp("g-acme")},
			"r-root":   {strp("rootrole"), strp("g-root")},
			"r-other":  {strp("otherrole"), strp("g-other")},
		},
		permRole: map[string]string{"p-1": "r-editor"},
	}}
}

func TestWriteScopeTargetPaths(t *testing.T) {
	s := testScope()
	ctx := context.Background()
	cases := []struct {
		why    string
		table  string
		id     any
		values map[string]any
		want   []string
	}{
		{"an API key for anyone is a root decision", "apikeys", nil, map[string]any{"user_id": "u"}, []string{"system"}},
		{"changing a user's email is a root decision", "users", "u-1", map[string]any{"email": "x@y"}, []string{"system"}},
		{"a membership anchors at its group", "memberships", nil, map[string]any{"group_id": "g-team"}, []string{"system.acme.team"}},
		{"moving a membership needs both groups", "memberships", "m-1", map[string]any{"group_id": "g-other"}, []string{"system.acme.team", "system.other"}},
		{"deleting a membership needs its group", "memberships", "m-1", nil, []string{"system.acme.team"}},
		{"a global signup rule is a root decision", "signuprules", nil, map[string]any{"domain": "*"}, []string{"system"}},
		{"a role permission anchors at its role's group", "rolepermissions", "p-1", nil, []string{"system.acme"}},
		{"a membership in an unplaced group anchors at the root", "memberships", nil, map[string]any{"group_id": "g-unplaced"}, []string{"system"}},
		{"placing a group needs its new parent", "groups", "g-unplaced", map[string]any{"path": "system.acme.new"}, []string{"system.acme"}},
		{"re-parenting a group needs both places", "groups", "g-team", map[string]any{"path": "system.other.team"}, []string{"system.acme.team", "system.other"}},
		{"a new top-level tree is a root decision", "groups", nil, map[string]any{"path": "neworg"}, []string{"system"}},
		{"an unplaced new group is not anchored yet", "groups", nil, map[string]any{"name": "x"}, nil},
		{"a create naming no group is not anchored", "tickets", nil, map[string]any{}, nil},
	}
	for _, c := range cases {
		got, err := s.TargetPaths(ctx, c.table, c.id, c.values)
		if err != nil {
			t.Errorf("%s: %v", c.why, err)
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: paths = %v, want %v", c.why, got, c.want)
		}
	}
}

// A caller bound to a group acts only inside it: the permission engine's
// bound check applies to a write only when the write is authorized at the
// row's group, so a bound caller's write that names a group is anchored at
// it when the table carries a group_id column, even when the table is
// outside the fixed switch. A create naming no group is left to the table-
// level check: the scoped fill that runs afterwards can only fill the
// caller's bound group or refuse. Every caller is now anchored at the
// row's group when the table carries a group_id column, so an unbound
// caller's write is anchored too; only a create naming no group keeps the
// table-level check alone (the scoped fill picks the caller's own group).
func TestWriteScopeAnchorsBoundCallerWrites(t *testing.T) {
	s := testScope()
	sc := s.db.(*scopeDB)
	sc.groupColumns = map[string]bool{"tickets": true}
	sc.rowGroup = map[string]string{"t-acme": "g-acme", "t-other": "g-other"}
	boundCtx := auth.WithUser(context.Background(), auth.User{ID: "u-1", GroupBound: "system.acme"})

	cases := []struct {
		why    string
		ctx    context.Context
		table  string
		id     any
		values map[string]any
		want   []string
	}{
		{"a bound update anchors at the row's group", boundCtx, "tickets", "t-other", map[string]any{"status": "x"}, []string{"system.other"}},
		{"a bound delete anchors at the row's group", boundCtx, "tickets", "t-acme", nil, []string{"system.acme"}},
		{"a bound create anchors at the requested group", boundCtx, "tickets", nil, map[string]any{"group_id": "g-team"}, []string{"system.acme.team"}},
		{"a bound create naming no group is left to the scoped fill", boundCtx, "tickets", nil, map[string]any{"name": "x"}, nil},
		{"an unbound caller's write anchors at the row's group", context.Background(), "tickets", "t-other", map[string]any{"status": "x"}, []string{"system.other"}},
		{"a table without a group_id column is not anchored", boundCtx, "profiles", "p-1", nil, nil},
		// A missing stored row adds no anchor (Epic 1187.2): update and
		// delete of a nonexistent id go to the table-level check, not
		// root. An existing row in B still anchors at B's path.
		{"update of a missing id on a group-column table adds no anchor", boundCtx, "tickets", "no-such-id", map[string]any{"status": "x"}, nil},
		{"delete of a missing id on a group-column table adds no anchor", boundCtx, "tickets", "no-such-id", nil, nil},
		{"an existing row in B still anchors at B's path", boundCtx, "tickets", "t-other", map[string]any{"status": "x"}, []string{"system.other"}},
		{"update of a missing id naming a group anchors only at the named group", boundCtx, "tickets", "no-such-id", map[string]any{"group_id": "g-team"}, []string{"system.acme.team"}},
	}
	for _, c := range cases {
		got, err := s.TargetPaths(c.ctx, c.table, c.id, c.values)
		if err != nil {
			t.Errorf("%s: %v", c.why, err)
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: paths = %v, want %v", c.why, got, c.want)
		}
	}
}

// Regression: the operator gate matched the role by name, so a subgroup
// admin could create a "system_admin" role in their own group and pass it.
func TestWriteScopeReservesSystemAdminRole(t *testing.T) {
	s := testScope()
	ctx := context.Background()
	if _, err := s.TargetPaths(ctx, "grouproles", nil, map[string]any{"name": "system_admin", "group_id": "g-acme"}); err == nil {
		t.Error("a system_admin role outside the root group must be refused")
	}
	if _, err := s.TargetPaths(ctx, "grouproles", "r-editor", map[string]any{"name": "system_admin"}); err == nil {
		t.Error("renaming a subgroup role to system_admin must be refused")
	}
	if _, err := s.TargetPaths(ctx, "grouproles", "r-admin", map[string]any{"group_id": "g-acme"}); err == nil {
		t.Error("moving the system_admin role out of the root group must be refused")
	}
	if _, err := s.TargetPaths(ctx, "grouproles", nil, map[string]any{"name": "system_admin", "group_id": "g-root"}); err != nil {
		t.Errorf("system_admin in the root group: %v", err)
	}
}

// Plugins authorize through the same TargetPaths as humans: identity tables
// anchor at the root group for every caller, so the auth plugin's writes
// need a root-held grant like anyone else.
func TestWriteScopeAnchorsIdentityTablesForEveryCaller(t *testing.T) {
	s := testScope()
	ctx := context.Background()
	for _, table := range []string{"users", "apikeys", "oauthidentities", "plugins", "auditevents"} {
		paths, err := s.TargetPaths(ctx, table, nil, map[string]any{})
		if err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		if len(paths) != 1 || paths[0] != rootGroupPath {
			t.Errorf("%s paths = %v, want [system]", table, paths)
		}
	}
}

func TestWriteScopePersonalClosure(t *testing.T) {
	s := testScope()
	sc := s.db.(*scopeDB)
	sc.groupPath["g-personal"] = strp("system.acme.personal")
	sc.groupKind["g-personal"] = "personal"
	ctx := context.Background()

	refused := []struct {
		table  string
		id     any
		values map[string]any
	}{
		{"memberships", nil, map[string]any{"group_id": "g-personal"}},
		{"memberships", "m-1", map[string]any{"group_id": "g-personal"}},
		{"grouproles", nil, map[string]any{"name": "x", "group_id": "g-personal"}},
		{"groups", nil, map[string]any{"path": "system.acme.personal.child"}},
		{"groups", "g-team", map[string]any{"path": "system.acme.personal.team"}},
		{"groups", "g-personal", map[string]any{"path": "system.other.x"}},
		{"groups", nil, map[string]any{"kind": "personal"}},
		{"groups", nil, map[string]any{"owner_user_id": "u-1"}},
		{"groups", nil, map[string]any{"org_id": "g-acme"}},
		{"users", "u-1", map[string]any{"billing_group_id": "g-personal"}},
	}
	for _, c := range refused {
		if _, err := s.TargetPaths(ctx, c.table, c.id, c.values); err == nil {
			t.Errorf("expected refusal: %s %v %v", c.table, c.id, c.values)
		}
	}

	allowed := []struct {
		table  string
		id     any
		values map[string]any
	}{
		{"groups", nil, map[string]any{"path": "system.acme.new"}},
		{"users", "u-1", map[string]any{"billing_group_id": "g-acme"}},
	}
	for _, c := range allowed {
		if _, err := s.TargetPaths(ctx, c.table, c.id, c.values); err != nil {
			t.Errorf("unexpected refusal: %s %v %v: %v", c.table, c.id, c.values, err)
		}
	}
}

// TestWriteScopeRoleMustBeInOwnGroup pins the role-group invariant at
// the GraphQL layer: a membership, sign-up rule or group mapping whose
// role is defined in another group is refused naming the role and both
// groups, while a role from the row's own group passes. Moving a role
// that rows hold is refused with the count; a role nothing names moves.
func TestWriteScopeRoleMustBeInOwnGroup(t *testing.T) {
	s := testScope()
	ctx := context.Background()
	// The fixture's editor role lives in g-acme (system.acme).
	for _, c := range []struct {
		why    string
		table  string
		values map[string]any
	}{
		{"a membership in a child group", "memberships", map[string]any{"group_id": "g-team", "group_role_id": "r-editor"}},
		{"a membership in a sibling group", "memberships", map[string]any{"group_id": "g-other", "group_role_id": "r-editor"}},
		{"a membership in the root group", "memberships", map[string]any{"group_id": "g-root", "group_role_id": "r-editor"}},
		{"a sign-up rule naming another group's role", "signuprules", map[string]any{"group_id": "g-team", "role_id": "r-editor"}},
		{"a group mapping naming another group's role", "groupmappings", map[string]any{"group_id": "g-other", "group_role_id": "r-editor"}},
	} {
		_, err := s.TargetPaths(ctx, c.table, nil, c.values)
		if err == nil {
			t.Errorf("%s: %s %v accepted", c.why, c.table, c.values)
			continue
		}
		if !strings.Contains(err.Error(), `"editor" is defined in group system.acme, not in`) {
			t.Errorf("%s: error %q does not name the role and both groups", c.why, err)
		}
		if !strings.Contains(err.Error(), c.table) {
			t.Errorf("%s: error %q does not name the table", c.why, err)
		}
	}
	// The row's own group accepts the role; a sign-up rule with no role
	// (or no group) has nothing to pair.
	for _, c := range []struct {
		table  string
		values map[string]any
	}{
		{"memberships", map[string]any{"group_id": "g-acme", "group_role_id": "r-editor"}},
		{"signuprules", map[string]any{"group_id": "g-acme", "role_id": "r-editor"}},
		{"groupmappings", map[string]any{"group_id": "g-acme", "group_role_id": "r-editor"}},
		{"signuprules", map[string]any{"group_id": "g-acme"}},
		{"signuprules", map[string]any{"role_id": "r-editor"}},
	} {
		if _, err := s.TargetPaths(ctx, c.table, nil, c.values); err != nil {
			t.Errorf("%s %v refused: %v", c.table, c.values, err)
		}
	}
	// Moving a held role is refused with the count; an unheld role moves.
	if _, err := s.TargetPaths(ctx, "grouproles", "r-editor", map[string]any{"group_id": "g-other"}); err == nil ||
		!strings.Contains(err.Error(), "3 row(s)") {
		t.Errorf("moving a held role: %v, want refusal naming 3 row(s)", err)
	}
	if _, err := s.TargetPaths(ctx, "grouproles", "r-other", map[string]any{"group_id": "g-acme"}); err != nil {
		t.Errorf("moving an unheld role refused: %v", err)
	}
}

// TestAppServerColumnsRefused pins the web app tables' server columns: a
// GraphQL create or update that sets WebApps.live_version_id or
// WebAppVersions.published_at is refused — the publish route writes them
// through SQL underneath GraphQL, which never passes this gate. The
// engine's write hook calls TargetPaths and a refused write surfaces the
// error, so pinning TargetPaths pins the refusal. Ordinary writes to the
// three tables still anchor at the row's group.
func TestAppServerColumnsRefused(t *testing.T) {
	s := testScope()
	ctx := context.Background()
	refused := []struct {
		table  string
		id     any
		values map[string]any
	}{
		{"webapps", nil, map[string]any{"group_id": "g-acme", "live_version_id": "v-1"}},
		{"webapps", "w-1", map[string]any{"live_version_id": "v-1"}},
		{"webappversions", nil, map[string]any{"group_id": "g-acme", "published_at": "2026-01-01T00:00:00Z"}},
		{"webappversions", "v-1", map[string]any{"published_at": "2026-01-01T00:00:00Z"}},
	}
	for _, c := range refused {
		if _, err := s.TargetPaths(ctx, c.table, c.id, c.values); err == nil {
			t.Errorf("%s %v %v: setting a server column must be refused", c.table, c.id, c.values)
		}
	}
	allowed := []struct {
		table  string
		values map[string]any
		want   []string
	}{
		{"webapps", map[string]any{"group_id": "g-acme"}, []string{"system.acme"}},
		{"webappversions", map[string]any{"group_id": "g-team"}, []string{"system.acme.team"}},
		{"webappfiles", map[string]any{"group_id": "g-team", "version_id": "v-1"}, []string{"system.acme.team"}},
	}
	for _, c := range allowed {
		paths, err := s.TargetPaths(ctx, c.table, nil, c.values)
		if err != nil {
			t.Errorf("%s %v: %v", c.table, c.values, err)
			continue
		}
		if !reflect.DeepEqual(paths, c.want) {
			t.Errorf("%s %v: paths = %v, want %v", c.table, c.values, paths, c.want)
		}
	}
}
