package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/migration"
	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/permissions"
	"example.com/omni/internal/schemaops"
)

// schemaServer backs the /schema/{plan,apply,describe} endpoints — the in-server
// replacement for the codegen-migrate CLI. An operator/control-plane POSTs
// DSL: plan returns the migration that would run; apply runs it, records a new
// schema_versions row, and hot-reloads the live engine so the new schema
// serves immediately — no restart.
//
// DDL runs as the codegen-migrator role (the separate ddl pool), so the
// privilege boundary stays at the database even though it's one binary. The
// endpoints accept a bearer from any user holding the system_admin role
// (or, for a group fragment, a member with schema write on that group).
type schemaServer struct {
	ddl  *pgxpool.Pool
	gate adminGate
	// reload swaps the live engine's schema after a successful apply (set to
	// engine.Reload). Nil leaves apply→restart behaviour: the row is recorded
	// and the next boot picks it up.
	reload func(ir.Schema) error
	// policy is the pre-migration backup policy from serverConfig (ini +
	// defaults). Zero value normalizes to the daemon defaults inside
	// EnsureMigrationBackup, so tests that never migrate can omit it.
	policy schemaops.BackupPolicy
	// invalidate, when non-nil, drops the permission engine's cached rule
	// sets after fragment-table grants that bypass the GraphQL hooks.
	invalidate func()
	// perms authorises group-fragment calls through the permission engine.
	// Nil falls back to the SQL default below (deny-wins over unconditional
	// schema/write rules), so the gate works without extra wiring.
	perms *permissions.Engine
	// The group-fragment seams below default to live behaviour (nil = use
	// gate.pool/ddl and perms); tests inject stubs so the gate is covered
	// without a database.
	//
	// authenticate verifies a bearer token as gate.auth would.
	authenticate func(ctx context.Context, token string) (auth.User, error)
	// groupPath resolves a group id to its ltree path.
	groupPath func(ctx context.Context, groupID string) (string, error)
	// authorizeSchema reports whether userID holds unconditional write on
	// the schema pseudo-resource at targetPath.
	authorizeSchema func(ctx context.Context, userID, targetPath string) (bool, error)
	// authorizingRole returns the role whose schema/write rule authorises
	// the call, deepest first when several match.
	authorizingRole func(ctx context.Context, userID, targetPath string) (string, error)
	// systemAdmin reports whether userID holds system_admin in the root group.
	systemAdmin func(ctx context.Context, userID string) bool
	// loadFragments lists the recorded fragments.
	loadFragments func(ctx context.Context) ([]schemaops.Fragment, error)
	// groupByHandle resolves Groups.handle to the group id (ok=false when
	// no group holds the handle); groupHandle is the reverse, the handle
	// of a group id ("" when it has none, ok=false for an unknown group).
	groupByHandle func(ctx context.Context, handle string) (string, bool, error)
	// pluginPackaged reads Plugins.packaged for a plugin name: the roster's
	// install-time trust decision, which exempts the plugin's fragment from
	// the table-prefix rule. Unknown plugins and errors read as false.
	pluginPackaged func(ctx context.Context, name string) (bool, error)
	groupHandle    func(ctx context.Context, groupID string) (string, bool, error)
	// nameHolders lists every plugin name and group handle: the sources of
	// the reserved-name list beside the fragments themselves.
	nameHolders func(ctx context.Context) (plugins, handles []string, err error)
	// grantGroupTables converges the applying role's table grants to the
	// new fragment: grant the four actions on declared tables, revoke them
	// for tables the fragment no longer declares.
	grantGroupTables func(ctx context.Context, roleID, oldDSL, newDSL string)
	// pluginFragmentApplied re-checks the status of the plugin a fragment
	// is named for after a successful apply; nil skips it (tests,
	// deployments with no plugin store).
	pluginFragmentApplied func(ctx context.Context, plugin string)
}

// applyLockKey is the Postgres advisory-lock key serialising every schema
// apply: the /schema/apply endpoint and the boot self-migrate take it on
// the session running the DDL, so two operators — or two boots, or a boot
// racing an operator apply — can never run ticket DDL concurrently.
// Concurrent CREATE VIEW of the same name passes the existence check in
// both sessions, then the loser fails with a pg_type unique violation
// instead of a clean "already exists".
const applyLockKey int64 = 0x5c4e3a01 // arbitrary, stable

// adminGate authorizes operator requests: a bearer (JWT / API key) from
// a user holding the system_admin role. Shared by the /schema/*
// endpoints and /plugins/kill.
type adminGate struct {
	auth *auth.Authenticator // nil = admits nobody
	pool *pgxpool.Pool       // app pool for role checks; nil = admits nobody
	// allow, when non-nil, decides admission outright. Unit tests stub the
	// operator check with it (a database-backed hasSystemAdmin cannot run
	// on fakes); production leaves it nil.
	allow func(r *http.Request) bool
}

// schemaEndpointsEnabled reports whether to mount the operator /schema/* routes:
// honours the serverConfig SCHEMA_ENDPOINTS flag (ini key, "off" disables)
// for locked-down deployments that bake the schema at provision time. Only
// a signed-in system_admin (or a group schema writer, for its fragment)
// passes the gate behind them.
func schemaEndpointsEnabled(cfg serverConfig) bool {
	return cfg.SchemaEndpointsEnabled
}

func (s *schemaServer) authorized(r *http.Request) bool { return s.gate.allowed(r) }

func (g *adminGate) allowed(r *http.Request) bool {
	if g.allow != nil {
		return g.allow(r)
	}
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return false
	}
	tok := strings.TrimSpace(h[len(prefix):])
	// JWT or API key: accept any caller holding the system_admin role.
	// With either the authenticator or the pool nil the gate admits
	// nobody: there is no token fast path anymore.
	if g.auth == nil || g.pool == nil {
		return false
	}
	user, err := g.auth.Authenticate(r.Context(), tok)
	if err != nil || user.ID == "" {
		return false
	}
	if user.Limit != nil {
		return false // never through a key that can do less than its owner
	}
	return g.hasSystemAdmin(r.Context(), user.ID)
}

// hasSystemAdmin reports whether userID holds the system_admin role in the
// root "system" group that bootstrap seeds. Matching the role by name alone
// let anyone who could create a role and a membership in some subgroup
// name it system_admin and pass this gate.
func (g *adminGate) hasSystemAdmin(ctx context.Context, userID string) bool {
	var exists bool
	err := g.pool.QueryRow(ctx,
		`SELECT EXISTS(
			SELECT 1 FROM memberships m
			JOIN grouproles gr ON gr.id = m.group_role_id
			JOIN groups g ON g.id = m.group_id
			WHERE m.user_id = $1::uuid
			  AND gr.name = 'system_admin'
			  AND gr.group_id = g.id
			  AND g.path = 'system'::ltree
		)`, userID).Scan(&exists)
	return err == nil && exists
}

// schemaCaller is who a plan/apply request was authorised as: an operator
// (the token or system_admin paths) or a group caller (schema/write on the
// pseudo-resource `schema` at the fragment's group path).
type schemaCaller struct {
	isOperator bool
	userID     string // group callers only; operator requests carry no identity
	groupID    string // the group fragment's group, group callers only
	roleID     string // the authorising role, deepest first, group callers only
	targetPath string // the group's ltree path, group callers only
}

// schemaBearerToken extracts the bearer token from a request, the same check
// the auth middleware runs.
func schemaBearerToken(r *http.Request) (string, bool) {
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return "", false
	}
	return strings.TrimSpace(h[len(prefix):]), true
}

