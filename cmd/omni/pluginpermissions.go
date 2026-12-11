package main

import (
	"context"
	"encoding/json"
	"strings"

	"example.com/omni/internal/pluginproto"
)

// grantDeclared writes the missing RolePermissions rows on plugin:<name>
// for the manifest recorded as declared_permissions, bumps the plugin
// user's permission_version, and flips a needs-permissions status back to
// the plugin's working state. Idempotent: re-approving grants nothing new
// and leaves the status alone.
//
// Plan 63 rerouted approval through an AccessRequests ticket: the
// transition calls this from approvePluginRequest, and the operator
// endpoint is gone. This function stays.
func (s *pluginStore) grantDeclared(ctx context.Context, pluginID string) (name string, granted int, found bool, err error) {
	var declaredRaw string
	var identity, status string
	if err := s.pool.QueryRow(ctx,
		`SELECT name, COALESCE(identity, ''), COALESCE(declared_permissions::text, ''), COALESCE(status, '') FROM plugins WHERE id = $1::uuid`,
		pluginID).Scan(&name, &identity, &declaredRaw, &status); err != nil {
		return "", 0, false, nil
	}
	var declared []pluginproto.Grant
	if declaredRaw != "" {
		if jerr := json.Unmarshal([]byte(declaredRaw), &declared); jerr != nil {
			s.log.Warn("plugin permissions: declared manifest corrupt", "plugin", name, "err", jerr)
			return name, 0, true, nil
		}
	}
	if len(declared) == 0 {
		return name, 0, true, nil
	}
	var sysGroup string
	if err := s.pool.QueryRow(ctx,
		`SELECT id::text FROM groups WHERE path = 'system'`).Scan(&sysGroup); err != nil {
		s.log.Warn("plugin permissions: system group lookup failed", "plugin", name, "err", err)
		return name, 0, true, err
	}
	role := pluginRoleName(name)
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO grouproles (group_id, name) SELECT $1::uuid, $2 WHERE NOT EXISTS (SELECT 1 FROM grouproles WHERE group_id = $1::uuid AND name = $2)`,
		sysGroup, role); err != nil {
		return name, 0, true, err
	}
	var roleID string
	if err := s.pool.QueryRow(ctx,
		`SELECT id::text FROM grouproles WHERE group_id = $1::uuid AND name = $2`,
		sysGroup, role).Scan(&roleID); err != nil {
		return name, 0, true, err
	}
	for _, g := range declared {
		res, act := strings.ToLower(g.Resource), strings.ToLower(g.Action)
		if res == "" || act == "" {
			continue
		}
		if _, err := s.pool.Exec(ctx,
			`INSERT INTO rolepermissions (group_role_id, resource, action, effect) SELECT $1::uuid, $2, $3, 'allow' WHERE NOT EXISTS (SELECT 1 FROM rolepermissions WHERE group_role_id = $1::uuid AND resource = $2 AND action = $3)`,
			roleID, res, act); err != nil {
			return name, granted, true, err
		}
		granted++
	}
	if identity != "" {
		_, _ = s.pool.Exec(ctx,
			`UPDATE users SET permission_version = permission_version + 1 WHERE id = $1::uuid`, identity)
	}
	if s.invalidate != nil {
		s.invalidate()
	}
	// The manifest now matches: a needs-permissions row returns to working
	// state. A schema finding still wins when the fragment is unapplied.
	if status == "needs-permissions" {
		next := "ready"
		var proposed string
		if err := s.pool.QueryRow(ctx,
			`SELECT COALESCE(proposed_schema, '') FROM plugins WHERE id = $1::uuid`,
			pluginID).Scan(&proposed); err == nil && proposed != "" && !s.fragmentMatches(ctx, name, proposed) {
			next = "needs-schema"
		}
		var id string
		if err := s.pool.QueryRow(ctx,
			`UPDATE plugins SET status = $2 WHERE id = $1::uuid RETURNING id`,
			pluginID, next).Scan(&id); err == nil {
			s.publish(ctx, "updated", id)
		}
	}
	return name, granted, true, nil
}
