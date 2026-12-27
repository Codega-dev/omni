package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/eventbus"
	"example.com/omni/internal/pluginproto"
)

// The Plugins table (schema/core-plugins.dsl) is the one
// plugins table: one row per plugin name carrying BOTH the desired
// half (operator switch, install facts) and the observed half
// (connection, handlers, health). The GUI binds to it like any other
// data — but the SERVER is its only writer: bootstrap grants
// system_admin the usual actions, and nothing else is granted, while
// the store below writes through SQL underneath GraphQL and publishes
// the same <resource>.<action> events a GraphQL mutation would, so
// subscriptions fire on register and disconnect (deliberately NOT on
// heartbeats — a beat every 30s per plugin would churn every
// subscribed card for no visible change).

// resetPluginsConnected clears connected on every row at
// server startup: no plugin can be attached to a process that just
// booted, and without the sweep rows from the previous server run would
// read connected forever if their plugin never came back. Runs after
// loadSchemaIR's self-migrate, so the table exists by the time it fires
// (a warn-and-continue covers SCHEMA_AUTO_MIGRATE=off deployments that
// haven't applied the new schema yet).
func resetPluginsConnected(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx, `UPDATE plugins SET connected = false WHERE connected`)
	return err
}

// registrationDBTimeout bounds each store write; a registration must
// never hang a WS read loop on a slow database.
const registrationDBTimeout = 5 * time.Second

// registrationDB is the slice of pgxpool.Pool the store needs; tests
// substitute a recorder to verify takeover ordering without a database.
// Exec doubles as the eventbus.Exec Notify publishes through.
type registrationDB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// pluginStore implements engine.PluginRegistry over Postgres.
//
// The in-memory maps exist for takeover correctness: an exclusive
// takeover delivers the displaced connection's Disconnected AFTER the
// replacement's Registered, so "mark row disconnected" must apply only
// when the departing connection is still the row's current registrant.
//
// **invariant:** current[name] == id implies names[id] == name; a
// Disconnected or Heartbeat whose pluginID is not current for its name
// touches no row.
type pluginStore struct {
	pool registrationDB
	log  *slog.Logger
	// audit is the compliance-trail writer for plugin config sets.
	// Nil disables it (tests); main wires the DML pool. Kept separate
	// from pool so the recorder-DB unit tests observe only the
	// registration SQL they assert on.
	audit adminAuditDB

	// invalidate, when non-nil, drops the permission engine's cached
	// rule sets after direct-SQL principal writes (role, membership,
	// grants) that bypass the GraphQL hooks. Main wires
	// permEngine.Invalidate; tests leave it nil.
	invalidate func()

	mu      sync.Mutex
	current map[string]string // plugin name → current registrant's pluginID
	names   map[string]string // pluginID → plugin name it registered

	// approvalProbe caches whether the approved verdict column exists.
	// Deployments with SCHEMA_AUTO_MIGRATE=off that haven't applied the
	// trust-gate schema yet keep legacy behavior (everything approved)
	// instead of failing every verdict lookup.
	approvalProbeOnce sync.Once
	approvalUsable    bool
}

// approvalColumnUsable probes once for the trust-gate columns, so a
// server running ahead of its schema degrades to legacy allow instead
// of failing verdict lookups on every register frame.
func (s *pluginStore) approvalColumnUsable() bool {
	s.approvalProbeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), registrationDBTimeout)
		defer cancel()
		var v string
		err := s.pool.QueryRow(ctx, `SELECT approved FROM plugins LIMIT 0`).Scan(&v)
		if err == nil || errors.Is(err, pgx.ErrNoRows) {
			s.approvalUsable = true
			return
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42703" {
			s.log.Warn("plugin registrations: approved column missing, trust gate disabled until the schema lands")
			return
		}
		s.log.Warn("plugin registrations: approval probe failed, trust gate disabled", "err", err)
	})
	return s.approvalUsable
}

// AttachmentForName reports the one attachment answer for a plugin
// name: the trust verdict plus the enabled switch, from one SELECT.
// Unknown names take the deployment default: {pending, true} when
// approval is required (first registrations land dark), {approved,
// true} when the gate is off. A missing column or row reads approved
// and enabled; anything else unreadable fails open to
// {approved, true} — registration must never wedge on a verdict
// lookup; the legacy-schema probe above is the same principle.
func (s *pluginStore) AttachmentForName(name string) engine.Attachment {
	if !s.approvalColumnUsable() {
		return engine.Attachment{Approval: engine.ApprovalApproved, Enabled: true}
	}
	ctx, cancel := context.WithTimeout(context.Background(), registrationDBTimeout)
	defer cancel()
	var verdict string
	var enabled bool
	if err := s.pool.QueryRow(ctx,
		`SELECT approved, enabled FROM plugins WHERE name = $1`, name).Scan(&verdict, &enabled); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return engine.Attachment{Approval: engine.ApprovalPending, Enabled: true}
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42703" {
			return engine.Attachment{Approval: engine.ApprovalApproved, Enabled: true}
		}
		s.log.Warn("plugin registrations: verdict lookup failed", "plugin", name, "err", err)
		return engine.Attachment{Approval: engine.ApprovalApproved, Enabled: true}
	}
	return engine.Attachment{Approval: normalizeVerdict(verdict), Enabled: enabled}
}

// pluginByIdentity reads the plugins row (id, name) bound to an
// authenticated plugin identity. It is the lookup that names the plugin's
// per-plugin role, reused for the owner of tools the identity holds.
func (s *pluginStore) pluginByIdentity(ctx context.Context, identity string) (id, name string, err error) {
	err = s.pool.QueryRow(ctx,
		`SELECT id::text, name FROM plugins WHERE identity = $1`, identity).Scan(&id, &name)
	return id, name, err
}

// PluginNameForIdentity returns the name of the plugin row bound to an
// authenticated identity, or "" when no plugin holds that identity. It is
// the same lookup the plugin's per-plugin role is named from; a plugin's
// register-frame name is never used.
func (s *pluginStore) PluginNameForIdentity(ctx context.Context, identity string) string {
	if identity == "" {
		return ""
	}
	bctx, cancel := context.WithTimeout(ctx, registrationDBTimeout)
	defer cancel()
	_, name, err := s.pluginByIdentity(bctx, identity)
	if err != nil {
		return ""
	}
	return name
}

