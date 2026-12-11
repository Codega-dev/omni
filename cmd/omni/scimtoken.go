package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"regexp"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
)

// scimConnectionName restricts connection names so the derived
// service-account email (scim:<name>@localhost) round-trips
// unambiguously through the SCIM route's email parse, and so the
// membership origin (connection:<name>) never collides with another
// connection's prefix.
var scimConnectionName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// scimServiceEmail returns the service-account email for a connection.
func scimServiceEmail(connection string) string {
	return "scim:" + connection + "@localhost"
}

// runSCIMToken handles `omni scim-token --connection <name> [--rotate]` —
// it mints the bearer the IdP presents on /scim/v2. The token belongs to a
// dedicated service account (scim:<name>@localhost, kind plugin) enrolled in
// the system group under a grant-less role, so the SCIM principal can reach
// the SCIM route and nothing else. Only the key hash is stored; the raw key
// is printed once. --rotate deletes the connection's existing keys first.
func runSCIMToken(args []string) {
	fs := flag.NewFlagSet("scim-token", flag.ExitOnError)
	connection := fs.String("connection", "", "SCIM connection name (the IdP this token identifies)")
	rotate := fs.Bool("rotate", false, "delete this connection's existing API keys before minting")
	_ = fs.Parse(args)

	if !scimConnectionName.MatchString(*connection) {
		log.Fatal("scim-token: --connection is required (letters, digits, - and _, starting alphanumeric)")
	}

	dsn := resolveDatabaseURL()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("scim-token: database pool: %v", err)
	}
	defer pool.Close()

	raw, err := ensureSCIMConnection(ctx, pool, *connection, *rotate)
	if err != nil {
		log.Fatalf("scim-token: %v", err)
	}

	fmt.Printf("scim-token: issued key for connection %q — store it now, it is not recoverable:\n%s\n", *connection, raw)
}

// ensureSCIMConnection provisions the service account, its grant-less role,
// its membership, and one fresh API key for connection, returning the raw
// key. Idempotent except for the key itself: re-running mints another key
// (use --rotate to replace instead of accumulate).
func ensureSCIMConnection(ctx context.Context, db adminAuditDB, connection string, rotate bool) (string, error) {
	email := scimServiceEmail(connection)
	roleName := "scim:" + connection

	var userID string
	if _, err := db.Exec(ctx,
		`INSERT INTO users (email, kind) VALUES ($1, 'plugin') ON CONFLICT (email) DO NOTHING`,
		email); err != nil {
		return "", fmt.Errorf("ensure service account: %w", err)
	}
	var kind string
	if err := db.QueryRow(ctx,
		`SELECT id::text, kind FROM users WHERE email = $1`, email).Scan(&userID, &kind); err != nil {
		return "", fmt.Errorf("ensure service account: %w", err)
	}
	if kind != "plugin" {
		return "", fmt.Errorf("users row %q exists with kind %q; refusing to hijack it for SCIM", email, kind)
	}

	var systemGroupID string
	if err := db.QueryRow(ctx,
		`SELECT id::text FROM groups WHERE name = 'system' AND kind = 'system'`).Scan(&systemGroupID); err != nil {
		return "", fmt.Errorf("system group not found (run bootstrap first): %w", err)
	}

	var roleID string
	if err := db.QueryRow(ctx,
		`SELECT id::text FROM grouproles WHERE group_id = $1::uuid AND name = $2`,
		systemGroupID, roleName).Scan(&roleID); err != nil {
		if _, ierr := db.Exec(ctx,
			`INSERT INTO grouproles (group_id, name) VALUES ($1::uuid, $2)`,
			systemGroupID, roleName); ierr != nil {
			return "", fmt.Errorf("ensure role: %w", ierr)
		}
		if err := db.QueryRow(ctx,
			`SELECT id::text FROM grouproles WHERE group_id = $1::uuid AND name = $2`,
			systemGroupID, roleName).Scan(&roleID); err != nil {
			return "", fmt.Errorf("ensure role: %w", err)
		}
	}
	// The SCIM role authenticates the route and nothing else: it must
	// carry no grants, so any stray RolePermissions rows are removed.
	if _, err := db.Exec(ctx,
		`DELETE FROM rolepermissions WHERE group_role_id = $1::uuid`, roleID); err != nil {
		return "", fmt.Errorf("strip role grants: %w", err)
	}

	if _, err := db.Exec(ctx,
		`INSERT INTO memberships (user_id, group_id, group_role_id)
		 SELECT $1::uuid, $2::uuid, $3::uuid
		 WHERE NOT EXISTS (SELECT 1 FROM memberships
		                    WHERE user_id = $1::uuid AND group_id = $2::uuid AND group_role_id = $3::uuid)`,
		userID, systemGroupID, roleID); err != nil {
		return "", fmt.Errorf("ensure membership: %w", err)
	}

	if rotate {
		if _, err := db.Exec(ctx, `DELETE FROM apikeys WHERE user_id = $1::uuid`, userID); err != nil {
			return "", fmt.Errorf("rotate: %w", err)
		}
	}

	raw, _, err := auth.GenerateAPIKey()
	if err != nil {
		return "", fmt.Errorf("mint key: %w", err)
	}
	if _, err := db.Exec(ctx,
		`INSERT INTO apikeys (user_id, key_hash, name) VALUES ($1::uuid, $2, $3)`,
		userID, auth.HashAPIKey(raw), roleName); err != nil {
		return "", fmt.Errorf("store key: %w", err)
	}
	auditAdmin(ctx, db, nil, adminAuditEvent{Action: "scim-token.issue", ResourceType: "apikeys", Message: roleName, Source: "admin", ActorID: userID})
	return raw, nil
}
