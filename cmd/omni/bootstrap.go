package main

import (
	"context"
	"fmt"
	"log"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/generated/bootstrap"
)

// runBootstrap handles `server bootstrap` — it seeds a fresh database with
// the root group, the plugin and system_admin roles, and system_admin's
// permissions. It is idempotent: re-running changes nothing.
func runBootstrap(_ []string) {
	dsn := resolveDatabaseURL()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("bootstrap: database pool: %v", err)
	}
	defer pool.Close()

	if err := bootstrap.Run(ctx, pool); err != nil {
		log.Fatalf("bootstrap: %v", err)
	}
	fmt.Println("bootstrap: database seeded")
}
