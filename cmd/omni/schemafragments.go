package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/schemaops"
)

// Schema fragments: the recorded schema as a SET of named parts rather than
// one text. The persistence layer lives in internal/schemaops (shared with
// the offline CLIs so every writer records the same way); this file holds
// what is specific to the server: fragment ownership on whole-schema
// submissions and the `core` fallback.

// coreFragment is the fragment holding omni's own vocabulary — everything not
// claimed by a plugin.
const coreFragment = "core"

// routeWholeSchema splits a full-schema submission back into fragments,
// keeping each block with the fragment that already owns it and putting
// everything else in core.
//
// Blocks are owned by kind+name, not name alone: a `rename WorkflowStates`
// block and the `table WorkflowStates` block are different owners waiting
// to collide (the rename lives with whoever owns the rows — the plugin —
// while the table lives with core). Keying by name only would route the
// table into the plugin's fragment on round-trip and declare it twice on
// the next merge. By the same token, renames for one table should live in
// a single fragment; two fragments renaming the same table is a collision
// this routing cannot see.
//
// This is what lets a client that knows nothing about fragments keep working:
// GET /schema/dsl returns the merged text, and POSTing it back round-trips
// instead of duplicating every plugin-owned table into core. A block that
// disappeared from the submission is dropped from whichever fragment held it,
// so a whole-schema apply can still remove a table.
func routeWholeSchema(frags []schemaops.Fragment, dsl string) []schemaops.Fragment {
	owner := map[string]string{} // kind+"\x00"+name → fragment that owns it
	for _, f := range frags {
		for _, b := range parser.SplitBlocks([]byte(f.DSL)) {
			owner[b.Kind+"\x00"+b.Name] = f.Name
		}
	}
	bodies := map[string][]string{}
	for _, b := range parser.SplitBlocks([]byte(dsl)) {
		to := owner[b.Kind+"\x00"+b.Name]
		if to == "" {
			to = coreFragment
		}
		bodies[to] = append(bodies[to], b.Text)
	}
	prev := make(map[string]schemaops.Fragment, len(frags))
	for _, f := range frags {
		prev[f.Name] = f
	}
	out := make([]schemaops.Fragment, 0, len(bodies))
	for name, blocks := range bodies {
		// The owner columns travel with the fragment: re-routing text
		// must not erase who owns it.
		p := prev[name]
		out = append(out, schemaops.Fragment{Name: name, DSL: strings.Join(blocks, "\n\n") + "\n", OwnerKind: p.OwnerKind, OwnerID: p.OwnerID})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// fragmentGrantDB is the slice of the DDL pool grantFragmentTables needs.
type fragmentGrantDB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// fragmentTableActions are the four table actions a schema approval grants on
// every table the approved fragment declares. On every `ticket` block it
// also grants the ticket actions (ticketActions: transition, assign,
// change_owner) — a kind nobody may transition is a kind nobody can move.
var fragmentTableActions = []string{"read", "write", "delete", "subscribe"}

// savedViewsResource is the core table a group's screens are published to.
// A group fragment's applying role converges its grants on it (additive only)
// so a role that declares tables can publish a view over them.
const savedViewsResource = "savedviews"

// grantFragmentTables grants plugin:<name> the four table actions on every
// table the approved fragment declares, plus the three ticket actions on
// every ticket kind it declares, and revokes those grants on resources the
// new fragment no longer declares. Owning the vocabulary and being trusted
// with it are one decision; the plugin never declares these.
//
// A no-op when name is not a plugin row (core fragments, legacy applies).
// Declared-manifest resources are kept: revocation only drops table grants
// outside both the new fragment and the recorded manifest. Log-and-continue;
// a failed grant must not fail the apply that already committed.
func grantFragmentTables(ctx context.Context, db fragmentGrantDB, log *slog.Logger, plugin, dsl string) {
	if plugin == "" || plugin == coreFragment {
		return
	}
	var identity, declaredRaw string
	if err := db.QueryRow(ctx,
		`SELECT COALESCE(identity, ''), COALESCE(declared_permissions::text, '') FROM plugins WHERE name = $1`,
		plugin).Scan(&identity, &declaredRaw); err != nil {
		return // not a plugin fragment — nothing to grant
	}
	tables := fragmentTables(dsl)
	tickets := fragmentTickets(dsl)
	var sysGroup string
	if err := db.QueryRow(ctx,
		`SELECT id::text FROM groups WHERE path = 'system'`).Scan(&sysGroup); err != nil {
		if log != nil {
			log.Warn("fragment grants: system group lookup failed", "plugin", plugin, "err", err)
		}
		return
	}
	role := pluginRoleName(plugin)
	if _, err := db.Exec(ctx,
		`INSERT INTO grouproles (group_id, name) SELECT $1::uuid, $2 WHERE NOT EXISTS (SELECT 1 FROM grouproles WHERE group_id = $1::uuid AND name = $2)`,
		sysGroup, role); err != nil && log != nil {
		log.Warn("fragment grants: ensure role failed", "plugin", plugin, "err", err)
	}
	var roleID string
	if err := db.QueryRow(ctx,
		`SELECT id::text FROM grouproles WHERE group_id = $1::uuid AND name = $2`,
		sysGroup, role).Scan(&roleID); err != nil {
		if log != nil {
			log.Warn("fragment grants: role lookup failed", "plugin", plugin, "err", err)
		}
		return
	}
	// system_admin holds every core table (bootstrap seeds it from the
	// generated resource list, ticket actions on ticket kinds included); a
	// plugin's tables are no different. Without this, a fresh install's
	// operator could not read a plugin's tickets, nor move them.
	// Only grants: what an operator holds is never revoked here.
	var adminRole string
	if err := db.QueryRow(ctx,
		`SELECT id::text FROM grouproles WHERE group_id = $1::uuid AND name = $2`,
		sysGroup, "system_admin").Scan(&adminRole); err != nil {
		if log != nil {
			log.Warn("fragment grants: system_admin lookup failed", "plugin", plugin, "err", err)
		}
	} else {
		for _, table := range tables {
			for _, action := range fragmentTableActions {
				if _, err := db.Exec(ctx,
					`INSERT INTO rolepermissions (group_role_id, resource, action, effect) SELECT $1::uuid, $2, $3, 'allow' WHERE NOT EXISTS (SELECT 1 FROM rolepermissions WHERE group_role_id = $1::uuid AND resource = $2 AND action = $3)`,
					adminRole, table, action); err != nil && log != nil {
					log.Warn("fragment grants: system_admin grant failed", "plugin", plugin, "resource", table, "action", action, "err", err)
				}
			}
		}
		for _, kind := range tickets {
			for _, action := range ticketActions {
				if _, err := db.Exec(ctx,
					`INSERT INTO rolepermissions (group_role_id, resource, action, effect) SELECT $1::uuid, $2, $3, 'allow' WHERE NOT EXISTS (SELECT 1 FROM rolepermissions WHERE group_role_id = $1::uuid AND resource = $2 AND action = $3)`,
					adminRole, kind, action); err != nil && log != nil {
					log.Warn("fragment grants: system_admin grant failed", "plugin", plugin, "resource", kind, "action", action, "err", err)
				}
			}
		}
	}
	for _, table := range tables {
		for _, action := range fragmentTableActions {
			if _, err := db.Exec(ctx,
				`INSERT INTO rolepermissions (group_role_id, resource, action, effect) SELECT $1::uuid, $2, $3, 'allow' WHERE NOT EXISTS (SELECT 1 FROM rolepermissions WHERE group_role_id = $1::uuid AND resource = $2 AND action = $3)`,
				roleID, table, action); err != nil && log != nil {
				log.Warn("fragment grants: grant failed", "plugin", plugin, "resource", table, "action", action, "err", err)
			}
		}
	}
	// A channel the fragment declares is the plugin's to use both ways:
	// it publishes on it (write) and may listen to it (subscribe).
	channels := fragmentChannels(dsl)
	for _, channel := range channels {
		for _, action := range fragmentChannelActions {
			if _, err := db.Exec(ctx,
				`INSERT INTO rolepermissions (group_role_id, resource, action, effect) SELECT $1::uuid, $2, $3, 'allow' WHERE NOT EXISTS (SELECT 1 FROM rolepermissions WHERE group_role_id = $1::uuid AND resource = $2 AND action = $3)`,
				roleID, channel, action); err != nil && log != nil {
				log.Warn("fragment grants: grant failed", "plugin", plugin, "resource", channel, "action", action, "err", err)
			}
		}
	}
	for _, kind := range tickets {
		for _, action := range ticketActions {
			if _, err := db.Exec(ctx,
				`INSERT INTO rolepermissions (group_role_id, resource, action, effect) SELECT $1::uuid, $2, $3, 'allow' WHERE NOT EXISTS (SELECT 1 FROM rolepermissions WHERE group_role_id = $1::uuid AND resource = $2 AND action = $3)`,
				roleID, kind, action); err != nil && log != nil {
				log.Warn("fragment grants: grant failed", "plugin", plugin, "resource", kind, "action", action, "err", err)
			}
		}
	}
	keep := map[string]bool{}
	for _, t := range tables {
		keep[t] = true
	}
	for _, c := range channels {
		keep[c] = true
	}
	for _, g := range parseDeclaredRaw(declaredRaw) {
		keep[strings.ToLower(g.Resource)] = true
	}
	keepList := make([]string, 0, len(keep))
	for k := range keep {
		keepList = append(keepList, k)
	}
	if len(keepList) == 0 {
		if _, err := db.Exec(ctx,
			`DELETE FROM rolepermissions WHERE group_role_id = $1::uuid AND action IN ('read','write','delete','subscribe','transition','assign','change_owner') AND resource NOT LIKE 'handler:%'`,
			roleID); err != nil && log != nil {
			log.Warn("fragment grants: revoke failed", "plugin", plugin, "err", err)
		}
	} else {
		if _, err := db.Exec(ctx,
			`DELETE FROM rolepermissions WHERE group_role_id = $1::uuid AND action IN ('read','write','delete','subscribe','transition','assign','change_owner') AND resource NOT LIKE 'handler:%' AND NOT (resource = ANY($2))`,
			roleID, keepList); err != nil && log != nil {
			log.Warn("fragment grants: revoke failed", "plugin", plugin, "err", err)
		}
	}
	if identity != "" {
		_, _ = db.Exec(ctx,
			`UPDATE users SET permission_version = permission_version + 1 WHERE id = $1::uuid`, identity)
	}
}

// grantGroupFragmentTables converges one role's table grants to a group
// fragment's new text, mirroring approval: the four table actions on every
// table the fragment declares (and the three ticket actions on every ticket
// kind) are granted, along with the same four actions on the core savedviews
// table (never revoked), and those grants are revoked for tables the fragment
// no longer declares. Unlike the plugin path only
// the old-minus-new tables are revoked — the role is a normal tenant role
// that may hold other grants through the rule editor, and those are
// untouched. Owning the vocabulary and being trusted with it are one
// decision; @scoped still gates every row by membership.
//
// A no-op for an empty role. Log-and-continue; a failed grant must not
// fail the apply that already committed. Callers invalidate the permission
// cache afterwards so the new rules take effect.
func grantGroupFragmentTables(ctx context.Context, db fragmentGrantDB, log *slog.Logger, roleID, oldDSL, newDSL string) {
	if roleID == "" {
		return
	}
	warn := func(msg string, args ...any) {
		if log != nil {
			log.Warn(msg, args...)
		}
	}
	next := fragmentTables(newDSL)
	nextTickets := fragmentTickets(newDSL)
	prev := fragmentTables(oldDSL)
	keep := make(map[string]bool, len(next)+1)
	for _, t := range next {
		keep[t] = true
	}
	// SavedViews is core, not declared by the fragment: grant it, and never
	// let the revoke below treat it as a dropped table.
	keep[savedViewsResource] = true
	for _, table := range append(append([]string{}, next...), savedViewsResource) {
		for _, action := range fragmentTableActions {
			if _, err := db.Exec(ctx,
				`INSERT INTO rolepermissions (group_role_id, resource, action, effect) SELECT $1::uuid, $2, $3, 'allow' WHERE NOT EXISTS (SELECT 1 FROM rolepermissions WHERE group_role_id = $1::uuid AND resource = $2 AND action = $3)`,
				roleID, table, action); err != nil {
				warn("group fragment grants: grant failed", "resource", table, "action", action, "err", err)
			}
		}
	}
	// Channels converge the same way as tables: declared ones are granted
	// both ways, ones the fragment stopped declaring are revoked.
	nextChannels := fragmentChannels(newDSL)
	for _, c := range nextChannels {
		keep[c] = true
	}
	for _, channel := range nextChannels {
		for _, action := range fragmentChannelActions {
			if _, err := db.Exec(ctx,
				`INSERT INTO rolepermissions (group_role_id, resource, action, effect) SELECT $1::uuid, $2, $3, 'allow' WHERE NOT EXISTS (SELECT 1 FROM rolepermissions WHERE group_role_id = $1::uuid AND resource = $2 AND action = $3)`,
				roleID, channel, action); err != nil {
				warn("group fragment grants: grant failed", "resource", channel, "action", action, "err", err)
			}
		}
	}
	for _, kind := range nextTickets {
		for _, action := range ticketActions {
			if _, err := db.Exec(ctx,
				`INSERT INTO rolepermissions (group_role_id, resource, action, effect) SELECT $1::uuid, $2, $3, 'allow' WHERE NOT EXISTS (SELECT 1 FROM rolepermissions WHERE group_role_id = $1::uuid AND resource = $2 AND action = $3)`,
				roleID, kind, action); err != nil {
				warn("group fragment grants: grant failed", "resource", kind, "action", action, "err", err)
			}
		}
	}
	var drop []string
	for _, t := range append(prev, fragmentChannels(oldDSL)...) {
		if !keep[t] {
			drop = append(drop, t)
		}
	}
	if len(drop) > 0 {
		if _, err := db.Exec(ctx,
			`DELETE FROM rolepermissions WHERE group_role_id = $1::uuid AND action IN ('read','write','delete','subscribe','transition','assign','change_owner') AND resource = ANY($2)`,
			roleID, drop); err != nil {
			warn("group fragment grants: revoke failed", "err", err)
		}
	}
	// The role's members cached the old rule set; bump them so the
	// permission engine re-resolves on their next request.
	if _, err := db.Exec(ctx,
		`UPDATE users SET permission_version = permission_version + 1 WHERE id IN (SELECT user_id FROM memberships WHERE group_role_id = $1::uuid)`,
		roleID); err != nil {
		warn("group fragment grants: version bump failed", "err", err)
	}
}

// fragmentTables lists the lower-cased table resources a fragment DSL
// declares: every block kind that creates a table (table, ticket, file,
// series). Unknown kinds are ignored.
func fragmentTables(dsl string) []string {
	seen := map[string]bool{}
	var out []string
	for _, b := range parser.SplitBlocks([]byte(dsl)) {
		switch strings.ToLower(b.Kind) {
		case "table", "ticket", "file", "series":
		default:
			continue
		}
		name := strings.ToLower(b.Name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// fragmentChannelActions are the two channel actions a schema approval
// grants on every channel the fragment declares: write (publish) and
// subscribe (listen). There is no read or delete on a channel.
var fragmentChannelActions = []string{"write", "subscribe"}

// fragmentChannels lists the channel resources ("channel:<name>", the
// declared pattern included) a fragment DSL declares, sorted.
func fragmentChannels(dsl string) []string {
	seen := map[string]bool{}
	var out []string
	for _, b := range parser.SplitBlocks([]byte(dsl)) {
		if strings.ToLower(b.Kind) != "channel" {
			continue
		}
		name := "channel:" + strings.ToLower(b.Name)
		if b.Name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// fragmentTickets lists the lower-cased ticket kinds a fragment DSL declares
// (its `ticket` blocks) — the resources the ticket actions authorize on.
func fragmentTickets(dsl string) []string {
	seen := map[string]bool{}
	var out []string
	for _, b := range parser.SplitBlocks([]byte(dsl)) {
		if !strings.EqualFold(b.Kind, "ticket") {
			continue
		}
		name := strings.ToLower(b.Name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// parseDeclaredRaw decodes the declared_permissions JSON recorded on the
// plugins row. Garbage reads as empty — revocation then keeps only the
// fragment tables, the safe direction.
func parseDeclaredRaw(raw string) []struct {
	Resource string `json:"resource"`
	Action   string `json:"action"`
} {
	if raw == "" {
		return nil
	}
	var out []struct {
		Resource string `json:"resource"`
		Action   string `json:"action"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

// reservedNameSourcesSQL reads, in one row, what the reserved-name list
// (schemaops.ReservedNames) is built from: every recorded fragment (name,
// text, owner columns), every plugin name, and every group handle. The
// handle is read through to_jsonb so a Groups table that predates the
// handle column reads as no handles instead of failing.
const reservedNameSourcesSQL = `select
	coalesce((select json_agg(json_build_object('name', name, 'dsl', dsl,
		'owner_kind', coalesce(owner_kind, ''), 'owner_id', coalesce(owner_id, '')))
		from schema_fragments), '[]'::json),
	coalesce((select array_agg(name order by name) from plugins), '{}'::text[]),
	coalesce((select array_agg(h order by h)
		from (select to_jsonb(g)->>'handle' as h from groups g) x
		where coalesce(h, '') <> ''), '{}'::text[])`

// loadReservedNameSources reads the sources of the reserved-name list.
func loadReservedNameSources(ctx context.Context, db schemaQueryDB) (frags []schemaops.Fragment, plugins, handles []string, err error) {
	var raw []byte
	if err := db.QueryRow(ctx, reservedNameSourcesSQL).Scan(&raw, &plugins, &handles); err != nil {
		return nil, nil, nil, fmt.Errorf("read reserved names: %w", err)
	}
	var rows []struct {
		Name      string `json:"name"`
		DSL       string `json:"dsl"`
		OwnerKind string `json:"owner_kind"`
		OwnerID   string `json:"owner_id"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, nil, nil, fmt.Errorf("read reserved names: fragments: %w", err)
	}
	for _, r := range rows {
		frags = append(frags, schemaops.Fragment{Name: r.Name, DSL: r.DSL, OwnerKind: r.OwnerKind, OwnerID: r.OwnerID})
	}
	return frags, plugins, handles, nil
}

// pluginNameReserved refuses a new plugin name the reserved-name list
// holds: a core table, another plugin, a group's handle, a fragment. A
// fragment already owned by a plugin of that name is the plugin's own
// and is not a collision.
func pluginNameReserved(name string, frags []schemaops.Fragment, plugins, handles []string) error {
	own := ""
	for _, f := range frags {
		if kind, id := schemaops.FragmentOwner(f); f.Name == name && kind == schemaops.OwnerPlugin && id == name {
			own = name
		}
	}
	reserved := schemaops.ReservedNames(frags, schemaops.CoreTableNames(frags), plugins, handles)
	if err := schemaops.CheckNameNotReserved(name, own, reserved); err != nil {
		return fmt.Errorf("plugin name: %w", err)
	}
	return nil
}
