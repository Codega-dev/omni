package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
)

// runAPIKey handles `server apikey` — it issues an API key for an existing
// user and stores its hash in the apikeys table. With --key it stores a
// caller-supplied token, so a dev environment can seed a known key; with
// no --key it generates a fresh random key and prints it once. Re-running
// with the same key changes nothing, so it is safe in a container's
// startup script.
func runAPIKey(args []string) {
	fs := flag.NewFlagSet("apikey", flag.ExitOnError)
	email := fs.String("email", "", "email of the user the key belongs to")
	key := fs.String("key", "", "the raw API key to store; generated when empty")
	name := fs.String("name", "garnish-dev", "human-readable label for the key")
	_ = fs.Parse(args)

	if *email == "" {
		log.Fatal("apikey: --email is required")
	}

	dsn := resolveDatabaseURL()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("apikey: database pool: %v", err)
	}
	defer pool.Close()

	raw := *key
	generated := false
	if raw == "" {
		raw, _, err = auth.GenerateAPIKey()
		if err != nil {
			log.Fatalf("apikey: %v", err)
		}
		generated = true
	}

	if err := ensureAPIKey(ctx, pool, *email, raw, *name); err != nil {
		log.Fatalf("apikey: %v", err)
	}

	if generated {
		fmt.Printf("apikey: issued key for %s — store it now, it is not recoverable:\n%s\n", *email, raw)
	} else {
		fmt.Printf("apikey: key stored for %s\n", *email)
	}
}

// runEnrollToken handles `server enroll-token` — it mints a one-time
// enrolment token for a plugin name and prints it once. The remote
// plugin redeems it over HTTPS (POST /plugin/enroll) for a
// server-issued key, so humans stop copying never-expiring keys into
// remote environments. Shares the pool setup with runAPIKey.
func runEnrollToken(args []string) {
	fs := flag.NewFlagSet("enroll-token", flag.ExitOnError)
	name := fs.String("name", "", "plugin name to enroll (e.g. git)")
	_ = fs.Parse(args)

	if *name == "" {
		log.Fatal("enroll-token: --name is required")
	}

	dsn := resolveDatabaseURL()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("enroll-token: database pool: %v", err)
	}
	defer pool.Close()

	store := newPluginStore(pool, slog.Default())
	token, err := store.IssueEnrollToken(ctx, *name)
	if err != nil {
		log.Fatalf("enroll-token: %v", err)
	}
	fmt.Printf("enroll-token: one-time token for %s — valid 24h, single use, show it once:\n%s\n", *name, token)
}

// ensureAPIKey stores a hashed API key for the user with the given email,
// idempotently — a key whose hash already exists is left as is. Shared by the
// `apikey` subcommand and self-provisioning on boot.
func ensureAPIKey(ctx context.Context, pool *pgxpool.Pool, email, raw, name string) error {
	var userID string
	if err := pool.QueryRow(ctx,
		"SELECT id::text FROM users WHERE email = $1", email).Scan(&userID); err != nil {
		return fmt.Errorf("no user with email %s: %w", email, err)
	}
	_, err := pool.Exec(ctx,
		`INSERT INTO apikeys (user_id, key_hash, name)
		 SELECT $1::uuid, $2, $3
		 WHERE NOT EXISTS (SELECT 1 FROM apikeys WHERE key_hash = $2)`,
		userID, auth.HashAPIKey(raw), name)
	if err == nil {
		auditAdmin(ctx, pool, nil, adminAuditEvent{Action: "apikey.issue", ResourceType: "apikeys", Message: name, Source: "admin", ActorID: userID})
	}
	return err
}
