package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
)

// roleFlags is a repeatable string flag: each --role adds one name.
type roleFlags []string

func (r *roleFlags) String() string { return strings.Join(*r, ",") }

func (r *roleFlags) Set(v string) error {
	if strings.TrimSpace(v) == "" {
		return errors.New("empty role name")
	}
	*r = append(*r, v)
	return nil
}

// serviceKeyName is the apikeys.name a service account's key carries.
func serviceKeyName(email string) string { return "service:" + email }

// runServiceAccount handles `omni service-account --email <email> --group
// <path> --role <name> [--role <name> …] [--rotate]` — it ensures a
// kind = service account (API key only, no sign-in), joins it to roles that
// already exist in one group, and mints its key. Only the key hash is stored;
// the raw key is printed once. --rotate deletes the account's existing keys
// first.
//
// **invariant:** the command never creates a role or grants a permission:
// what the account may do is exactly the roles the operator names.
func runServiceAccount(args []string) {
	fs := flag.NewFlagSet("service-account", flag.ExitOnError)
	email := fs.String("email", "", "the service account's email (its identity; e.g. mci-executor@localhost)")
	group := fs.String("group", "", "the group (groups.path) whose roles the account joins")
	var roles roleFlags
	fs.Var(&roles, "role", "a role in --group the account joins (repeatable; at least one)")
	rotate := fs.Bool("rotate", false, "delete the account's existing API keys before minting")
	_ = fs.Parse(args)

	if *email == "" {
		log.Fatal("service-account: --email is required")
	}
	if *group == "" {
		log.Fatal("service-account: --group is required (a groups.path value)")
	}
	if len(roles) == 0 {
		log.Fatal("service-account: at least one --role is required")
	}

	dsn := resolveDatabaseURL()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("service-account: database pool: %v", err)
	}
	defer pool.Close()

	raw, err := ensureServiceAccount(ctx, pool, *email, *group, roles, *rotate)
	if err != nil {
		log.Fatalf("service-account: %v", err)
	}

	fmt.Printf("service-account: issued key for %s — store it now, it is not recoverable:\n%s\n", *email, raw)
}

// ensureServiceAccount provisions the service account email, one membership
// per named role in the group at groupPath, and one fresh API key, returning
// the raw key. Idempotent except for the key itself: re-running mints another
// key (rotate replaces instead of accumulating).
//
// **invariant:** a missing group or role is refused before any membership or
// key is written, and an existing users row of another kind is never taken
// over.
func ensureServiceAccount(ctx context.Context, db adminAuditDB, email, groupPath string, roles []string, rotate bool) (string, error) {
	if _, err := db.Exec(ctx,
		`INSERT INTO users (email, kind) VALUES ($1, 'service') ON CONFLICT (email) DO NOTHING`,
		email); err != nil {
		return "", fmt.Errorf("ensure service account: %w", err)
	}
	var userID, kind string
	if err := db.QueryRow(ctx,
		`SELECT id::text, kind FROM users WHERE email = $1`, email).Scan(&userID, &kind); err != nil {
		return "", fmt.Errorf("ensure service account: %w", err)
	}
	if kind != "service" {
		return "", fmt.Errorf("users row %q exists with kind %q; refusing to hijack it", email, kind)
	}

	var groupID string
	if err := db.QueryRow(ctx,
		`SELECT id::text FROM groups WHERE path = $1::ltree`, groupPath).Scan(&groupID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("group %q not found (pass a groups.path value)", groupPath)
		}
		return "", fmt.Errorf("resolve group %q: %w", groupPath, err)
	}

	// Resolve every role before writing anything, so a typo leaves no
	// partial enrolment behind.
	roleIDs := make([]string, 0, len(roles))
	for _, name := range roles {
		var roleID string
		if err := db.QueryRow(ctx,
			`SELECT id::text FROM grouproles WHERE group_id = $1::uuid AND name = $2`,
			groupID, name).Scan(&roleID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return "", fmt.Errorf("role %q not found in group %q; this command never creates roles — a plugin's role templates are instantiated by POST /plugins/enable with that group", name, groupPath)
			}
			return "", fmt.Errorf("resolve role %q: %w", name, err)
		}
		roleIDs = append(roleIDs, roleID)
	}

	for _, roleID := range roleIDs {
		if _, err := db.Exec(ctx,
			`INSERT INTO memberships (user_id, group_id, group_role_id)
			 SELECT $1::uuid, $2::uuid, $3::uuid
			 WHERE NOT EXISTS (SELECT 1 FROM memberships
			                    WHERE user_id = $1::uuid AND group_id = $2::uuid AND group_role_id = $3::uuid)`,
			userID, groupID, roleID); err != nil {
			return "", fmt.Errorf("ensure membership: %w", err)
		}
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
	keyName := serviceKeyName(email)
	if _, err := db.Exec(ctx,
		`INSERT INTO apikeys (user_id, key_hash, name) VALUES ($1::uuid, $2, $3)`,
		userID, auth.HashAPIKey(raw), keyName); err != nil {
		return "", fmt.Errorf("store key: %w", err)
	}
	auditAdmin(ctx, db, nil, adminAuditEvent{Action: "service-account.issue", ResourceType: "apikeys", ResourceID: userID, Message: keyName, Source: "admin", ActorID: userID})
	return raw, nil
}