// AttachmentForIdentity reports the attachment answer for an
// authenticated plugin principal id. Principals with no row
// (bootstrapped but never registered) read as {pending, true} under a
// required gate — deny by default. Missing columns and unreadable
// lookups fail open to {approved, true}, like AttachmentForName.
func (s *pluginStore) AttachmentForIdentity(identity string) engine.Attachment {
	if !s.approvalColumnUsable() {
		return engine.Attachment{Approval: engine.ApprovalApproved, Enabled: true}
	}
	ctx, cancel := context.WithTimeout(context.Background(), registrationDBTimeout)
	defer cancel()
	var verdict string
	var enabled bool
	if err := s.pool.QueryRow(ctx,
		`SELECT approved, enabled FROM plugins WHERE identity = $1 ORDER BY last_registered_at DESC LIMIT 1`,
		identity).Scan(&verdict, &enabled); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return engine.Attachment{Approval: engine.ApprovalPending, Enabled: true}
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42703" {
			return engine.Attachment{Approval: engine.ApprovalApproved, Enabled: true}
		}
		s.log.Warn("plugin registrations: identity verdict lookup failed", "err", err)
		return engine.Attachment{Approval: engine.ApprovalApproved, Enabled: true}
	}
	return engine.Attachment{Approval: normalizeVerdict(verdict), Enabled: enabled}
}

// IdentityMayRegister reports whether identity may register under name.
// A row bound to an identity accepts only that identity. An unbound row
// (or no row) binds to the first eligible registrant: a loopback-
// bootstrapped account must carry the plugin's name, so a compromised
// wiki plugin cannot bind "auth" in the window before the auth plugin
// first connects. A provisioned key names its own account and is bound
// as-is; the operator sees that identity on the row before approving.
// Lookups that fail answer false: refusing a registration is
// recoverable, binding the wrong identity is not.
func (s *pluginStore) IdentityMayRegister(name, identity string) bool {
	if !s.approvalColumnUsable() {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), registrationDBTimeout)
	defer cancel()
	var bound string
	err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(identity, '') FROM plugins WHERE name = $1`, name).Scan(&bound)
	switch {
	case err == nil && bound != "":
		return bound == identity
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		s.log.Warn("plugin registrations: binding lookup failed", "plugin", name, "err", err)
		return false
	}
	var email string
	if err := s.pool.QueryRow(ctx,
		`SELECT email FROM users WHERE id::text = $1`, identity).Scan(&email); err != nil {
		s.log.Warn("plugin registrations: identity lookup failed", "plugin", name, "err", err)
		return false
	}
	return bootstrapAccountMayBind(name, email)
}

// NameMayRegister refuses a first registration under a name the
// reserved-name list holds (pluginNameReserved): a plugin name shares one
// namespace with core tables, group handles and fragment names, and a
// group fragment is resolved by handle, so a plugin that took a group's
// handle would be read as that group. A name that already has a row keeps
// it. Lookups that fail refuse, like IdentityMayRegister: a refused
// registration retries, a colliding name does not undo.
func (s *pluginStore) NameMayRegister(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), registrationDBTimeout)
	defer cancel()
	var exists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM plugins WHERE name = $1)`, name).Scan(&exists); err != nil {
		s.log.Warn("plugin registrations: name lookup failed", "plugin", name, "err", err)
		return fmt.Errorf("plugin %q: the name could not be checked against the reserved names; retry", name)
	}
	if exists {
		return nil
	}
	frags, plugins, handles, err := loadReservedNameSources(ctx, s.pool)
	if err != nil {
		s.log.Warn("plugin registrations: reserved-name lookup failed", "plugin", name, "err", err)
		return fmt.Errorf("plugin %q: the name could not be checked against the reserved names; retry", name)
	}
	return pluginNameReserved(name, frags, plugins, handles)
}

// bootstrapAccountMayBind is the naming rule for binding an unbound plugin
// name. Loopback-bootstrapped accounts are <bootstrap name>@localhost, and
// a plugin bootstraps as its name, <name>-plugin, or <name>-<suffix> (mci
// bootstraps one account per upstream). Any other account is a provisioned
// key and may bind.
func bootstrapAccountMayBind(name, email string) bool {
	local, ok := strings.CutSuffix(email, "@localhost")
	if !ok {
		return true
	}
	return local == name || strings.HasPrefix(local, name+"-")
}

// normalizeVerdict folds unknown column values to pending — the safe
// direction. An operator can only set the three known verdicts through
// the approve endpoint, so anything else is corruption or a test fake.
func normalizeVerdict(v string) engine.Approval {
	switch engine.Approval(strings.ToLower(strings.TrimSpace(v))) {
	case engine.ApprovalApproved:
		return engine.ApprovalApproved
	case engine.ApprovalRejected:
		return engine.ApprovalRejected
	default:
		return engine.ApprovalPending
	}
}

// CountRejectedAttempt bumps the quiet refusal counter for a name whose
// register frame was refused for its verdict. Deliberately no event: a
// malicious plugin hammering re-registration must not churn subscribed
// cards. The audit trail throttles the same way (see pluginapprove.go).
func (s *pluginStore) CountRejectedAttempt(name string) {
	if !s.approvalColumnUsable() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), registrationDBTimeout)
	defer cancel()
	if _, err := s.pool.Exec(ctx, `
		UPDATE plugins
		   SET rejected_attempts = rejected_attempts + 1,
		       last_rejected_at = now()
		 WHERE name = $1`, name); err != nil {
		s.log.Warn("plugin registrations: refusal count failed", "plugin", name, "err", err)
	}
}

func newPluginStore(pool registrationDB, log *slog.Logger) *pluginStore {
	return &pluginStore{
		pool:    pool,
		log:     log,
		current: map[string]string{},
		names:   map[string]string{},
	}
}

// ConnectedPluginID returns the pluginID currently registered under
// name, if any. The kill endpoint resolves names through this — the
// GUI speaks plugin names, the engine's session table speaks pluginIDs.
func (s *pluginStore) ConnectedPluginID(name string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.current[name]
	return id, ok
}

