package engine

import (
	"context"
	"fmt"
	"strings"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
)

// RegisterPermissionHooks installs wildcard hooks on h that consult
// the permissions.Engine before every list, read, create, update,
// delete, and subscribe. It is the production wiring for the
// permissions subsystem; tests typically skip it by passing a fresh
// *Hooks (or nil) to BuildGraphQLSchema.
//
// The mapping from engine phase → permissions action mirrors the rest
// of the framework: list/read → "read", create/update → "write",
// delete → "delete", subscribe → "subscribe". Resolvers that want to
// distinguish list-vs-get can register their own hooks.
//
// rec, when non-nil, receives every denial as a result=denied trail
// row (failed access attempts are what auditors ask for first). The
// denial write is bounded and log-and-continue — it never masks the
// denial itself.
func RegisterPermissionHooks(h *Hooks, eng *permissions.Engine, rec *auditRecorder, scope WriteScope, ds DataSource, s ir.Schema) {
	if h == nil || eng == nil {
		return
	}
	h.BeforeList(AllTables, func(ctx context.Context, t ir.TableDef, _ *ListOptions) error {
		return authorize(ctx, eng, rec, "read", t.Name)
	})
	h.BeforeRead(AllTables, func(ctx context.Context, t ir.TableDef, _ any) error {
		return authorize(ctx, eng, rec, "read", t.Name)
	})
	h.BeforeCreate(AllTables, func(ctx context.Context, t ir.TableDef, values map[string]any) error {
		if err := authorizeWriteCond(ctx, eng, rec, scope, ds, t, "write", "create", nil, values); err != nil {
			return err
		}
		// Naming another person as a ticket's owner at creation needs
		// change_owner on the kind, at the ticket's group, for every
		// caller. A create with no owner, or with the caller as owner,
		// needs nothing new: the owner auto-fill stamps the caller.
		if !isTicketUpdateTable(t) {
			return nil
		}
		owner, present := values["owner_user_id"]
		if !present || owner == nil {
			return nil
		}
		ownerID := canonicalTicketValue(owner)
		if ownerID == "" {
			return nil
		}
		if u, ok := auth.UserFromContext(ctx); ok && ownerID == u.ID {
			return nil
		}
		if err := authorizeWriteCond(ctx, eng, rec, scope, ds, t, permissions.ActionChangeOwner, "create", nil, values); err != nil {
			return fmt.Errorf("%s: naming another person as the owner needs the change_owner permission", t.Name)
		}
		return nil
	})
	h.BeforeUpdate(AllTables, func(ctx context.Context, t ir.TableDef, id any, values map[string]any) error {
		// Ticket updates authorize per changed column (transition /
		// assign / change_owner plus write for anything else); creates
		// stay write-only. Non-ticket tables authorize write as before.
		// The kind-view merge in tickets.go already authorizes against
		// the kind's resource, so this gates once on that resource and
		// never double-gates the anchor.
		if isTicketUpdateTable(t) {
			return authorizeTicketUpdate(ctx, eng, rec, scope, s, ds, t, id, values)
		}
		return authorizeWriteCond(ctx, eng, rec, scope, ds, t, "write", "update", id, values)
	})
	h.BeforeDelete(AllTables, func(ctx context.Context, t ir.TableDef, id any) error {
		return authorizeWriteCond(ctx, eng, rec, scope, ds, t, "delete", "delete", id, nil)
	})
	h.BeforeSubscribe(AllTables, func(ctx context.Context, t ir.TableDef) error {
		return authorize(ctx, eng, rec, "subscribe", t.Name)
	})
	// A granted or scoped channel authorizes like a table, on the
	// resource "channel:<declared name>": write to publish, subscribe to
	// listen. The pattern is the resource, so one grant covers a family.
	// A scoped publish names a group, and the grant has to reach it; so has
	// the subscriber's, for each event.
	h.BeforeChannel(AllTables, func(ctx context.Context, ch ir.ChannelDef, action, groupID string) error {
		if groupID == "" || scope == nil {
			return authorize(ctx, eng, rec, action, ch.Resource())
		}
		path, err := groupPathOf(ctx, scope, groupID)
		if err != nil {
			return err
		}
		return authorizeAt(ctx, eng, rec, action, ch.Resource(), path)
	})
	h.ChannelReach(func(ctx context.Context, ch ir.ChannelDef, groupID string) (bool, error) {
		return AllowedInGroup(ctx, eng, scope, "subscribe", ch.Resource(), groupID)
	})

	// RolePermissions.action is the closed vocabulary in
	// internal/permissions (ValidActions): reject anything else before it
	// reaches the DataSource so a typo never becomes a silent no-op grant.
	validateAction := func(_ context.Context, _ ir.TableDef, input map[string]any) error {
		return validateRolePermissionAction(input)
	}
	h.BeforeCreate("RolePermissions", func(ctx context.Context, t ir.TableDef, input map[string]any) error {
		if err := validateAction(ctx, t, input); err != nil {
			return err
		}
		return validateRolePermissionCondition(ctx, ds, s, nil, input)
	})
	h.BeforeUpdate("RolePermissions", func(ctx context.Context, t ir.TableDef, id any, input map[string]any) error {
		if err := validateAction(ctx, t, input); err != nil {
			return err
		}
		return validateRolePermissionCondition(ctx, ds, s, id, input)
	})

	// A write to a permission-bearing table changes what the engine's cached
	// rule sets should say, and API-key identities carry a constant permission
	// version — the version key alone never invalidates them. Dropping the
	// whole cache on such writes is coarse but correct, and these tables
	// change orders of magnitude less often than Authorize runs. This fires by
	// table name, not shape: which tables store permissions is intrinsic
	// knowledge of the permissions subsystem, exactly like the resource-name
	// normalisation in authorize.
	for _, table := range []string{"RolePermissions", "GroupRoles", "Memberships"} {
		h.AfterCreate(table, func(ctx context.Context, t ir.TableDef, row map[string]any) error {
			eng.Invalidate()
			return nil
		})
		h.AfterUpdate(table, func(ctx context.Context, t ir.TableDef, row map[string]any) error {
			eng.Invalidate()
			return nil
		})
		h.AfterDelete(table, func(ctx context.Context, t ir.TableDef, id any) error {
			eng.Invalidate()
			return nil
		})
	}
}

