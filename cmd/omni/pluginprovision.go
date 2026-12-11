package main

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Plugin identities are not provisioned from a server-side list. A plugin
// running on the server's host calls the loopback-only /plugin/bootstrap
// endpoint at startup and is issued an ephemeral key; apiKeyLookup resolves
// that key and lazily creates the backing service-account users row (see
// ensureBootstrapPluginUser in middleware.go). Nothing about a plugin is
// therefore compiled into the server, which is what lets a plugin RPM be
// installed without a server change.
//
// The helper below is what the bootstrap path and the `omni apikey` /
// `omni dev` commands build on.

// ensurePluginUser creates a users row with kind='plugin' for email if one does
// not already exist. The password column is left NULL — plugins authenticate
// exclusively via API key.
func ensurePluginUser(ctx context.Context, pool *pgxpool.Pool, email string) error {
	tag, err := pool.Exec(ctx,
		`INSERT INTO users (email, kind)
		 VALUES ($1, 'plugin')
		 ON CONFLICT (email) DO NOTHING`,
		email)
	if err == nil && tag.RowsAffected() == 1 {
		auditAdmin(ctx, pool, nil, adminAuditEvent{Action: "bootstrap.user", ResourceType: "users", Message: "plugin service account: " + email, Source: "admin"})
	}
	return err
}