func (s *pluginStore) Registered(reg engine.PluginRegistration) {
	s.mu.Lock()
	if prev, ok := s.current[reg.Name]; ok && prev != reg.PluginID {
		s.log.Info("plugin registrations: registrant replaced",
			"plugin", reg.Name, "prevConn", prev, "newConn", reg.PluginID)
	}
	s.current[reg.Name] = reg.PluginID
	s.names[reg.PluginID] = reg.Name
	s.mu.Unlock()

	handlers := []byte("[]")
	if len(reg.Handlers) > 0 {
		handlers, _ = json.Marshal(reg.Handlers)
	}
	declared := []byte(nil)
	if len(reg.Permissions) > 0 {
		declared, _ = json.Marshal(reg.Permissions)
	}
	declaredRoles := []byte(nil)
	if len(reg.Roles) > 0 {
		declaredRoles, _ = json.Marshal(reg.Roles)
	}
	ctx, cancel := context.WithTimeout(context.Background(), registrationDBTimeout)
	defer cancel()

	// A plugin that declared vocabulary cannot itself tell whether an
	// operator approved it, so the server decides: if what it proposes is not
	// what is applied under its name, it needs a schema before it can work,
	// whatever it reported about itself.
	status := reg.Status
	// The manifest is the same template as the schema proposal flow:
	// declared is announced, the server records it, and the status reads
	// needs-permissions until the two match. Nothing is granted
	// automatically. Whether the grants are held is decided whatever the
	// schema says: a grant on a core table does not wait on the plugin's
	// own fragment.
	permsSatisfied := s.permissionsSatisfied(ctx, reg.Name, reg.Permissions)
	if reg.Schema != "" && !s.fragmentMatches(ctx, reg.Name, reg.Schema) {
		status = engine.StatusNeedsSchema
	} else if !permsSatisfied {
		status = engine.StatusNeedsPermissions
	}
	// One role per plugin: ensure it (and the membership, and the
	// operator's invoke grants) before recording the row, so a plugin
	// that just registered already has a principal the engine knows.
	s.ensurePluginPrincipal(ctx, reg)
	// Owned configuration is the mirror image: the plugin is the authority
	// and the server only caches. Every announcement overwrites the cache
	// wholesale — a difference normally means the plugin was updated, so
	// the server yields rather than merging.
	//
	// Enabled and the install facts are the opposite direction again:
	// operator-owned, so an announcement never touches them. A
	// re-announcing plugin keeps the switch the operator set and the
	// package/unit the drop-in declared. Approved joins that list: the
	// verdict is set once (at insert, or by the approve endpoint) and
	// re-announcements never move it, so upgrades cannot reset trust.
	// New rows land pending, always — trust is explicit.
	// grandfatherPluginApprovals (plugins_roster.go) flips pre-gate rows to
	// approved once, right after the self-migrate that adds the column.
	approved := string(engine.ApprovalPending)
	var id string
	var inserted bool
	err := s.pool.QueryRow(ctx, `
		INSERT INTO plugins
		    (name, identity, version, handlers, mode, status, status_message,
		     proposed_schema, config_schema, config, config_secrets_set, connected, approved,
		     declared_permissions, declared_roles)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, true, $12, $13, $14)
		ON CONFLICT (name) DO UPDATE SET
		    -- The first identity binds the row; later announcements never
		    -- move it (IdentityMayRegister refused any other identity).
		    identity           = COALESCE(NULLIF(plugins.identity, ''), EXCLUDED.identity),
		    version            = EXCLUDED.version,
		    handlers           = EXCLUDED.handlers,
		    mode               = EXCLUDED.mode,
		    status             = EXCLUDED.status,
		    status_message     = EXCLUDED.status_message,
		    proposed_schema    = EXCLUDED.proposed_schema,
		    config_schema      = EXCLUDED.config_schema,
		    config             = EXCLUDED.config,
		    config_secrets_set = EXCLUDED.config_secrets_set,
		    declared_permissions = EXCLUDED.declared_permissions,
		    declared_roles       = EXCLUDED.declared_roles,
		    connected          = true,
		    last_registered_at = now(),
		    last_seen_at       = now()
		RETURNING id, (xmax = 0)`,
		reg.Name, reg.Identity, reg.Version, handlers, string(reg.Mode),
		status, reg.Message, nullIfEmpty(reg.Schema),
		nullIfEmpty(string(reg.ConfigSchema)),
		nullIfEmptyJSON(reg.Config), nullIfEmptyJSON(reg.ConfigSecretsSet), approved,
		nullIfEmptyJSON(json.RawMessage(declared)), nullIfEmptyJSON(json.RawMessage(declaredRoles))).Scan(&id, &inserted)
	if err != nil {
		s.log.Error("plugin registrations: record registration", "plugin", reg.Name, "err", err)
		return
	}
	// Whenever a declared grant is missing, the server files (or updates)
	// the plugin's open AccessRequests ticket in the system group — one
	// request per plugin, deduplicated on content. Under needs-permissions
	// it also carries the ticket id on the row's status_message for the
	// plugins page to link; under needs-schema status_message is the
	// plugin's own and is left alone. Humans file their own requests; the
	// server files this one.
	if !permsSatisfied && reg.Identity != "" && len(reg.Permissions) > 0 {
		s.ensurePluginAccessRequest(ctx, id, reg, status == engine.StatusNeedsPermissions)
	}
	if len(reg.Config) > 0 {
		auditAdmin(ctx, s.audit, s.log, adminAuditEvent{Action: "plugin.config", ResourceType: "plugins", ResourceID: id, Message: "config announced by " + reg.Name, Source: "direct", ActorName: reg.Name, ActorKind: "plugin"})
	}
	action := "updated"
	if inserted {
		action = "inserted"
	}
	s.publish(ctx, action, id)
}