// authorizeSchemaRequest authorises a plan/apply request for fragment. The
// operator path (system_admin) holds for every request; the group path
// holds only when fragment is owned by a group (named for its handle) and the
// caller authenticates as a user the permission engine grants write on
// `schema` at that group's path. It returns the caller, or the HTTP status and
// message to refuse with.
func (s *schemaServer) authorizeSchemaRequest(ctx context.Context, r *http.Request, fragment string) (schemaCaller, int, string) {
	if s.authorized(r) {
		if legacy, ok := legacyGroupFragmentID(fragment); ok {
			return schemaCaller{}, http.StatusBadRequest, s.handleNamingRefusal(ctx, legacy)
		}
		return schemaCaller{isOperator: true}, 0, ""
	}
	if legacy, ok := legacyGroupFragmentID(fragment); ok {
		return s.authorizeLegacyName(ctx, r, legacy)
	}
	gid, ok := s.groupOwnerOf(ctx, fragment)
	tok, tokOK := schemaBearerToken(r)
	if !tokOK || tok == "" {
		return schemaCaller{}, http.StatusUnauthorized, schemaRefusal
	}
	user, err := s.authenticateUser(ctx, tok)
	if err != nil || user.ID == "" {
		return schemaCaller{}, http.StatusUnauthorized, schemaRefusal
	}
	if !ok {
		return schemaCaller{}, http.StatusUnauthorized, schemaRefusal
	}
	path, err := s.resolveGroupPath(ctx, gid)
	if err != nil {
		return schemaCaller{}, http.StatusForbidden, "unknown group or no grant reaching the group"
	}
	allowed, err := s.authorizeSchemaWrite(ctx, user.ID, path)
	if err != nil {
		return schemaCaller{}, http.StatusInternalServerError, fmt.Sprintf("authorize schema write: %s", err.Error())
	}
	if !allowed {
		return schemaCaller{}, http.StatusForbidden, "no grant reaching the group"
	}
	roleID, err := s.resolveAuthorizingRole(ctx, user.ID, path)
	if err != nil {
		return schemaCaller{}, http.StatusInternalServerError, fmt.Sprintf("authorize schema write: %s", err.Error())
	}
	return schemaCaller{userID: user.ID, groupID: gid, roleID: roleID, targetPath: path}, 0, ""
}

// groupOwnerOf returns the owning group's id for the fragment `name`: from
// the recorded fragment's owner columns when it exists, and from
// Groups.handle when it does not yet (the first apply creates the row with
// its owner columns). Ownership is never parsed from the name.
func (s *schemaServer) groupOwnerOf(ctx context.Context, name string) (string, bool) {
	frags, err := s.loadRecordedFragments(ctx)
	if err != nil {
		return "", false
	}
	kind, id := s.ownerOf(ctx, frags, name)
	return id, kind == schemaops.OwnerGroup && id != ""
}

// ownerOf resolves who owns the fragment `name` within frags: its recorded
// columns when the fragment exists, else the group holding that handle,
// else the plugin/core reading FragmentOwner gives a fresh name.
func (s *schemaServer) ownerOf(ctx context.Context, frags []schemaops.Fragment, name string) (kind, id string) {
	for _, f := range frags {
		if f.Name == name {
			return schemaops.FragmentOwner(f)
		}
	}
	if gid, ok, err := s.resolveHandle(ctx, name); err == nil && ok {
		return schemaops.OwnerGroup, gid
	}
	return schemaops.FragmentOwner(schemaops.Fragment{Name: name})
}

// adoptGroupFragment serves a group's fragment under its handle. When no
// fragment in frags is named `name` but the group holding that handle owns
// one under another name (a fragment that predates handles, still named
// group:<uuid>, whose group has since set its first handle), the returned
// set holds that fragment renamed to the handle, so the apply that records
// the set moves the group's fragment instead of giving the group a second
// one. frags itself is not modified; any other case returns it unchanged.
func (s *schemaServer) adoptGroupFragment(ctx context.Context, frags []schemaops.Fragment, name string) []schemaops.Fragment {
	for _, f := range frags {
		if f.Name == name {
			return frags
		}
	}
	gid, ok, err := s.resolveHandle(ctx, name)
	if err != nil || !ok {
		return frags
	}
	for i, f := range frags {
		if kind, id := schemaops.FragmentOwner(f); kind == schemaops.OwnerGroup && id == gid {
			out := append([]schemaops.Fragment(nil), frags...)
			out[i].Name = name
			return out
		}
	}
	return frags
}

// resolveHandle maps Groups.handle to a group id.
func (s *schemaServer) resolveHandle(ctx context.Context, handle string) (string, bool, error) {
	if s.groupByHandle != nil {
		return s.groupByHandle(ctx, handle)
	}
	db := s.gateQueryDB()
	if db == nil {
		return "", false, errors.New("no database")
	}
	var gid string
	if err := db.QueryRow(ctx, `SELECT id::text FROM groups WHERE handle = $1`, handle).Scan(&gid); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	return gid, true, nil
}

// resolveGroupHandle maps a group id to its handle ("" when it has none).
func (s *schemaServer) resolveGroupHandle(ctx context.Context, groupID string) (string, bool, error) {
	if s.groupHandle != nil {
		return s.groupHandle(ctx, groupID)
	}
	db := s.gateQueryDB()
	if db == nil {
		return "", false, errors.New("no database")
	}
	var h *string
	if err := db.QueryRow(ctx, `SELECT handle FROM groups WHERE id = $1::uuid`, groupID).Scan(&h); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	if h == nil {
		return "", true, nil
	}
	return *h, true, nil
}

// legacyGroupFragmentID reports a request naming a fragment the old way,
// group:<uuid>, returning the id. This is the one place that still reads
// that shape, to refuse it.
func legacyGroupFragmentID(name string) (string, bool) {
	id := strings.TrimSpace(strings.TrimPrefix(name, "group:"))
	if !strings.HasPrefix(name, "group:") || id == "" {
		return "", false
	}
	return id, true
}

// handleNamingRefusal is the message for a request that named a group
// fragment group:<uuid>: fragments are named by handle, and a group with no
// handle is told which column to set.
func (s *schemaServer) handleNamingRefusal(ctx context.Context, groupID string) string {
	const base = "fragments are named by handle, not group:<uuid>"
	h, known, err := s.resolveGroupHandle(ctx, groupID)
	switch {
	case err != nil || !known:
		return base + ": send the group's handle as the fragment name"
	case h == "":
		return fmt.Sprintf("%s, and group %s has no handle: set Groups.handle (lowercase letters and digits, starting with a letter, 2-24 characters) through the Groups update mutation, then send it as the fragment name", base, groupID)
	}
	return fmt.Sprintf("%s: send %q as the fragment name", base, h)
}

// schemaRefusal is the 401 body for a plan/apply/describe caller who is not
// authorised: it names what would work instead of the removed operator token.
const schemaRefusal = "not authorised for schema changes: sign in as a system_admin, or as a member with schema write on this group"

// authorizeLegacyName answers a group:<uuid> request. The refusal names
// the group's handle (or the column to set), so it is shown only to a
// caller who could have applied to that group's fragment anyway.
func (s *schemaServer) authorizeLegacyName(ctx context.Context, r *http.Request, groupID string) (schemaCaller, int, string) {
	tok, ok := schemaBearerToken(r)
	if !ok || tok == "" {
		return schemaCaller{}, http.StatusUnauthorized, schemaRefusal
	}
	user, err := s.authenticateUser(ctx, tok)
	if err != nil || user.ID == "" {
		return schemaCaller{}, http.StatusUnauthorized, schemaRefusal
	}
	path, err := s.resolveGroupPath(ctx, groupID)
	if err != nil {
		return schemaCaller{}, http.StatusForbidden, "unknown group or no grant reaching the group"
	}
	allowed, err := s.authorizeSchemaWrite(ctx, user.ID, path)
	if err != nil {
		return schemaCaller{}, http.StatusInternalServerError, fmt.Sprintf("authorize schema write: %s", err.Error())
	}
	if !allowed {
		return schemaCaller{}, http.StatusForbidden, "no grant reaching the group"
	}
	return schemaCaller{}, http.StatusBadRequest, s.handleNamingRefusal(ctx, groupID)
}

// isGroupFragmentIn reports whether the fragment `name` in set is group-owned.
func isGroupFragmentIn(set []schemaops.Fragment, name string) bool {
	for _, f := range set {
		if f.Name == name {
			kind, _ := schemaops.FragmentOwner(f)
			return kind == schemaops.OwnerGroup
		}
	}
	return false
}

// notifyFragmentApplied re-checks the status of the plugin a fragment is
// named for after a successful apply. Only a non-empty fragment name that
// is not group-owned reaches the seam; a nil seam (tests, deployments with
// no plugin store) is a no-op.
func (s *schemaServer) notifyFragmentApplied(ctx context.Context, fragment string, next []schemaops.Fragment) {
	if s.pluginFragmentApplied == nil || fragment == "" {
		return
	}
	if isGroupFragmentIn(next, fragment) {
		return
	}
	s.pluginFragmentApplied(ctx, fragment)
}

