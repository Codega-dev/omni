package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/permissions"
)

// countInvalidRolePermissionConditions counts RolePermissions rows whose
// condition does not validate under the write-time rules and logs one
// line with the count when it is not zero. Rows are left unchanged.
func countInvalidRolePermissionConditions(ctx context.Context, pool *pgxpool.Pool, s ir.Schema, log *slog.Logger) {
	rows, err := pool.Query(ctx, `SELECT resource, action, conditions FROM rolepermissions WHERE conditions IS NOT NULL AND conditions::text NOT IN ('', 'null')`)
	if err != nil {
		if log != nil {
			log.Warn("count invalid role permission conditions", "err", err)
		}
		return
	}
	defer rows.Close()
	expanded, _, _ := engine.ExpandTicketKinds(s)
	count := 0
	for rows.Next() {
		var resource, action string
		var cond []byte
		if err := rows.Scan(&resource, &action, &cond); err != nil {
			continue
		}
		cols, ok := engine.ResourceColumns(expanded, strings.ToLower(resource))
		if !ok {
			count++
			continue
		}
		if err := permissions.ValidateCondition(json.RawMessage(cond), action, cols); err != nil {
			count++
		}
	}
	if count > 0 && log != nil {
		log.Warn("rolepermissions rows with invalid conditions", "count", count)
	}
}