// fragmentMatches reports whether the schema fragment recorded under name is
// exactly what the plugin proposes. A missing fragment (nothing approved yet)
// and a stale one are the same answer: not applied.
//
// Errors read as "does not match" on purpose. A registration must not be
// blocked on this query, and reporting needs-schema when the truth is unknown
// is the safe direction — it shows the operator something to look at rather
// than silently claiming a plugin is ready.
func (s *pluginStore) fragmentMatches(ctx context.Context, name, proposed string) bool {
	var applied string
	if err := s.pool.QueryRow(ctx,
		`select dsl from schema_fragments where name = $1`, name).Scan(&applied); err != nil {
		return false
	}
	return applied == proposed
}

// FragmentApplied re-derives the status of a needs-schema plugin row after
// its schema fragment was applied. Only a row currently reading
// needs-schema moves: a plugin-reported status (ready, degraded, ...) and
// needs-permissions are left alone, and nothing is ever moved *to*
// needs-schema by an apply — a stale fragment always yields needs-schema at
// registration, never needs-permissions. The target is ready, or
// needs-permissions when a declared grant is still missing: the plugin's own
// reported status was overwritten at registration and is not stored, so
// ready is the working state, as in grantDeclared, and the next registration
// restores whatever the plugin reports. The re-check also runs on a no-op
// apply: re-applying identical text heals an already-stuck row without a
// plugin restart. Only plugin fragments reach it — the caller passes the
// fragment name, which names the plugin for a plugin-owned fragment, and
// does nothing for a group-owned fragment or a whole-schema submission. The
// apply itself never fails on the re-check: errors log and read as "leave
// the row alone".
func (s *pluginStore) FragmentApplied(ctx context.Context, name string) {
	ctx, cancel := context.WithTimeout(ctx, registrationDBTimeout)
	defer cancel()

	var id, identity, status, proposed, declaredRaw string
	if err := s.pool.QueryRow(ctx,
		`SELECT id::text, COALESCE(identity, ''), COALESCE(status, ''), COALESCE(proposed_schema, ''), COALESCE(declared_permissions::text, '') FROM plugins WHERE name = $1`,
		name).Scan(&id, &identity, &status, &proposed, &declaredRaw); err != nil {
		return
	}
	if status != engine.StatusNeedsSchema {
		return
	}
	if proposed == "" {
		return
	}
	if !s.fragmentMatches(ctx, name, proposed) {
		return
	}
	var declared []pluginproto.Grant
	corrupt := false
	if declaredRaw != "" {
		if err := json.Unmarshal([]byte(declaredRaw), &declared); err != nil {
			s.log.Warn("plugin registrations: declared manifest corrupt", "plugin", name, "err", err)
			corrupt = true
		}
	}
	next := engine.StatusReady
	if corrupt || !s.permissionsSatisfied(ctx, name, declared) {
		next = engine.StatusNeedsPermissions
	}
	var updatedID string
	if err := s.pool.QueryRow(ctx,
		`UPDATE plugins SET status = $2 WHERE id = $1::uuid AND status = 'needs-schema' RETURNING id`,
		id, next).Scan(&updatedID); err != nil {
		return
	}
	s.publish(ctx, "updated", updatedID)
	if next == engine.StatusNeedsPermissions && identity != "" {
		s.ensurePluginAccessRequest(ctx, updatedID, engine.PluginRegistration{Name: name, Identity: identity, Permissions: declared}, true)
	}
}

// pluginRoleName is the per-plugin role a plugin holds like anyone else.
// A root grant reaches every tree, so the plugin can serve every tenant
// without a group of its own.
func pluginRoleName(plugin string) string { return "plugin:" + plugin }

// permissionsSatisfied reports whether every declared grant is decided: held
// by the plugin's per-plugin role, or denied on it by an operator, which is
// an answer too and must not read as waiting. An empty manifest is trivially
// satisfied.
// Errors read as unsatisfied — the safe direction, like fragmentMatches.
func (s *pluginStore) permissionsSatisfied(ctx context.Context, plugin string, declared []pluginproto.Grant) bool {
	if len(declared) == 0 {
		return true
	}
	var roleID string
	if err := s.pool.QueryRow(ctx,
		`SELECT gr.id::text FROM grouproles gr JOIN groups g ON g.id = gr.group_id WHERE g.path = 'system' AND gr.name = $1`,
		pluginRoleName(plugin)).Scan(&roleID); err != nil {
		return false
	}
	for _, g := range declared {
		var ok bool
		if err := s.pool.QueryRow(ctx,
			grantDecidedSQL, roleID, strings.ToLower(g.Resource), strings.ToLower(g.Action)).Scan(&ok); err != nil || !ok {
			return false
		}
	}
	return true
}