// pluginRecordMode, when true, turns plugin denials into observations: the
// denial is logged and audited as permission.observed and the request
// proceeds. It exists for the mci checker's dynamic pass and for migrating a
// deployment; it is never the default. Set from server config
// (plugin_permissions = enforce | record).
var pluginRecordMode bool

// SetPluginRecordMode switches plugin-denial handling: false (default) denies,
// true observes and allows. Single-process global; the server sets it once at
// boot from configuration, tests set it per case.
func SetPluginRecordMode(record bool) { pluginRecordMode = record }

// pluginCallerID reports the plugin service-account id behind ctx, if the
// caller authenticated as a plugin principal.
func pluginCallerID(ctx context.Context) (string, bool) {
	u, ok := auth.UserFromContext(ctx)
	if !ok || u.Kind != "plugin" {
		return "", false
	}
	return u.ID, true
}

// ObservePluginDenial applies record mode to a denial outside the table
// path — an invoke grant on a handler. It reports whether the request
// proceeds: true only when the caller is a plugin and record mode is on,
// in which case the would-be denial is logged and audited as
// permission.observed exactly as a table denial is. audit may be nil.
func ObservePluginDenial(ctx context.Context, audit *AuditConfig, resourceType, action string) bool {
	pluginID, isPlugin := pluginCallerID(ctx)
	if !isPlugin || !pluginRecordMode {
		return false
	}
	newAuditRecorder(audit).recordObserved(ctx, pluginID, resourceType, action)
	return true
}

// recordObserved writes a permission.observed row for a plugin denial under
// record mode: the request proceeds, but the would-be denial stays on the
// trail with the plugin, resource and action named.
func (r *auditRecorder) recordObserved(ctx context.Context, pluginID, resourceType, action string) {
	if r == nil {
		return
	}
	actorID, actorKind, actorName, viaID := auditActor(ctx)
	req := auditRequestFrom(ctx)
	source := req.source
	if source == "" {
		source = "graphql"
	}
	if r.log != nil {
		r.log.Info("plugin permission observed (record mode)",
			"plugin", pluginID, "resource", resourceType, "action", action)
	}
	// No eventbus.Notify here: an observation is a read, not a mutation.
	// Publishing "<resource>.inserted" for it wakes every subscriber of
	// that table (chat threads, plugin event handlers), whose refetch
	// reads are observed in turn — a self-sustaining read→event→refetch
	// loop. The audit row below stays queryable; that is the trail.
	tctx, cancel := context.WithTimeout(context.Background(), auditDBTimeout)
	defer cancel()
	var id string
	err := r.db.QueryRow(tctx, auditInsertSQL,
		nullText(actorID), nullText(actorKind), nullText(actorName),
		"permission.observed", resourceType, nil, nil,
		nil, nil, "ok",
		"plugin "+pluginID+" observed "+action+" "+resourceType+" (record mode)",
		nullText(source), nullText(req.ip), nullText(viaID),
	).Scan(&id)
	if err != nil {
		r.fail("insert observed", err, resourceType, action)
		return
	}
}

