package main

import (
	"context"
	"log/slog"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/permissions"
)

// ticketActions are the three permission actions baked into the ticket
// primitive (Plan 103): transition (state_id), assign (assignee_id) and
// change_owner (owner_user_id). Only ticket resources carry them.
var ticketActions = []string{
	permissions.ActionTransition,
	permissions.ActionAssign,
	permissions.ActionChangeOwner,
}

// ticketActionResources lists the lower-cased permission resources the
// ticket actions authorize on, from the merged schema: the Tickets anchor
// plus every `ticket` block — core and plugin-fragment kinds alike. The
// same rule bootstrap's generated ticketResources applies to core
// tables, computed at runtime so kinds a plugin fragment declares are
// included. Sorted for a deterministic statement.
func ticketActionResources(s ir.Schema) []string {
	out := []string{strings.ToLower(ir.TicketAnchorTable)}
	for _, name := range s.TableNames() {
		if strings.EqualFold(name, ir.TicketAnchorTable) {
			continue
		}
		if s.Tables[name].Ticket != nil {
			out = append(out, strings.ToLower(name))
		}
	}
	sort.Strings(out)
	return out
}

// grandfatherTicketActionsSQL copies every `write` rule on a ticket
// resource into transition, assign and change_owner rules for the same
// role and resource, conditions included, so a role that could move,
// reassign or re-own a ticket before the actions existed still can. Deny
// rules are copied as denies: a `deny write bugs` that blocked a state
// move before the upgrade must still block it after, or an allow copied
// from another role would widen what that holder can do.
//
// The first NOT EXISTS is the one-shot guard: it fires only while no
// rolepermissions row anywhere carries a ticket action. Once anything
// holds one — this statement's own output, bootstrap's system_admin seed,
// a fragment approval or an operator's grant — later boots grant nothing,
// so a role an operator deliberately narrowed (write without transition)
// is never widened again. A fresh database has no write rows and no-ops.
// The second NOT EXISTS skips a grant already present.
//
// $1 is the ticket resource set, $2 the ticket actions. The CTE returns
// the grant count and the distinct roles that gained one, for the
// permission_version bump.
const grandfatherTicketActionsSQL = `
WITH ins AS (
  INSERT INTO rolepermissions (group_role_id, resource, action, effect, conditions)
  SELECT DISTINCT rp.group_role_id, rp.resource, a.action, rp.effect, rp.conditions
    FROM rolepermissions rp
   CROSS JOIN unnest($2::text[]) AS a(action)
   WHERE lower(rp.action) = 'write'
     AND rp.effect IN ('allow', 'deny')
     AND lower(rp.resource) = ANY($1::text[])
     AND NOT EXISTS (SELECT 1 FROM rolepermissions g WHERE lower(g.action) = ANY($2::text[]))
     AND NOT EXISTS (SELECT 1 FROM rolepermissions x
                      WHERE x.group_role_id = rp.group_role_id
                        AND x.resource = rp.resource
                        AND x.action = a.action
                        AND x.effect = rp.effect
                        AND x.conditions IS NOT DISTINCT FROM rp.conditions)
  RETURNING group_role_id
)
SELECT count(*), COALESCE(array_agg(DISTINCT group_role_id::text), '{}') FROM ins`

// grandfatherBumpSQL ends the sessions of every member of a role that
// gained a grant, as every other grant change does (revocation.go). The
// grant-version trigger does the same once installed; this covers the
// boot that runs before ensureGrantVersionTrigger.
const grandfatherBumpSQL = `UPDATE users SET permission_version = permission_version + 1
 WHERE id IN (SELECT user_id FROM memberships WHERE group_role_id::text = ANY($1::text[]))`

// ticketGrandfatherDB is the slice of pgxpool.Pool the grandfather needs;
// tests substitute a fake transaction.
type ticketGrandfatherDB interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// grandfatherTicketActions gives every existing `write` holder on a
// ticket resource the three ticket actions, exactly once, at the upgrade
// that introduces them. Without it the first boot of the ticket-action
// gate would stop every state move in the system: no role on an existing
// install holds transition yet, and a state-only update needs it instead
// of write (internal/engine/ticket_permissions.go).
//
// Callers run it after the schema is loaded (resources come from the
// merged IR, so plugin-fragment ticket kinds are covered) and BEFORE
// bootstrap.Run: bootstrap seeds system_admin's ticket actions, which
// would trip the one-shot guard and leave every other role ungranted.
//
// One transaction: the grants and the members' permission_version bump
// land together. Deployments whose schema predates permission_version
// skip the bump.
func grandfatherTicketActions(ctx context.Context, db ticketGrandfatherDB, resources []string, log *slog.Logger) error {
	if len(resources) == 0 {
		return nil
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var granted int64
	var roles []string
	if err := tx.QueryRow(ctx, grandfatherTicketActionsSQL, resources, ticketActions).Scan(&granted, &roles); err != nil {
		return err
	}
	if len(roles) > 0 {
		var hasVersion bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM information_schema.columns
			  WHERE table_schema = current_schema() AND table_name = 'users' AND column_name = 'permission_version')`,
		).Scan(&hasVersion); err != nil {
			return err
		}
		if hasVersion {
			if _, err := tx.Exec(ctx, grandfatherBumpSQL, roles); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if granted > 0 && log != nil {
		log.Info("ticket actions: grandfathered write holders onto transition/assign/change_owner",
			"grants", granted, "roles", len(roles))
	}
	return nil
}