// authenticateUser verifies a bearer token, defaulting to the gate's
// authenticator.
func (s *schemaServer) authenticateUser(ctx context.Context, token string) (auth.User, error) {
	if s.authenticate != nil {
		return s.authenticate(ctx, token)
	}
	if s.gate.auth == nil {
		return auth.User{}, errors.New("no authenticator")
	}
	return s.gate.auth.Authenticate(ctx, token)
}

// schemaQueryDB is the QueryRow slice the group-gate defaults need. Both
// *pgxpool.Pool and *pgx.Conn satisfy it.
type schemaQueryDB interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// gateQueryDB prefers the app pool and falls back to the DDL pool (same
// database in the standard deployment).
func (s *schemaServer) gateQueryDB() schemaQueryDB {
	if s.gate.pool != nil {
		return s.gate.pool
	}
	return s.ddl
}

// resolveGroupPath maps a group id to its ltree path.
func (s *schemaServer) resolveGroupPath(ctx context.Context, groupID string) (string, error) {
	if s.groupPath != nil {
		return s.groupPath(ctx, groupID)
	}
	db := s.gateQueryDB()
	if db == nil {
		return "", errors.New("no database")
	}
	var path string
	if err := db.QueryRow(ctx,
		`SELECT path::text FROM groups WHERE id = $1::uuid`, groupID).Scan(&path); err != nil {
		return "", err
	}
	return path, nil
}

// schemaRules loads the unconditional schema/write effects reaching a target
// path: with no resource instance, conditional rules never apply, so only
// unconditional rows decide — exactly the engine's verdict for this query.
func schemaRules(ctx context.Context, db schemaQueryDB, userID, targetPath string) (allow, deny bool, err error) {
	rows, err := db.(interface {
		Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	}).Query(ctx, `
SELECT rp.effect FROM memberships m
JOIN grouproles gr      ON gr.id = m.group_role_id
JOIN groups mg          ON mg.id = m.group_id
JOIN rolepermissions rp ON rp.group_role_id = gr.id
WHERE m.user_id = $1::uuid
  AND rp.resource = 'schema' AND rp.action = 'write'
  AND (rp.conditions IS NULL OR rp.conditions::text IN ('', 'null'))
  AND ($2::text = '' OR mg.path @> $2::ltree OR mg.path = 'system'::ltree)`,
		userID, targetPath)
	if err != nil {
		return false, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var effect string
		if err := rows.Scan(&effect); err != nil {
			return false, false, err
		}
		switch effect {
		case "allow":
			allow = true
		case "deny":
			deny = true
		}
	}
	return allow, deny, rows.Err()
}

// authorizeSchemaWrite reports whether userID may alter the fragment at
// targetPath: an applicable allow and no applicable deny (deny wins).
func (s *schemaServer) authorizeSchemaWrite(ctx context.Context, userID, targetPath string) (bool, error) {
	if s.authorizeSchema != nil {
		return s.authorizeSchema(ctx, userID, targetPath)
	}
	if s.perms != nil {
		return s.perms.Authorize(ctx, permissions.Request{
			UserID: userID, ResourceType: "schema", Action: "write", TargetPath: targetPath,
		})
	}
	db := s.gateQueryDB()
	if db == nil {
		return false, errors.New("no database")
	}
	allow, deny, err := schemaRules(ctx, db, userID, targetPath)
	if err != nil {
		return false, err
	}
	return allow && !deny, nil
}

// resolveAuthorizingRole returns the deepest role whose unconditional
// schema/write allow reaches targetPath. A deny anywhere denies, so no
// role is returned when one applies.
func (s *schemaServer) resolveAuthorizingRole(ctx context.Context, userID, targetPath string) (string, error) {
	if s.authorizingRole != nil {
		return s.authorizingRole(ctx, userID, targetPath)
	}
	db := s.gateQueryDB()
	if db == nil {
		return "", errors.New("no database")
	}
	allow, deny, err := schemaRules(ctx, db, userID, targetPath)
	if err != nil {
		return "", err
	}
	if deny || !allow {
		return "", errors.New("no grant reaching the group")
	}
	var roleID string
	if err := db.QueryRow(ctx, `
SELECT gr.id::text FROM memberships m
JOIN grouproles gr      ON gr.id = m.group_role_id
JOIN groups mg          ON mg.id = m.group_id
JOIN rolepermissions rp ON rp.group_role_id = gr.id
WHERE m.user_id = $1::uuid
  AND rp.resource = 'schema' AND rp.action = 'write' AND rp.effect = 'allow'
  AND (rp.conditions IS NULL OR rp.conditions::text IN ('', 'null'))
  AND ($2::text = '' OR mg.path @> $2::ltree OR mg.path = 'system'::ltree)
ORDER BY nlevel(mg.path) DESC LIMIT 1`,
		userID, targetPath).Scan(&roleID); err != nil {
		return "", err
	}
	return roleID, nil
}

// isSystemAdmin reports the operator role, defaulting to the gate.
func (s *schemaServer) isSystemAdmin(ctx context.Context, userID string) bool {
	if u, ok := auth.UserFromContext(ctx); ok && u.Limit != nil {
		return false // never through a key that can do less than its owner
	}
	if s.systemAdmin != nil {
		return s.systemAdmin(ctx, userID)
	}
	if s.gate.pool == nil {
		return false
	}
	return s.gate.hasSystemAdmin(ctx, userID)
}

type schemaRequest struct {
	DSL              string `json:"dsl"`
	AllowDestructive bool   `json:"allowDestructive"`
	// Fragment scopes the submission to one named part of the schema (see
	// schemafragments.go): the DSL replaces that fragment and the plan is of
	// the resulting merge. This is how a plugin's vocabulary is approved
	// without anyone editing core's text.
	//
	// Empty means a whole-schema submission — the historical behaviour, and
	// still what a client that knows nothing about fragments sends. Those are
	// routed back to their owning fragments rather than collapsed into core,
	// so GET /schema/dsl → edit → POST round-trips.
	Fragment string `json:"fragment,omitempty"`
}

// desiredDSL resolves what a request wants the whole schema to become, and the
// fragment set that would record it. Both handlers plan against the same text,
// so a plan and the apply that follows can never disagree about scope.
func (s *schemaServer) desiredDSL(ctx context.Context, req schemaRequest) (string, []schemaops.Fragment, error) {
	frags, err := s.loadRecordedFragments(ctx)
	if err != nil {
		return "", nil, err
	}
	// No fragments recorded (a deployment predating them): fall back to
	// treating the submission as the entire schema, exactly as before.
	if len(frags) == 0 {
		return req.DSL, nil, nil
	}
	if req.Fragment != "" {
		frags = s.adoptGroupFragment(ctx, frags, req.Fragment)
	}
	next := routeWholeSchema(frags, req.DSL)
	if req.Fragment != "" {
		var moved []string
		next, moved = schemaops.WithFragmentExclusive(frags, req.Fragment, req.DSL)
		if len(moved) > 0 {
			slog.Warn("schema blocks moved to owning fragment on fragment apply — a fragment that declares a block takes it",
				"moved", moved, "fragment", req.Fragment)
		}
	}
	// The first apply to a fragment creates its row: stamp the owner the
	// gate resolved (the group holding that handle, or the plugin/core
	// FragmentOwner reads for the name) so the record carries it.
	if req.Fragment != "" {
		kind, id := s.ownerOf(ctx, frags, req.Fragment)
		for i := range next {
			if next[i].Name == req.Fragment && next[i].OwnerKind == "" {
				next[i].OwnerKind, next[i].OwnerID = kind, id
			}
		}
	}
	// A merge that still holds one block in two fragments (only an old
	// database can hold this) fails naming both owners, not with a parse
	// error at a line number in a file that does not exist on disk.
	if err := schemaops.CheckNoDuplicateBlocks(next); err != nil {
		return "", nil, err
	}
	return string(schemaops.MergeSchemaFragments(next)), next, nil
}

// --- /schema/describe ---

// DescribeResponse is returned by POST /schema/describe: a structured summary
// of every table in the DSL, suitable for garnish (and other clients) to
// present schema metadata without importing the omni Go packages.
type DescribeResponse struct {
	Tables []TableDesc `json:"tables"`
}