// WriteScope refines authorization for writes whose authority depends on
// the row rather than the table. The server supplies it (cmd/omni); nil
// keeps the table-level check alone.
//
// **invariant:** a write to a table WriteScope anchors is allowed only
// when it is authorized at every path TargetPaths returns. Plugins go
// through the same TargetPaths and engine as humans; the only remaining
// plugin special-case is the all-groups branch in groupResolver, kept
// deliberately so a plugin serving every tenant keeps cross-tenant
// visibility.
type WriteScope interface {
	// TargetPaths returns the group paths a write must be authorized at:
	// the group the row belongs to, and for a move also where it goes. An
	// empty result means the table is not group-anchored and the write is
	// authorized anywhere, as before. id is nil on create; values is nil on
	// delete. An error refuses the write.
	TargetPaths(ctx context.Context, table string, id any, values map[string]any) ([]string, error)
}

// groupPathOf is where a group is in the tree.
//
// **On an unknown group, or one that has no place yet:** an error, so that
// nobody mistakes "nowhere" for the empty path, which means "anywhere".
func groupPathOf(ctx context.Context, scope WriteScope, groupID string) (string, error) {
	paths, err := scope.TargetPaths(ctx, "groups", groupID, nil)
	if err != nil {
		return "", err
	}
	if len(paths) != 1 || paths[0] == "" {
		return "", fmt.Errorf("group %q is not in the group tree", groupID)
	}
	return paths[0], nil
}

// AllowedInGroup reports whether the caller holds a grant for action on
// resource that reaches the group: held in it, in a group above it or in the
// root group. The rules are those of the caller's permission version. It records nothing. A nil scope knows no groups and leaves the
// check at "held somewhere", as for writes.
func AllowedInGroup(ctx context.Context, eng *permissions.Engine, scope WriteScope, action, resource, groupID string) (bool, error) {
	path := ""
	if scope != nil {
		p, err := groupPathOf(ctx, scope, groupID)
		if err != nil {
			return false, err
		}
		path = p
	}
	u, _ := auth.UserFromContext(ctx)
	return eng.Authorize(ctx, permissions.Request{
		UserID: u.ID, PermissionVersion: u.PermissionVersion, ActorKind: u.Kind,
		ResourceType: strings.ToLower(resource), Action: action, TargetPath: path,
	})
}

// authorizeWrite is authorize for creates, updates, and deletes: the grant
// must reach every group the row is anchored in, not merely exist somewhere.
func authorizeWrite(ctx context.Context, eng *permissions.Engine, rec *auditRecorder, scope WriteScope, action, table string, id any, values map[string]any) error {
	if scope == nil {
		return authorize(ctx, eng, rec, action, table)
	}
	lt := strings.ToLower(table)
	paths, err := scope.TargetPaths(ctx, lt, id, values)
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return authorize(ctx, eng, rec, action, table)
	}
	for _, p := range paths {
		if err := authorizeAt(ctx, eng, rec, action, table, p); err != nil {
			return err
		}
	}
	return nil
}

// authorizeWriteCond is authorizeWrite with conditional-rule rows: when a
// resolved rule for the action carries a condition, the row(s) are built
// (create: the row being written; delete: the stored row; update: the
// stored row and the patched row) and passed to the engine.
func authorizeWriteCond(ctx context.Context, eng *permissions.Engine, rec *auditRecorder, scope WriteScope, ds DataSource, t ir.TableDef, action, kind string, id any, values map[string]any) error {
	if scope == nil {
		rows, err := conditionRowsFor(ctx, eng, ds, t, action, kind, id, values)
		if err != nil {
			return err
		}
		return authorizeAtWithRows(ctx, eng, rec, action, t.Name, "", rows)
	}
	lt := strings.ToLower(t.Name)
	paths, err := scope.TargetPaths(ctx, lt, id, values)
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		rows, err := conditionRowsFor(ctx, eng, ds, t, action, kind, id, values)
		if err != nil {
			return err
		}
		return authorizeAtWithRows(ctx, eng, rec, action, t.Name, "", rows)
	}
	for _, p := range paths {
		rows, err := conditionRowsForPath(ctx, eng, ds, t, action, kind, p, id, values)
		if err != nil {
			return err
		}
		if err := authorizeAtWithRows(ctx, eng, rec, action, t.Name, p, rows); err != nil {
			return err
		}
	}
	return nil
}