// ensurePluginPrincipal gives a registering plugin its principal: the
// per-plugin role in the root group, the membership binding the plugin's
// Users row to it, and the operator's invoke grant on every handler the
// plugin announces (so the operator keeps working). Idempotent and
// log-and-continue — a registration must never wedge on it.
func (s *pluginStore) ensurePluginPrincipal(ctx context.Context, reg engine.PluginRegistration) {
	if reg.Name == "" {
		return
	}
	var sysGroup string
	if err := s.pool.QueryRow(ctx,
		`SELECT id::text FROM groups WHERE path = 'system'`).Scan(&sysGroup); err != nil {
		s.log.Warn("plugin registrations: system group lookup failed", "plugin", reg.Name, "err", err)
		return
	}
	role := pluginRoleName(reg.Name)
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO grouproles (group_id, name) SELECT $1::uuid, $2 WHERE NOT EXISTS (SELECT 1 FROM grouproles WHERE group_id = $1::uuid AND name = $2)`,
		sysGroup, role); err != nil {
		s.log.Warn("plugin registrations: ensure role failed", "plugin", reg.Name, "err", err)
		return
	}
	var roleID string
	if err := s.pool.QueryRow(ctx,
		`SELECT id::text FROM grouproles WHERE group_id = $1::uuid AND name = $2`,
		sysGroup, role).Scan(&roleID); err != nil {
		s.log.Warn("plugin registrations: role lookup failed", "plugin", reg.Name, "err", err)
		return
	}
	if reg.Identity != "" {
		if _, err := s.pool.Exec(ctx,
			`INSERT INTO memberships (user_id, group_id, group_role_id) SELECT $1::uuid, $2::uuid, $3::uuid WHERE NOT EXISTS (SELECT 1 FROM memberships WHERE user_id = $1::uuid AND group_id = $2::uuid AND group_role_id = $3::uuid)`,
			reg.Identity, sysGroup, roleID); err != nil {
			s.log.Warn("plugin registrations: ensure membership failed", "plugin", reg.Name, "err", err)
		}
		if _, err := s.pool.Exec(ctx,
			`UPDATE users SET permission_version = permission_version + 1 WHERE id = $1::uuid`,
			reg.Identity); err != nil {
			s.log.Warn("plugin registrations: bump permission version failed", "plugin", reg.Name, "err", err)
		}
	}
	if len(reg.Handlers) > 0 {
		var adminRole string
		if err := s.pool.QueryRow(ctx,
			`SELECT gr.id::text FROM grouproles gr JOIN groups g ON g.id = gr.group_id WHERE g.path = 'system' AND gr.name = 'system_admin'`).Scan(&adminRole); err != nil {
			s.log.Warn("plugin registrations: system_admin lookup failed", "plugin", reg.Name, "err", err)
		} else {
			for _, h := range reg.Handlers {
				res := "handler:" + strings.ToLower(h)
				if _, err := s.pool.Exec(ctx,
					`INSERT INTO rolepermissions (group_role_id, resource, action, effect) SELECT $1::uuid, $2, 'invoke', 'allow' WHERE NOT EXISTS (SELECT 1 FROM rolepermissions WHERE group_role_id = $1::uuid AND resource = $2 AND action = 'invoke')`,
					adminRole, res); err != nil {
					s.log.Warn("plugin registrations: grant invoke failed", "plugin", reg.Name, "handler", h, "err", err)
				}
			}
		}
	}
	if s.invalidate != nil {
		s.invalidate()
	}
}

// ensurePluginAccessRequest files (or updates) the plugin's open
// AccessRequests ticket in the system group. A new request carries the
// declared grants nobody has decided, origin = plugin. An open one keeps
// what it asked for: a grant decided on its own stays listed on it while
// the manifest declares it, and nothing is filed once all are decided.
// Deduplicated on content: an open request with the same grants is left
// alone, one with different grants is updated and gets a comment. The
// Plugins row's status_message carries the ticket id for the plugins
// page to link when linkRow is set (needs-permissions only). Log-and-continue — registration must never wedge on it.
func (s *pluginStore) ensurePluginAccessRequest(ctx context.Context, pluginRowID string, reg engine.PluginRegistration, linkRow bool) {
	missing := s.missingGrants(ctx, reg.Name, reg.Permissions)
	if len(missing) == 0 {
		return
	}
	missingRaw, _ := json.Marshal(missing)
	var sysGroup string
	if err := s.pool.QueryRow(ctx,
		`SELECT id::text FROM groups WHERE path = 'system'`).Scan(&sysGroup); err != nil {
		s.log.Warn("plugin access requests: system group lookup failed", "plugin", reg.Name, "err", err)
		return
	}
	var requestedState string
	if err := s.pool.QueryRow(ctx,
		`SELECT id::text FROM workflowstates WHERE ticket_kind = 'accessrequests' AND name = 'requested' LIMIT 1`).Scan(&requestedState); err != nil {
		s.log.Warn("plugin access requests: requested state lookup failed", "plugin", reg.Name, "err", err)
		return
	}
	openID, openGrants, openErr := s.openPluginRequest(ctx, sysGroup, reg.Identity)
	if openErr == nil {
		asked, _ := parseGrants(openGrants)
		var keep []pluginproto.Grant
		for _, g := range reg.Permissions {
			if g = foldGrant(g); containsGrant(missing, g) || containsGrant(asked, g) {
				keep = append(keep, g)
			}
		}
		missingRaw, _ = json.Marshal(keep)
		if grantsEqual(openGrants, string(missingRaw)) {
			// Same content: leave the request alone, but make sure the
			// row links it.
			if linkRow {
				_, _ = s.pool.Exec(ctx,
					`UPDATE plugins SET status_message = $2 WHERE id = $1::uuid AND COALESCE(status_message, '') NOT LIKE '%' || $3 || '%'`,
					pluginRowID, "access request "+openID, openID)
			}
			return
		}
		if _, err := s.pool.Exec(ctx,
			`UPDATE accessrequests_data SET grants = $2::jsonb WHERE id = $1::uuid`, openID, string(missingRaw)); err != nil {
			s.log.Warn("plugin access requests: update grants failed", "plugin", reg.Name, "err", err)
			return
		}
		_, _ = s.pool.Exec(ctx,
			`INSERT INTO ticketcomments (group_id, ticket_id, author_id, body) VALUES ($1::uuid, $2::uuid, $3::uuid, $4)`,
			sysGroup, openID, reg.Identity, "Manifest changed: grants updated to the latest declaration.")
		if linkRow {
			_, _ = s.pool.Exec(ctx,
				`UPDATE plugins SET status_message = $2 WHERE id = $1::uuid`, pluginRowID, "access request "+openID)
		}
		return
	}
	ticketID := uuid.NewString()
	path := strings.ReplaceAll(ticketID, "-", "_")
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO tickets (id, group_id, kind, path, title, state_id, owner_user_id) VALUES ($1::uuid, $2::uuid, 'accessrequests', $3::ltree, $4, $5::uuid, $6::uuid)`,
		ticketID, sysGroup, path, "Plugin "+reg.Name+" needs permissions", requestedState, reg.Identity); err != nil {
		s.log.Warn("plugin access requests: file ticket failed", "plugin", reg.Name, "err", err)
		return
	}
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO accessrequests_data (id, principal_id, grants, origin) VALUES ($1::uuid, $2::uuid, $3::jsonb, 'plugin')`,
		ticketID, reg.Identity, string(missingRaw)); err != nil {
		s.log.Warn("plugin access requests: file request failed", "plugin", reg.Name, "err", err)
		return
	}
	if linkRow {
		_, _ = s.pool.Exec(ctx,
			`UPDATE plugins SET status_message = $2 WHERE id = $1::uuid`, pluginRowID, "access request "+ticketID)
	}
}

// grantDecidedSQL reports whether an operator has answered for one grant on
// a role: an allow rule, or an unconditional deny rule.
const grantDecidedSQL = `SELECT EXISTS(SELECT 1 FROM rolepermissions WHERE group_role_id = $1::uuid AND resource = $2 AND action = $3 AND (effect = 'allow' OR (effect = 'deny' AND conditions IS NULL)))`

// openPluginRequest finds the plugin account's open request in the system
// group: its id and grants. pgx.ErrNoRows when none is open.
func (s *pluginStore) openPluginRequest(ctx context.Context, sysGroup, identity string) (id, grants string, err error) {
	err = s.pool.QueryRow(ctx,
		`SELECT t.id::text, COALESCE(a.grants::text, '') FROM tickets t JOIN accessrequests_data a ON a.id = t.id
		  JOIN workflowstates w ON w.id = t.state_id
		 WHERE t.kind = 'accessrequests' AND t.group_id = $1::uuid AND a.principal_id::text = $2 AND a.origin = 'plugin' AND w.name = 'requested'
		 ORDER BY t.created_at DESC LIMIT 1`,
		sysGroup, identity).Scan(&id, &grants)
	return id, grants, err
}

// missingGrants returns the declared grants still waiting for an answer: the
// plugin's per-plugin role neither holds nor denies them. Errors read as "everything missing" — the safe
// direction, like permissionsSatisfied.
func (s *pluginStore) missingGrants(ctx context.Context, plugin string, declared []pluginproto.Grant) []pluginproto.Grant {
	var missing []pluginproto.Grant
	var roleID string
	if err := s.pool.QueryRow(ctx,
		`SELECT gr.id::text FROM grouproles gr JOIN groups g ON g.id = gr.group_id WHERE g.path = 'system' AND gr.name = $1`,
		pluginRoleName(plugin)).Scan(&roleID); err != nil {
		return declared
	}
	for _, g := range declared {
		var ok bool
		if err := s.pool.QueryRow(ctx,
			grantDecidedSQL, roleID, strings.ToLower(g.Resource), strings.ToLower(g.Action)).Scan(&ok); err != nil || !ok {
			missing = append(missing, pluginproto.Grant{Resource: strings.ToLower(g.Resource), Action: strings.ToLower(g.Action)})
		}
	}
	return missing
}

// grantsEqual compares two grants JSON arrays as sets of
// resource\x00action, so re-registration with the same manifest does
// not file a second ticket.
func grantsEqual(a, b string) bool {
	if a == b {
		return true
	}
	var ga, gb []pluginproto.Grant
	if err := json.Unmarshal([]byte(a), &ga); err != nil {
		return false
	}
	if err := json.Unmarshal([]byte(b), &gb); err != nil {
		return false
	}
	if len(ga) != len(gb) {
		return false
	}
	set := map[string]int{}
	for _, g := range ga {
		set[strings.ToLower(g.Resource)+"\x00"+strings.ToLower(g.Action)]++
	}
	for _, g := range gb {
		k := strings.ToLower(g.Resource) + "\x00" + strings.ToLower(g.Action)
		set[k]--
		if set[k] < 0 {
			return false
		}
	}
	return true
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// nullIfEmptyJSON passes a JSON announcement column (config, secrets-set)
// through as nil when the plugin announced nothing, so a schema-less
// plugin leaves the cached columns NULL rather than writing "null".
func nullIfEmptyJSON(raw json.RawMessage) any {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return []byte(raw)
}

func (s *pluginStore) Heartbeat(pluginID string, health *pluginproto.Heartbeat) {
	s.mu.Lock()
	name, ok := s.names[pluginID]
	stillCurrent := ok && s.current[name] == pluginID
	s.mu.Unlock()
	if !stillCurrent {
		return // anonymous connection, or a displaced session's late beat
	}

	ctx, cancel := context.WithTimeout(context.Background(), registrationDBTimeout)
	defer cancel()
	// No event on purpose: last_seen_at freshness is read on demand.
	_, err := s.pool.Exec(ctx, `
		UPDATE plugins
		   SET last_seen_at = now()
		 WHERE name = $1`, name)
	if err != nil {
		s.log.Error("plugin registrations: record heartbeat", "plugin", name, "err", err)
	}
	s.recordHealth(ctx, name, health)
}

// recordHealth writes one PluginHealth row per reported metric. The
// series table's PRIMARY KEY is recorded_at alone (the DSL requires the
// time anchor to be the only pk), so the rows from one beat get +1µs
// offsets, and ON CONFLICT DO NOTHING absorbs the theoretical
// cross-plugin same-microsecond collision — a dropped sample is
// invisible to a bucketed avg. Errors log-and-continue: the table may
// predate the /schema/apply that creates it, and ingestion self-heals
// once it lands. No events (deliberate, like the heartbeat UPDATE).
//
// GPU cards ride the same rows with the card in the metric name —
// gpu.<slug>.util_pct and siblings — because the table has no card
// column and the series query groups by metric. The slug is the
// reporter's contract (stable across restarts); an empty slug writes
// nothing, since a series with no key cannot be queried back.
func (s *pluginStore) recordHealth(ctx context.Context, name string, health *pluginproto.Heartbeat) {
	if health == nil {
		return
	}
	type metric struct {
		name  string
		value float64
	}
	var metrics []metric
	if health.CPUPercent != nil {
		metrics = append(metrics, metric{"cpu", *health.CPUPercent})
	}
	if health.RSSBytes != nil {
		metrics = append(metrics, metric{"rss", float64(*health.RSSBytes)})
	}
	for i, g := range health.GPUs {
		if i >= maxHeartbeatGPUs {
			s.log.Error("plugin health: too many cards, truncating beat", "plugin", name, "cards", len(health.GPUs))
			break
		}
		if g.Name == "" {
			continue
		}
		base := "gpu." + truncateMetric(g.Name, maxGPUSlugLen)
		metrics = append(metrics,
			metric{base + ".util_pct", g.UtilPct},
			metric{base + ".mem_used_mb", g.MemUsedMB},
			metric{base + ".mem_total_mb", g.MemTotalMB},
			metric{base + ".temp_c", g.TempC},
			metric{base + ".power_w", g.PowerW},
		)
	}
	ts := time.Now().UTC()
	for _, m := range metrics {
		_, err := s.pool.Exec(ctx, `
			INSERT INTO pluginhealth (recorded_at, plugin, metric, value)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (recorded_at) DO NOTHING`,
			ts, name, m.name, m.value)
		if err != nil {
			s.log.Error("plugin health: record sample", "plugin", name, "metric", m.name, "err", err)
		}
		ts = ts.Add(time.Microsecond)
	}
}

// maxHeartbeatGPUs bounds one beat's card rows: 5 metrics per card, so
// even a dense box stays a handful of INSERTs per 30s.
const maxHeartbeatGPUs = 16

// maxGPUSlugLen bounds the card slug inside the metric name. Slugs are
// reporter-computed and short by contract; the truncation is a backstop
// against a pathological name widening every row, not a naming scheme.
const maxGPUSlugLen = 64

func truncateMetric(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// ResolvePlugin reads one row's routable identity for the lifecycle
// endpoints: the name behind a row uuid, plus the operator switch. The
// page addresses rows by id; the engine sessions and the audit narrative
// still speak names, so this is the single translation point. found is
// false for unknown (or malformed) ids.
func (s *pluginStore) ResolvePlugin(ctx context.Context, id string) (name string, enabled bool, found bool, err error) {
	bctx, cancel := context.WithTimeout(ctx, registrationDBTimeout)
	defer cancel()
	err = s.pool.QueryRow(bctx,
		`SELECT name, enabled FROM plugins WHERE id = $1::uuid`, id).Scan(&name, &enabled)
	if err == pgx.ErrNoRows {
		return "", false, false, nil
	}
	if err != nil {
		s.log.Error("plugin registrations: resolve plugin", "err", err)
		return "", false, false, err
	}
	return name, enabled, true, nil
}

// SetEnabled flips the operator switch for one row (by id) and
// publishes the update event the plugins page is subscribed to. It
// returns the row's name for audit and session control. found is false
// for unknown ids.
func (s *pluginStore) SetEnabled(ctx context.Context, id string, enabled bool) (name string, found bool, err error) {
	bctx, cancel := context.WithTimeout(ctx, registrationDBTimeout)
	defer cancel()
	var rowID string
	err = s.pool.QueryRow(bctx,
		`UPDATE plugins SET enabled = $2 WHERE id = $1::uuid RETURNING id, name`,
		id, enabled).Scan(&rowID, &name)
	if err == pgx.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		s.log.Error("plugin registrations: roster switch", "err", err)
		return "", false, err
	}
	s.publish(bctx, "updated", rowID)
	return name, true, nil
}

// SetApproved flips the trust verdict for one row (by id) and publishes
// the update event the plugins page is subscribed to. Only the three
// known verdicts are accepted — anything else is a caller bug, and the
// row keeps its verdict. It returns the row's name for audit and session
// control. found is false for unknown ids.
func (s *pluginStore) SetApproved(ctx context.Context, id string, approved engine.Approval) (name string, found bool, err error) {
	switch approved {
	case engine.ApprovalApproved, engine.ApprovalPending, engine.ApprovalRejected:
	default:
		return "", false, fmt.Errorf("plugin registrations: unknown verdict %q", string(approved))
	}
	bctx, cancel := context.WithTimeout(ctx, registrationDBTimeout)
	defer cancel()
	var rowID string
	err = s.pool.QueryRow(bctx,
		`UPDATE plugins SET approved = $2 WHERE id = $1::uuid RETURNING id, name`,
		id, string(approved)).Scan(&rowID, &name)
	if err == pgx.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		s.log.Error("plugin registrations: trust verdict", "err", err)
		return "", false, err
	}
	s.publish(bctx, "updated", rowID)
	return name, true, nil
}

// Rebind clears the identity bound to the row with id, so the next
// eligible registration binds afresh. It is the operator's recovery when a
// plugin's identity legitimately changes; it also returns the row to
// pending, so trust is granted to the new identity explicitly rather than
// inherited by whoever registers first.
func (s *pluginStore) Rebind(ctx context.Context, id string) (name string, found bool, err error) {
	bctx, cancel := context.WithTimeout(ctx, registrationDBTimeout)
	defer cancel()
	var rowID string
	err = s.pool.QueryRow(bctx,
		`UPDATE plugins SET identity = NULL, approved = $2 WHERE id = $1::uuid RETURNING id, name`,
		id, string(engine.ApprovalPending)).Scan(&rowID, &name)
	if err == pgx.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		s.log.Error("plugin registrations: rebind", "err", err)
		return "", false, err
	}
	s.publish(bctx, "updated", rowID)
	return name, true, nil
}

// enrollTokenLifetime is how long a minted enrolment token works: one
// day, single use, after which the row's hash and expiry are cleared
// together (see ConsumeEnrollToken).
const enrollTokenLifetime = 24 * time.Hour

// errPluginNoStoredKey reports that an identity has no apikeys row to
// rotate — a peer-checked bootstrap identity whose key lives in memory,
// not in the table. Callers map it to 409 (nothing to rotate), never
// to a retryable error.
var errPluginNoStoredKey = errors.New("plugin registrations: no stored key for identity")

// IssueEnrollToken mints a one-time enrolment token for name, stores
// its hash and a 24h expiry on the plugin's row (upserted pending with
// no package/unit when absent), and returns the raw token once. The
// raw token is never stored — only its hash leaves this function.
func (s *pluginStore) IssueEnrollToken(ctx context.Context, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("plugin registrations: enrol token requires a name")
	}
	raw, hash, err := auth.GenerateAPIKey()
	if err != nil {
		return "", err
	}
	bctx, cancel := context.WithTimeout(ctx, registrationDBTimeout)
	defer cancel()
	var id string
	if err := s.pool.QueryRow(bctx, `
		INSERT INTO plugins (name, approved, enabled, connected, enroll_token_hash, enroll_expires_at)
		VALUES ($1, 'pending', true, false, $2, now() + interval '24 hours')
		ON CONFLICT (name) DO UPDATE SET
		    enroll_token_hash = EXCLUDED.enroll_token_hash,
		    enroll_expires_at = EXCLUDED.enroll_expires_at
		RETURNING id`, name, hash).Scan(&id); err != nil {
		s.log.Error("plugin registrations: issue enrol token", "plugin", name, "err", err)
		return "", err
	}
	return raw, nil
}

// ConsumeEnrollToken checks the token for name against its stored hash
// and expiry and, on a match, clears both columns in the same UPDATE
// statement that checked them — a used token works exactly once. It
// reports whether the token was accepted; storage errors read as
// refused (false plus the error).
func (s *pluginStore) ConsumeEnrollToken(ctx context.Context, name, token string) (bool, error) {
	name = strings.TrimSpace(name)
	if name == "" || token == "" {
		return false, nil
	}
	bctx, cancel := context.WithTimeout(ctx, registrationDBTimeout)
	defer cancel()
	var id string
	err := s.pool.QueryRow(bctx, `
		UPDATE plugins
		   SET enroll_token_hash = NULL, enroll_expires_at = NULL
		 WHERE name = $1
		   AND enroll_token_hash = $2
		   AND enroll_expires_at > now()
		RETURNING id`, name, auth.HashAPIKey(strings.TrimSpace(token))).Scan(&id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		s.log.Warn("plugin registrations: consume enrol token failed", "plugin", name, "err", err)
		return false, err
	}
	return true, nil
}

// KeyExpiry reports the latest live API-key expiry for identity (a
// users.id). Bootstrap identities hold in-memory keys with no apikeys
// row and read as absent (false) — they are never rotated. A NULL
// expiry (a key that never expires) also reads as absent: there is
// nothing to renew. Errors read as absent; rotation is an optimisation,
// never a gate.
func (s *pluginStore) KeyExpiry(ctx context.Context, identity string) (time.Time, bool) {
	if strings.TrimSpace(identity) == "" {
		return time.Time{}, false
	}
	bctx, cancel := context.WithTimeout(ctx, registrationDBTimeout)
	defer cancel()
	var exp *time.Time
	if err := s.pool.QueryRow(bctx, `
		SELECT expires_at FROM apikeys
		 WHERE user_id = $1::uuid
		   AND (expires_at IS NULL OR expires_at > now())
		 ORDER BY expires_at DESC NULLS LAST LIMIT 1`, identity).Scan(&exp); err != nil {
		return time.Time{}, false
	}
	if exp == nil || exp.IsZero() {
		return time.Time{}, false
	}
	return *exp, true
}

// RotateKey inserts a fresh enrolled key for identity (90-day expiry,
// name "enrolled") and moves every other still-valid key's expiry to
// ten minutes out, so an in-flight call using the old key still works
// while a leaked one stops working shortly after. Keys already
// expiring sooner are left alone (never extended). An identity with no
// apikeys row (a bootstrap identity) answers errPluginNoStoredKey.
func (s *pluginStore) RotateKey(ctx context.Context, identity string) (string, time.Time, error) {
	if strings.TrimSpace(identity) == "" {
		return "", time.Time{}, errPluginNoStoredKey
	}
	bctx, cancel := context.WithTimeout(ctx, registrationDBTimeout)
	defer cancel()
	var has bool
	if err := s.pool.QueryRow(bctx,
		`SELECT EXISTS(SELECT 1 FROM apikeys WHERE user_id = $1::uuid)`, identity).Scan(&has); err != nil {
		s.log.Warn("plugin registrations: rotate key lookup failed", "err", err)
		return "", time.Time{}, err
	}
	if !has {
		return "", time.Time{}, errPluginNoStoredKey
	}
	raw, hash, err := auth.GenerateAPIKey()
	if err != nil {
		return "", time.Time{}, err
	}
	if _, err := s.pool.Exec(bctx,
		`UPDATE apikeys SET expires_at = now() + interval '10 minutes'
		  WHERE user_id = $1::uuid
		    AND (expires_at IS NULL OR expires_at > now() + interval '10 minutes')`, identity); err != nil {
		s.log.Warn("plugin registrations: rotate key expire failed", "err", err)
		return "", time.Time{}, err
	}
	var expires time.Time
	if err := s.pool.QueryRow(bctx,
		`INSERT INTO apikeys (user_id, key_hash, name, expires_at)
		      VALUES ($1::uuid, $2, 'enrolled', now() + interval '90 days')
		 RETURNING expires_at`, identity, hash).Scan(&expires); err != nil {
		s.log.Warn("plugin registrations: rotate key insert failed", "err", err)
		return "", time.Time{}, err
	}
	if expires.IsZero() {
		expires = time.Now().Add(90 * 24 * time.Hour)
	}
	return raw, expires, nil
}

func (s *pluginStore) Disconnected(pluginID string) {
	s.mu.Lock()
	name, ok := s.names[pluginID]
	delete(s.names, pluginID)
	stillCurrent := ok && s.current[name] == pluginID
	if stillCurrent {
		delete(s.current, name)
	}
	s.mu.Unlock()
	if !stillCurrent {
		return // never registered a name, or already displaced by a takeover
	}

	ctx, cancel := context.WithTimeout(context.Background(), registrationDBTimeout)
	defer cancel()
	var id string
	err := s.pool.QueryRow(ctx, `
		UPDATE plugins
		   SET connected = false, last_seen_at = now()
		 WHERE name = $1
		RETURNING id`, name).Scan(&id)
	if err != nil {
		s.log.Error("plugin registrations: record disconnect", "plugin", name, "err", err)
		return
	}
	s.publish(ctx, "updated", id)
}

// publish emits the same metadata-only event a GraphQL mutation on the
// table would (see maybePublishEvent in internal/engine/schema.go), so
// pluginsEvents subscribers can't tell the server's direct
// writes from API writes. Notify on the pool is autocommit — the row
// change above has already committed when the NOTIFY fires.
func (s *pluginStore) publish(ctx context.Context, action, id string) {
	err := eventbus.Notify(ctx, s.pool, eventbus.Event{
		EventType:    "plugins." + action,
		ResourceType: "plugins",
		ResourceID:   id,
	})
	if err != nil {
		s.log.Error("plugin registrations: publish event", "action", action, "err", err)
	}
}