// TableDesc is one table block from the DSL.
type TableDesc struct {
	Name     string      `json:"name"`
	IsFile   bool        `json:"isFile"`   // true for `file Foo { … }` blocks
	IsSeries bool        `json:"isSeries"` // true for `series Foo { … }` blocks
	IsTicket bool        `json:"isTicket"` // true for `ticket Foo { … }` blocks
	Fields   []FieldDesc `json:"fields"`
}

// FieldDesc is one column within a table.
type FieldDesc struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"` // DSL base scalar (text, int, uuid, enum, …)
	PK          bool     `json:"pk,omitempty"`
	Nullable    bool     `json:"nullable,omitempty"`
	Unique      bool     `json:"unique,omitempty"`
	FK          *FKRef   `json:"fk,omitempty"` // non-nil when this is a foreign-key column
	Hidden      bool     `json:"hidden,omitempty"`
	Filterable  bool     `json:"filterable,omitempty"`
	Sortable    bool     `json:"sortable,omitempty"`
	EnumValues  []string `json:"enumValues,omitempty"`
	Default     string   `json:"default,omitempty"`
	Check       string   `json:"check,omitempty"`
	Description string   `json:"description,omitempty"`
}

// FKRef is the target of a foreign-key reference.
type FKRef struct {
	Table string `json:"table"`
	Field string `json:"field"`
}