// authorize checks action on table with no target group: a grant held in
// any group allows it. Reads and subscribes use it; @scoped tables then
// filter rows by membership separately.
func authorize(ctx context.Context, eng *permissions.Engine, rec *auditRecorder, action, table string) error {
	return authorizeAt(ctx, eng, rec, action, table, "")
}

// validateRolePermissionAction rejects a RolePermissions write whose
// action is outside the closed vocabulary. Absent action on update is
// fine (a patch touching only effect/conditions); a present-but-unknown
// action is a caller bug, not a grant.
func validateRolePermissionAction(input map[string]any) error {
	v, present := input["action"]
	if !present {
		return nil
	}
	s, _ := v.(string)
	if s == "" {
		if v == nil {
			return nil
		}
		if fmt.Sprint(v) == "" {
			return nil
		}
	}
	if !permissions.IsValidAction(fmt.Sprint(v)) {
		return fmt.Errorf("rolepermissions: unknown action %q — want one of read, write, delete, subscribe, invoke, transition, assign, change_owner", fmt.Sprint(v))
	}
	return nil
}

// authorizeAt is the single permissions.Engine call site, factored out
// so the per-phase hook wrappers above stay readable. An
// unauthenticated request maps to user ID "" and is denied unless the
// schema declares the table public. Plugins authorize like humans: no
// bypass by principal kind remains.
func authorizeAt(ctx context.Context, eng *permissions.Engine, rec *auditRecorder, action, table, targetPath string) error {
	return authorizeAtWithRows(ctx, eng, rec, action, table, targetPath, nil)
}

// authorizeDecision is the recording-free core of authorizeAtWithRows:
// it reports whether the engine allows (action, table, targetPath) for
// the caller in ctx, judged against rows (nil for a row-less question).
// The write path calls it through authorizeAtWithRows, which records a
// denial (and the plugin record-mode observation) around the decision;
// _access calls it directly so asking records nothing. An error means
// the check itself failed — the write path errors, _access fails closed.
func authorizeDecision(ctx context.Context, eng *permissions.Engine, action, table, targetPath string, rows []map[string]any) (bool, error) {
	u, ok := auth.UserFromContext(ctx)
	userID, actorKind := "", ""
	if ok {
		userID, actorKind = u.ID, u.Kind
	}
	return eng.Authorize(ctx, permissions.Request{
		UserID:       userID,
		ResourceType: strings.ToLower(table),
		Action:       action,
		TargetPath:   targetPath,
		ActorKind:    actorKind,
		Rows:         rows,
	})
}

// authorizeWriteDecision is authorizeWriteCond's recording-free core:
// the decision a write of action on t at id/values would get, without
// recording a denial and without the TicketLog side effect. It mirrors
// authorizeWriteCond's path resolution (WriteScope TargetPaths, falling
// back to the table-level check) and its conditional-rule row building.
func authorizeWriteDecision(ctx context.Context, eng *permissions.Engine, scope WriteScope, ds DataSource, t ir.TableDef, action, kind string, id any, values map[string]any) (bool, error) {
	if scope == nil {
		rows, err := conditionRowsFor(ctx, eng, ds, t, action, kind, id, values)
		if err != nil {
			return false, err
		}
		return authorizeDecision(ctx, eng, action, t.Name, "", rows)
	}
	lt := strings.ToLower(t.Name)
	paths, err := scope.TargetPaths(ctx, lt, id, values)
	if err != nil {
		return false, err
	}
	if len(paths) == 0 {
		rows, err := conditionRowsFor(ctx, eng, ds, t, action, kind, id, values)
		if err != nil {
			return false, err
		}
		return authorizeDecision(ctx, eng, action, t.Name, "", rows)
	}
	for _, p := range paths {
		rows, err := conditionRowsForPath(ctx, eng, ds, t, action, kind, p, id, values)
		if err != nil {
			return false, err
		}
		ok, err := authorizeDecision(ctx, eng, action, t.Name, p, rows)
		if err != nil || !ok {
			return ok, err
		}
	}
	return true, nil
}