// handleDescribe serves POST /schema/describe: parses the submitted DSL and
// returns a JSON table+field description. Read-only — no DB access, no side
// effects. Gated by the same adminGate as plan/apply (the token or a
// system_admin bearer) so schema structure stays operator-visible only.
func (s *schemaServer) handleDescribe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, errors.New("POST only"))
		return
	}
	if !s.authorized(r) {
		writeJSONError(w, http.StatusUnauthorized, errors.New(schemaRefusal))
		return
	}
	var req struct {
		DSL string `json:"dsl"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	if req.DSL == "" {
		writeJSONError(w, http.StatusBadRequest, errors.New("dsl is required"))
		return
	}
	irSchema, err := schemaops.Parse([]byte(req.DSL))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Errorf("parse DSL: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, describeIR(irSchema))
}

// describeIR converts a parsed ir.Schema to the wire-format DescribeResponse.
//
// Ticket-kind tables are expanded to their engine-flattened shape first, so a
// kind table (e.g. "Bugs") describes the full column set its GraphQL query type
// actually exposes — the shared Tickets anchor's columns (state_id, title,
// group_id, …) merged with the kind's own. Without this, binding tools see only
// the extension columns and can't reach anchor-backed relations such as the
// workflow-state FK, so a designer can't bind (or make editable) a kind
// ticket's state. IsTicket is read from the original def because expansion
// clears the marker on the flattened table.
func describeIR(s ir.Schema) DescribeResponse {
	ticketKinds := map[string]bool{}
	for _, name := range s.TableNames() {
		if s.Tables[name].Ticket != nil {
			ticketKinds[name] = true
		}
	}
	// A schema with no ticket blocks comes back unchanged; the only error is
	// "kinds declared but anchor missing", which the parser already prevents —
	// fall back to the raw schema so describe still returns a usable result.
	if expanded, _, err := engine.ExpandTicketKinds(s); err == nil {
		s = expanded
	}
	var resp DescribeResponse
	for _, name := range s.TableNames() {
		t := s.Tables[name]
		td := TableDesc{
			Name:     t.Name,
			IsFile:   t.File != nil,
			IsSeries: t.Series != nil,
			IsTicket: ticketKinds[name] || t.Ticket != nil,
		}
		for _, f := range t.Fields {
			fd := FieldDesc{
				Name:        f.Name,
				Type:        f.Type.Base,
				PK:          f.PrimaryKey,
				Nullable:    f.Nullable,
				Unique:      f.Unique,
				Hidden:      f.Hidden,
				Filterable:  f.Filterable,
				Sortable:    f.Sortable,
				Default:     f.Default,
				Check:       f.Check,
				Description: f.Description,
			}
			if len(f.Type.EnumValues) > 0 {
				fd.EnumValues = append([]string(nil), f.Type.EnumValues...)
			}
			if f.References != nil {
				fd.FK = &FKRef{Table: f.References.Table, Field: f.References.Field}
			}
			td.Fields = append(td.Fields, fd)
		}
		resp.Tables = append(resp.Tables, td)
	}
	return resp
}

type schemaResponse struct {
	Steps       []schemaops.Step `json:"steps"`
	Destructive bool             `json:"destructive"`
	NoOp        bool             `json:"noOp"`
	// Reloaded is true when apply hot-swapped the live schema in place.
	// ReloadRequired is true only when a non-no-op apply could not hot-reload
	// (no reload hook, or the rebuild failed) and a restart is needed;
	// ReloadError then carries why the in-place rebuild failed.
	Reloaded       bool   `json:"reloaded,omitempty"`
	ReloadRequired bool   `json:"reloadRequired,omitempty"`
	ReloadError    string `json:"reloadError,omitempty"`
	// Backup names the full pre-migration backup covering this
	// apply (nil on the explicit-flag path, where the operator
	// owns it, and on no-op applies that ran no DDL). Every
	// backup-authorized apply names its own restore point.
	Backup *schemaops.BackupCover `json:"backup,omitempty"`
}

// schemaFailure is a refused or failed plan/apply: the HTTP status the route
// answers with and the error whose message every caller, MCP included, sees.
type schemaFailure struct {
	status int
	err    error
}

func respondSchema(w http.ResponseWriter, res schemaResponse, fail *schemaFailure) {
	if fail != nil {
		writeJSONError(w, fail.status, fail.err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *schemaServer) handlePlan(w http.ResponseWriter, r *http.Request) {
	req, caller, ok := s.begin(w, r)
	if !ok {
		return
	}
	res, fail := s.plan(r.Context(), caller, req)
	respondSchema(w, res, fail)
}

// plan is the body of POST /schema/plan: what req would change, run against
// a DDL connection without applying. The MCP schema_plan tool calls it too.
func (s *schemaServer) plan(ctx context.Context, caller schemaCaller, req schemaRequest) (schemaResponse, *schemaFailure) {
	conn, err := s.ddl.Acquire(ctx)
	if err != nil {
		return schemaResponse{}, &schemaFailure{http.StatusServiceUnavailable, fmt.Errorf("acquire DDL connection: %w", err)}
	}
	defer conn.Release()
	dsl, nextFragments, err := s.desiredDSL(ctx, req)
	if err != nil {
		return schemaResponse{}, &schemaFailure{http.StatusInternalServerError, err}
	}
	// Group fragments are checked at plan time, after parse: a failing
	// fragment names its block and the rule instead of surfacing a parse
	// error at a line number in a merged text.
	if nextFragments != nil && isGroupFragmentIn(nextFragments, req.Fragment) {
		parsed, err := schemaops.Parse([]byte(dsl))
		if err != nil {
			return schemaResponse{}, &schemaFailure{http.StatusBadRequest, err}
		}
		if err := validateGroupFragment(req.Fragment, nextFragments, parsed); err != nil {
			return schemaResponse{}, &schemaFailure{http.StatusBadRequest, err}
		}
	}
	if err := s.validatePluginPrefix(ctx, req.Fragment, nextFragments); err != nil {
		return schemaResponse{}, &schemaFailure{http.StatusBadRequest, err}
	}
	if err := s.validateFragmentName(ctx, req.Fragment, nextFragments); err != nil {
		return schemaResponse{}, &schemaFailure{http.StatusBadRequest, err}
	}
	res, err := schemaops.Plan(ctx, conn.Conn(), []byte(dsl))
	if err != nil {
		return schemaResponse{}, &schemaFailure{http.StatusBadRequest, err}
	}
	return schemaResponse{Steps: res.Steps, Destructive: res.Destructive, NoOp: res.NoOp}, nil
}

func (s *schemaServer) handleApply(w http.ResponseWriter, r *http.Request) {
	req, caller, ok := s.begin(w, r)
	if !ok {
		return
	}
	res, rec, fail := s.apply(r.Context(), caller, req, r.RemoteAddr)
	if rec.Message != "" {
		auditAdmin(r.Context(), s.ddl, nil, adminAuditEvent{Action: "schema.apply", ResourceType: "schema", Message: rec.Message, Source: "admin", RequestIP: r.RemoteAddr, ActorID: rec.ActorID})
	}
	respondSchema(w, res, fail)
}

// applyRecord is the audit detail of a schema apply that changed something:
// the message and acting user the caller records in the trail under its own
// source (admin for the HTTP route, mcp for the tool). Zero when nothing ran.
type applyRecord struct {
	Message string
	ActorID string
}

// apply is the body of POST /schema/apply: migrate to req, record the
// version and fragments, grant, and hot-reload. remoteAddr is stamped on the
// recorded version and the audit row. The MCP schema_apply tool calls it too.
func (s *schemaServer) apply(ctx context.Context, caller schemaCaller, req schemaRequest, remoteAddr string) (schemaResponse, applyRecord, *schemaFailure) {
	conn, err := s.ddl.Acquire(ctx)
	if err != nil {
		return schemaResponse{}, applyRecord{}, &schemaFailure{http.StatusServiceUnavailable, fmt.Errorf("acquire DDL connection: %w", err)}
	}
	defer conn.Release()

	// Single-flight with the boot self-migrate (same key below).
	if _, err := conn.Conn().Exec(ctx, "select pg_advisory_lock($1)", applyLockKey); err != nil {
		return schemaResponse{}, applyRecord{}, &schemaFailure{http.StatusServiceUnavailable, fmt.Errorf("acquire apply lock: %w", err)}
	}
	defer conn.Conn().Exec(context.Background(), "select pg_advisory_unlock($1)", applyLockKey)

	// Annotation-only changes (sort, filter, hidden, descriptions) produce no
	// SQL migration but do change the live GraphQL schema. Detect DSL text
	// changes before running Apply so we know whether to reload and record even
	// when the SQL diff is empty.
	// What the whole schema becomes, and the fragment set that records it.
	// Resolved before planning so the plan and the record can never disagree.
	desired, nextFragments, err := s.desiredDSL(ctx, req)
	if err != nil {
		return schemaResponse{}, applyRecord{}, &schemaFailure{http.StatusInternalServerError, err}
	}

	// The group content rules hold at apply time too, for every caller:
	// an operator pushing a group fragment meets the same four rules.
	if nextFragments != nil && isGroupFragmentIn(nextFragments, req.Fragment) {
		parsed, err := schemaops.Parse([]byte(desired))
		if err != nil {
			return schemaResponse{}, applyRecord{}, &schemaFailure{http.StatusBadRequest, err}
		}
		if err := validateGroupFragment(req.Fragment, nextFragments, parsed); err != nil {
			return schemaResponse{}, applyRecord{}, &schemaFailure{http.StatusBadRequest, err}
		}
	}
	if err := s.validatePluginPrefix(ctx, req.Fragment, nextFragments); err != nil {
		return schemaResponse{}, applyRecord{}, &schemaFailure{http.StatusBadRequest, err}
	}
	if err := s.validateFragmentName(ctx, req.Fragment, nextFragments); err != nil {
		return schemaResponse{}, applyRecord{}, &schemaFailure{http.StatusBadRequest, err}
	}

	// The pre-apply text of the fragment under review, for the grant
	// converge below (revoke what the fragment no longer declares). Read
	// before the DDL runs; the record is rewritten only after it succeeds.
	var oldGroupDSL string
	if nextFragments != nil && isGroupFragmentIn(nextFragments, req.Fragment) {
		if frags, err := s.loadRecordedFragments(ctx); err == nil {
			for _, f := range s.adoptGroupFragment(ctx, frags, req.Fragment) {
				if f.Name == req.Fragment {
					oldGroupDSL = f.DSL
					break
				}
			}
		}
	}

	latestDSL, _, _ := schemaops.LatestSchemaDSL(ctx, s.ddl)
	dslChanged := string(latestDSL) != desired

	// Covering backup before DDL: without the explicit flag,
	// destructive ops proceed iff one on-demand full backup proves
	// the current bytes are covered. No daemon (dev) keeps
	// today's refusal; a broken daemon fails the apply outright —
	// never DDL without the promised net.
	decision, err := schemaops.EnsureMigrationBackup(
		ctx, req.AllowDestructive, s.policy)
	if err != nil {
		return schemaResponse{}, applyRecord{}, &schemaFailure{http.StatusBadGateway, err}
	}
	var cover *schemaops.BackupCover
	allow := req.AllowDestructive
	if decision.Cover != nil {
		cover = decision.Cover
		allow = true
	}

	res, err := schemaops.Apply(ctx, conn.Conn(), []byte(desired), allow)
	if err != nil {
		status := http.StatusBadRequest
		if migration.IsDestructiveError(err) {
			status = http.StatusLocked // 423 — refused a destructive op without allowDestructive
		}
		return schemaResponse{}, applyRecord{}, &schemaFailure{status, err}
	}

	// Record a new schema_versions row only when the DSL text changed; skip
	// duplicate inserts for identical submits.
	if dslChanged {
		if err := schemaops.InsertSchemaVersion(ctx, s.ddl, desired, remoteAddr); err != nil {
			return schemaResponse{}, applyRecord{}, &schemaFailure{http.StatusInternalServerError, fmt.Errorf("applied, but recording the version failed: %w", err)}
		}
		// The fragment set is rewritten only after the DDL succeeded, so a
		// refused or failed apply leaves the recorded ownership untouched.
		if nextFragments != nil {
			if err := schemaops.ReplaceAllFragments(ctx, s.ddl, nextFragments); err != nil {
				return schemaResponse{}, applyRecord{}, &schemaFailure{http.StatusInternalServerError, fmt.Errorf("applied, but recording the fragments failed: %w", err)}
			}
		}
	}

	// NoOp is true only when both the SQL migration and the DSL text are
	// unchanged — a pure annotation change still triggers a reload.
	noOp := res.NoOp && !dslChanged

	// Approving a plugin fragment grants its tables: owning the vocabulary
	// and being trusted with it are one decision. A group-fragment apply
	// converges the applying role's grants instead (mirroring approval):
	// the four table actions on every table the fragment declares, revoked
	// for tables it no longer declares. Runs after the DDL and fragment
	// record committed, so a failed grant never blocks the apply.
	if !noOp && req.Fragment != "" && nextFragments != nil {
		for _, f := range nextFragments {
			if f.Name != req.Fragment {
				continue
			}
			if isGroupFragmentIn(nextFragments, req.Fragment) {
				if caller.roleID != "" {
					s.grantGroupRoleTables(ctx, caller.roleID, oldGroupDSL, f.DSL)
					if s.invalidate != nil {
						s.invalidate()
					}
				}
			} else {
				grantFragmentTables(ctx, s.ddl, slog.Default(), req.Fragment, f.DSL)
				if s.invalidate != nil {
					s.invalidate()
				}
			}
			break
		}
	}

	// Re-check the plugin row now that the fragment record and grants are
	// committed. Deliberately not gated on noOp: re-applying identical text
	// heals an already-stuck row. Placed before the reload block so a
	// reload failure still leaves the row re-checked.
	s.notifyFragmentApplied(ctx, req.Fragment, nextFragments)

	// Hot-reload the live engine so the new schema serves without a restart.
	// The DDL already committed and the version is recorded, so a reload
	// failure isn't fatal to the apply — we surface it and flag that a restart
	// is needed to pick the new schema up.
	reloaded := false
	if s.reload != nil && !noOp {
		if err := s.reload(res.IR); err != nil {
			msg, actor := applyAuditDetail(req.Fragment, caller, fmt.Sprintf("applied with reload failure: %s", err.Error()))
			return schemaResponse{
				Steps: res.Steps, Destructive: res.Destructive, NoOp: noOp,
				ReloadRequired: true,
				ReloadError:    err.Error(),
				Backup:         cover,
			}, applyRecord{msg, actor}, nil
		}
		reloaded = true
	}
	var rec applyRecord
	if !noOp {
		msg := fmt.Sprintf("applied %d steps (destructive=%v)", len(res.Steps), res.Destructive)
		if cover != nil {
			msg += fmt.Sprintf(" backup=%s", cover.Key)
		}
		msg, actor := applyAuditDetail(req.Fragment, caller, msg)
		rec = applyRecord{msg, actor}
	}
	return schemaResponse{
		Steps: res.Steps, Destructive: res.Destructive, NoOp: noOp,
		Reloaded:       reloaded,
		ReloadRequired: !noOp && !reloaded,
		Backup:         cover,
	}, rec, nil
}

// begin authorizes and decodes the body. On any
// failure it writes the response and returns ok=false. The body decodes
// before the gate runs because the group path is scoped to one fragment;
// the pool is still untouched on any refusal.
func (s *schemaServer) begin(w http.ResponseWriter, r *http.Request) (schemaRequest, schemaCaller, bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, errors.New("POST only"))
		return schemaRequest{}, schemaCaller{}, false
	}
	var req schemaRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return schemaRequest{}, schemaCaller{}, false
	}
	if req.DSL == "" {
		writeJSONError(w, http.StatusBadRequest, errors.New("dsl is required"))
		return schemaRequest{}, schemaCaller{}, false
	}
	caller, code, msg := s.authorizeSchemaRequest(r.Context(), r, req.Fragment)
	if code != 0 {
		writeJSONError(w, code, errors.New(msg))
		return schemaRequest{}, schemaCaller{}, false
	}
	// allowDestructive is honoured only on the operator paths: a group
	// caller's request with it set is refused outright, so dropping a user
	// table or column always takes the backup-authorised path.
	if !caller.isOperator && req.AllowDestructive {
		writeJSONError(w, http.StatusForbidden, errors.New("allowDestructive is operator-only: group applies are backup-authorised, resubmit without the flag"))
		return schemaRequest{}, schemaCaller{}, false
	}
	return req, caller, true
}

// validateGroupFragment enforces the group content rules after parse: the
// fragment under review must hold only its own tables and renames, every
// table @scoped, references toward core, and no reused block names — and no
// core or plugin fragment may reach into a group fragment.
func validateGroupFragment(fragment string, next []schemaops.Fragment, merged ir.Schema) error {
	if !isGroupFragmentIn(next, fragment) {
		return nil
	}
	var frag schemaops.Fragment
	found := false
	for _, f := range next {
		if f.Name == fragment {
			frag, found = f, true
			break
		}
	}
	if !found {
		return fmt.Errorf("fragment %q not in the planned set", fragment)
	}
	if err := schemaops.CheckGroupFragment(frag, next, merged); err != nil {
		return err
	}
	return schemaops.CheckFragmentReferences(next)
}

// validatePluginPrefix is rule 5 for a plugin fragment: a plugin that is not
// packaged (Plugins.packaged false) names its tables <plugin>_<Table>, like
// a group. Core and packaged plugins are exempt; a group fragment meets the
// same rule inside CheckGroupFragment. A whole-schema submission (no named
// fragment) is not a fragment apply and is not checked here.
func (s *schemaServer) validatePluginPrefix(ctx context.Context, fragment string, next []schemaops.Fragment) error {
	if fragment == "" {
		return nil
	}
	for _, f := range next {
		if f.Name != fragment {
			continue
		}
		kind, id := schemaops.FragmentOwner(f)
		if kind != schemaops.OwnerPlugin {
			return nil
		}
		packaged, err := s.isPackagedPlugin(ctx, id)
		if err != nil {
			return fmt.Errorf("read Plugins.packaged for %q: %w", id, err)
		}
		return schemaops.CheckOwnerPrefix(f, packaged)
	}
	return nil
}

// validateFragmentName refuses a fragment apply that would create a plugin
// fragment under a name the reserved-name list (schemaops.ReservedNames)
// holds: a core table, the core family, another plugin, a group's handle.
// Only a first apply is checked, since a recorded fragment keeps its name.
// A group's fragment is named for its handle, which the Groups hook
// checked when it was set; a core fragment is omni's own vocabulary; a
// whole-schema submission names no fragment. The plugin owning a new
// fragment is the one named for it, so its own name is not a collision.
func (s *schemaServer) validateFragmentName(ctx context.Context, fragment string, next []schemaops.Fragment) error {
	if fragment == "" || next == nil {
		return nil
	}
	recorded, err := s.loadRecordedFragments(ctx)
	if err != nil {
		return fmt.Errorf("read fragments: %w", err)
	}
	for _, f := range s.adoptGroupFragment(ctx, recorded, fragment) {
		if f.Name == fragment {
			return nil
		}
	}
	for _, f := range next {
		if f.Name != fragment {
			continue
		}
		kind, id := schemaops.FragmentOwner(f)
		if kind != schemaops.OwnerPlugin {
			return nil
		}
		plugins, handles, err := s.loadNameHolders(ctx)
		if err != nil {
			return err
		}
		others := make([]string, 0, len(plugins))
		for _, p := range plugins {
			if p != id {
				others = append(others, p)
			}
		}
		reserved := schemaops.ReservedNames(recorded, schemaops.CoreTableNames(recorded), others, handles)
		if err := schemaops.CheckNameNotReserved(fragment, "", reserved); err != nil {
			return fmt.Errorf("fragment name: %w", err)
		}
		return nil
	}
	return nil
}

// loadNameHolders lists plugin names and group handles, defaulting to the
// gate's database.
func (s *schemaServer) loadNameHolders(ctx context.Context) ([]string, []string, error) {
	if s.nameHolders != nil {
		return s.nameHolders(ctx)
	}
	db := s.gateQueryDB()
	if db == nil {
		return nil, nil, errors.New("no database")
	}
	_, plugins, handles, err := loadReservedNameSources(ctx, db)
	return plugins, handles, err
}

// isPackagedPlugin reads Plugins.packaged; a plugin with no row is not
// packaged, which fails closed.
func (s *schemaServer) isPackagedPlugin(ctx context.Context, name string) (bool, error) {
	if s.pluginPackaged != nil {
		return s.pluginPackaged(ctx, name)
	}
	db := s.gateQueryDB()
	if db == nil {
		return false, errors.New("no database")
	}
	var packaged bool
	if err := db.QueryRow(ctx, `SELECT packaged FROM plugins WHERE name = $1`, name).Scan(&packaged); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return packaged, nil
}

// applyAuditDetail builds the schema.apply trail additions: the fragment
// name rides in the message, and for a group fragment the acting user id
// is the actor instead of the remote address alone.
func applyAuditDetail(fragment string, caller schemaCaller, msg string) (string, string) {
	if fragment != "" {
		msg += fmt.Sprintf(" fragment=%s", fragment)
	}
	actor := ""
	if !caller.isOperator && caller.userID != "" {
		actor = caller.userID
		msg += fmt.Sprintf(" user=%s", caller.userID)
	}
	return msg, actor
}

// loadRecordedFragments lists the recorded fragments, defaulting to the DDL
// pool.
func (s *schemaServer) loadRecordedFragments(ctx context.Context) ([]schemaops.Fragment, error) {
	if s.loadFragments != nil {
		return s.loadFragments(ctx)
	}
	if s.ddl == nil {
		return nil, errors.New("no database")
	}
	return schemaops.LoadSchemaFragments(ctx, s.ddl)
}

// grantGroupRoleTables converges the applying role's table grants to the new
// fragment text: the four table actions on every declared table, revoked
// for tables the fragment no longer declares. Other roles reach the tables
// through the normal rule editor; @scoped still gates every row.
func (s *schemaServer) grantGroupRoleTables(ctx context.Context, roleID, oldDSL, newDSL string) {
	if s.grantGroupTables != nil {
		s.grantGroupTables(ctx, roleID, oldDSL, newDSL)
		return
	}
	if s.ddl == nil {
		return
	}
	grantGroupFragmentTables(ctx, s.ddl, slog.Default(), roleID, oldDSL, newDSL)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// --- GET /schema/dsl: read the current schema, open to any authenticated client ---
// loadSchemaIR resolves the IR the engine boots from. With a DDL pool the DB
// and the schema directory reconcile at boot: recorded fragments merge with
// disk files under per-fragment last-writer-wins (see AdoptDiskFiles), the
// DB migrates to the merge, and the merge is recorded — so dev file edits
// and RPM replacements take effect on restart with no manual apply step,
// while explicit pushes (GUI button, approved plugin vocabulary) survive
// reboots via their newer updated_at. Without a DDL pool it parses the
// same merged directory directly.
//
// The seed is the WHOLE directory (parser.MergeDir), not one privileged
// file: core primitives and any plugin-owned vocabulary each live in their
// own *.dsl and mean together exactly what they would mean in one file.
//
// Adoption commits only on successful migrate: a refused or failed boot
// writes no fragments and no version, so the next boot re-evaluates
// from the same state instead of stranding fragments ahead of versions.
func loadSchemaIR(ctx context.Context, ddl *pgxpool.Pool, schemaDir string, logger *slog.Logger, allowDestructive bool, cfg serverConfig) (ir.Schema, error) {
	if ddl == nil {
		return parser.ParseDir(schemaDir)
	}
	if err := schemaops.EnsureSchemaVersions(ctx, ddl); err != nil {
		return ir.Schema{}, fmt.Errorf("ensure schema_versions: %w", err)
	}
	// Fragments are the desired schema, one per owner; schema_versions records
	// the merged results actually applied. Seeded from the directory (one
	// fragment per file) on first boot; reconciled with it on every boot
	// after (see AdoptDiskFiles).
	if err := schemaops.EnsureSchemaFragments(ctx, ddl); err != nil {
		return ir.Schema{}, fmt.Errorf("ensure schema_fragments: %w", err)
	}
	if err := schemaops.SeedSchemaFragments(ctx, ddl, schemaDir); err != nil {
		return ir.Schema{}, err
	}
	// Ownership lives in columns; backfill any row that predates them
	// (and rename legacy group:<uuid> fragments to their handle) before
	// anything reads the set.
	if _, err := schemaops.ReconcileFragmentOwners(ctx, ddl, logger); err != nil {
		return ir.Schema{}, err
	}
	frags, err := schemaops.LoadSchemaFragments(ctx, ddl)
	if err != nil {
		return ir.Schema{}, err
	}
	files, err := schemaops.ReadSchemaDirFiles(schemaDir)
	if err != nil {
		// Unreadable directory: serve recorded state, loudly. A
		// missing OMNI_SCHEMA_DIR is a misconfiguration, but failing
		// boot over it would turn every disk hiccup into an outage —
		// and the recorded schema is right there.
		logger.Warn("schema directory unreadable — serving recorded schema",
			"dir", schemaDir, "error", err.Error())
		return servingRecorded(ctx, ddl)
	}
	merged, adopted, moved := schemaops.AdoptDiskFiles(frags, files)
	if len(moved) > 0 {
		logger.Warn("schema blocks moved to owning fragment on adoption — a file that declares a block takes it",
			"moved", moved)
	}
	// A merge that still holds one block in two fragments (only an old
	// database can hold this) fails naming both owners, not with a parse
	// error at a line number in a file that does not exist on disk.
	if err := schemaops.CheckNoDuplicateBlocks(merged); err != nil {
		return ir.Schema{}, err
	}
	desired := schemaops.MergeSchemaFragments(merged)
	latest, ok, err := schemaops.LatestSchemaDSL(ctx, ddl)
	if err != nil {
		return ir.Schema{}, err
	}
	if !ok {
		if len(desired) == 0 {
			return ir.Schema{}, fmt.Errorf("seed schema_versions: no fragments and no *.dsl in %s", schemaDir)
		}
		if err := schemaops.InsertSchemaVersion(ctx, ddl, string(desired), "seed"); err != nil {
			return ir.Schema{}, fmt.Errorf("seed schema_versions: %w", err)
		}
		latest = desired
		ok = true
	}
	// A fragment newer than its file means an explicit push landed
	// after the file was last written — the file is stale, and the
	// push wins by design. Say so: otherwise the next person to
	// edit the file is surprised when their change applies on top
	// of (not instead of) the push.
	if stale := schemaops.StaleDiskFiles(frags, files); len(stale) > 0 {
		logger.Warn("schema files stale behind recorded schema — explicit pushes are newer and win; update the files to build on them",
			"files", stale)
	}
	serving := latest
	automigrate := cfg.SchemaAutoMigrate
	if automigrate && len(adopted) > 0 {
		serving = desired
	}
	applied := true
	if automigrate {
		var err error
		applied, err = selfMigrate(ctx, ddl, serving, logger, allowDestructive, cfg.backupPolicy())
		if err != nil {
			return ir.Schema{}, err
		}
	}
	if len(adopted) > 0 {
		if !automigrate {
			logger.Warn("schema disk changes parked — SCHEMA_AUTO_MIGRATE=off, apply via /schema/apply to pick them up",
				"files", adopted)
		} else if applied {
			logger.Info("schema disk changes adopted at boot", "files", adopted)
			// Record the whole merged set: adopted files plus any
			// fragments stripped by the single-owner move. Survivors
			// keep their updated_at when the text is unchanged (the
			// conditional in PutSchemaFragment); emptied fragments
			// are gone from merged and their rows are deleted here —
			// only on successful migrate, never before.
			for _, f := range merged {
				if err := schemaops.PutSchemaFragment(ctx, ddl, f.Name, f.DSL); err != nil {
					return ir.Schema{}, fmt.Errorf("record adopted fragment %q: %w", f.Name, err)
				}
			}
			keep := make(map[string]bool, len(merged))
			for _, f := range merged {
				keep[f.Name] = true
			}
			for _, f := range frags {
				if !keep[f.Name] {
					if err := schemaops.DeleteSchemaFragment(ctx, ddl, f.Name); err != nil {
						return ir.Schema{}, fmt.Errorf("delete emptied fragment %q: %w", f.Name, err)
					}
				}
			}
			if err := schemaops.InsertSchemaVersion(ctx, ddl, string(desired), "boot-adopt"); err != nil {
				return ir.Schema{}, fmt.Errorf("record adopted schema version: %w", err)
			}
		} else {
			// Refused destructive drift: the skip warning already
			// logged inside selfMigrate names the remedy. Serve
			// what is actually applied, not what was desired.
			serving = latest
		}
	}
	// Fragments seeded or adopted above carry no owner yet, and a migrate
	// may just have added Groups.handle: reconcile once more so a fresh
	// database leaves boot with every row attributed.
	if _, err := schemaops.ReconcileFragmentOwners(ctx, ddl, logger); err != nil {
		return ir.Schema{}, err
	}
	return schemaops.Parse(serving)
}

// servingRecorded parses the latest recorded schema: the fallback
// when the schema directory cannot be read at all.
func servingRecorded(ctx context.Context, ddl *pgxpool.Pool) (ir.Schema, error) {
	dsl, ok, err := schemaops.LatestSchemaDSL(ctx, ddl)
	if err != nil {
		return ir.Schema{}, err
	}
	if !ok {
		return ir.Schema{}, fmt.Errorf("no recorded schema and no readable schema directory")
	}
	return schemaops.Parse(dsl)
}

// selfMigrate brings the live DB in line with the given schema at boot,
// returning whether the database now matches it. A non-destructive plan
// is applied (so a fresh DB creates its tables); a no-op is silent and
// counts as converged. A destructive plan is backup-authorized: one
// covering backup (cited when fresh, triggered when stale) permits the
// apply, and the covering key is logged with the result — unless the
// server started with --allow-destructive, which permits it directly
// with no backup traffic (the operator owns the consequences, same
// meaning as the flag on `migrate apply` and /schema/apply; intended
// for dev). With no backup daemon the drift is logged and skipped
// (applied=false) exactly as before; a broken daemon also skips rather
// than failing boot — availability first, since the engine serves the
// recorded schema either way and an operator resolves the drift
// explicitly via /schema/apply with allowDestructive. Boot is never
// failed by drift or by backups, only by a genuine apply error.
func selfMigrate(ctx context.Context, ddl *pgxpool.Pool, dsl []byte, logger *slog.Logger, allowDestructive bool, policy schemaops.BackupPolicy) (bool, error) {
	conn, err := ddl.Acquire(ctx)
	if err != nil {
		return false, fmt.Errorf("self-migrate: acquire: %w", err)
	}
	defer conn.Release()
	// Single-flight with /schema/apply and with every other boot on this
	// database (same key): the destructive-retry Apply below reuses this
	// session, so one acquisition covers both attempts. Unlocked with a
	// detached context — the lock is session-held and must not leak into
	// the pool when the context that waited on it is cancelled.
	if _, err := conn.Conn().Exec(ctx, "select pg_advisory_lock($1)", applyLockKey); err != nil {
		return false, fmt.Errorf("self-migrate: acquire apply lock: %w", err)
	}
	defer conn.Conn().Exec(context.Background(), "select pg_advisory_unlock($1)", applyLockKey)
	res, err := schemaops.Apply(ctx, conn.Conn(), dsl, allowDestructive)
	if err != nil {
		if migration.IsDestructiveError(err) {
			return selfMigrateDestructive(ctx, conn.Conn(), dsl, logger, err, policy)
		}
		return false, fmt.Errorf("self-migrate: %w", err)
	}
	// A converged schema's plan is NoOp and a boot with nothing to do
	// logs nothing. Otherwise every step is logged, standing renames
	// included, with their (N rows) descriptions.
	if !res.NoOp {
		logger.Info("self-migrated schema on boot", "ops", len(res.Steps), "steps", bootStepNames(res.Steps))
	}
	return true, nil
}

// bootStepNames lists the descriptions of steps for a boot log line:
// the first eight, then "+N more".
func bootStepNames(steps []schemaops.Step) []string {
	descs := make([]string, len(steps))
	for i, s := range steps {
		descs[i] = s.Description
	}
	return capBootList(descs)
}

// capBootList keeps a boot log attribute short: the first eight
// entries, then "+N more".
func capBootList(descs []string) []string {
	const max = 8
	if len(descs) <= max {
		return descs
	}
	out := append([]string{}, descs[:max]...)
	return append(out, fmt.Sprintf("+%d more", len(descs)-max))
}

// selfMigrateDestructive resolves a boot-time destructive refusal via the
// pre-migration backup chain: cite-or-trigger one covering backup and
// apply once, constrained to this single boot attempt (no retry — the
// next boot re-evaluates from converged state). Every outcome is
// logged with its reason; only a genuine apply failure errors.
func selfMigrateDestructive(ctx context.Context, conn *pgx.Conn, dsl []byte, logger *slog.Logger, planErr error, policy schemaops.BackupPolicy) (bool, error) {
	// Name the refused work and the exact way out: a bare
	// "needs destructive ops" leaves the operator guessing
	// which drift and which command resolve it.
	var de *migration.DestructiveError
	ops := []string{}
	if errors.As(planErr, &de) {
		for _, op := range de.All {
			ops = append(ops, op.Description())
		}
		ops = capBootList(ops)
	}
	decision, err := schemaops.EnsureMigrationBackup(ctx, false, policy)
	if err != nil {
		logger.Warn("self-migrate skipped: pre-migration backup failed — database left as-is",
			"ops", ops,
			"backupError", err.Error(),
			"resolve", "fix the backup daemon, or POST /schema/apply {allowDestructive:true}, or: migrate apply --allow-destructive <schema-dir>")
		return false, nil
	}
	if !decision.Allow {
		logger.Warn("self-migrate skipped: refusing destructive ops at boot — database left as-is",
			"ops", ops,
			"backup", decision.Reason,
			"resolve", "POST /schema/apply {allowDestructive:true} or: migrate apply --allow-destructive <schema-dir>")
		return false, nil
	}
	if decision.Cover != nil {
		logger.Info("self-migrate: destructive drift with covering backup — applying",
			"ops", ops,
			"backup", decision.Cover.Key)
	}
	res, err := schemaops.Apply(ctx, conn, dsl, true)
	if err != nil {
		return false, fmt.Errorf("self-migrate: %w", err)
	}
	changes := res.Changes()
	attrs := []any{"ops", len(changes), "steps", bootStepNames(changes)}
	if decision.Cover != nil {
		attrs = append(attrs, "backup", decision.Cover.Key)
	}
	logger.Info("self-migrated schema on boot", attrs...)
	return true, nil
}

// --- GET /schema/dsl: read the current schema, open to any authenticated client ---

// currentSchemaDSLHandler serves GET /schema/dsl: the canonical DSL text the
// engine is currently serving, read straight from schema_versions (the source
// of truth). The body is the DSL verbatim as text/plain.
//
// Unlike /schema/{plan,apply,describe} — operator mutations gated by the
// admin gate — this is a read of "what the server offers", the same
// visibility a client already has via GraphQL introspection. It is therefore
// mounted on the authenticated /query chain (authenticator.Middleware fronts
// it), so any authenticated client can fetch the schema to learn what it can
// build. The pool is the DDL pool, which is guaranteed to read schema_versions.
//
// With ?fragment=<name> it serves one fragment's text instead of the merge —
// what a client patches textually when it edits a single owner's vocabulary.
func currentSchemaDSLHandler(pool *pgxpool.Pool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeJSONError(w, http.StatusMethodNotAllowed, errors.New("GET only"))
			return
		}
		dsl, fail := readSchemaDSL(r.Context(), pool, r.URL.Query().Get("fragment"))
		if fail != nil {
			writeJSONError(w, fail.status, fail.err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(dsl))
	})
}

// readSchemaDSL is the read behind GET /schema/dsl and the MCP schema_get
// tool: the merged schema DSL (fragment markers included), or one fragment's
// text when fragment is non-empty.
func readSchemaDSL(ctx context.Context, pool *pgxpool.Pool, fragment string) (string, *schemaFailure) {
	if fragment != "" {
		frags, err := schemaops.LoadSchemaFragments(ctx, pool)
		if err != nil {
			return "", &schemaFailure{http.StatusInternalServerError, err}
		}
		for _, f := range frags {
			if f.Name == fragment {
				return f.DSL, nil
			}
		}
		return "", &schemaFailure{http.StatusNotFound, fmt.Errorf("unknown fragment %q", fragment)}
	}
	dsl, ok, err := schemaops.LatestSchemaDSL(ctx, pool)
	if err != nil {
		return "", &schemaFailure{http.StatusInternalServerError, err}
	}
	if !ok {
		return "", &schemaFailure{http.StatusNotFound, errors.New("no schema recorded")}
	}
	return string(dsl), nil
}

// fragmentKindForListing classifies a fragment for clients: core (omni's own
// vocabulary), plugin (a plugin owns it), or group (a group owns it), all
// read from the fragment's owner columns.
func fragmentKindForListing(f schemaops.Fragment) string {
	kind, _ := schemaops.FragmentOwner(f)
	return kind
}

// schemaFragmentInfo is one row of GET /schema/fragments: the fragment's
// text and whether the caller may alter it.
type schemaFragmentInfo struct {
	Name  string              `json:"name"`
	Kind  string              `json:"kind"` // core | plugin | group
	Owner schemaFragmentOwner `json:"owner"`
	// GroupID is a copy of owner.id when kind = group, kept for one release
	// for clients that read it; new clients read owner.
	GroupID  *string `json:"groupId,omitempty"`
	DSL      string  `json:"dsl"`
	CanAlter bool    `json:"canAlter"`
}

// schemaFragmentOwner is who owns a fragment: core (no id), a plugin (its
// name) or a group (its uuid).
type schemaFragmentOwner struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// handleFragments serves GET /schema/fragments (normal auth): every
// recorded fragment with its kind and, for the caller, whether the schema
// gate would let them alter it. Operators may alter everything; a group
// caller may alter exactly the fragments their schema/write grant reaches.
// Mounted behind authenticator.Middleware like /schema/dsl; wiring is the
// same one-line mount (main.go owns the mux).
func (s *schemaServer) handleFragments(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSONError(w, http.StatusMethodNotAllowed, errors.New("GET only"))
		return
	}
	u, ok := auth.UserFromContext(r.Context())
	if !ok || u.ID == "" {
		writeJSONError(w, http.StatusUnauthorized, errors.New("unauthorized"))
		return
	}
	frags, err := s.loadRecordedFragments(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err)
		return
	}
	operator := u.ID != "" && s.isSystemAdmin(r.Context(), u.ID)
	out := make([]schemaFragmentInfo, 0, len(frags))
	for _, f := range frags {
		ownerKind, ownerID := schemaops.FragmentOwner(f)
		info := schemaFragmentInfo{Name: f.Name, Kind: fragmentKindForListing(f), DSL: f.DSL,
			Owner: schemaFragmentOwner{Kind: ownerKind, ID: ownerID}}
		if ownerKind == schemaops.OwnerGroup {
			g := ownerID
			info.GroupID = &g
		}
		switch {
		case operator:
			info.CanAlter = true
		case info.Kind == "group" && u.ID != "":
			path, err := s.resolveGroupPath(r.Context(), *info.GroupID)
			if err != nil {
				break
			}
			allowed, err := s.authorizeSchemaWrite(r.Context(), u.ID, path)
			info.CanAlter = err == nil && allowed
		}
		out = append(out, info)
	}
	writeJSON(w, http.StatusOK, out)
}
