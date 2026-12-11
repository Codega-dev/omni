package main

import (
	"context"
	"flag"
	"fmt"
	"log"

	"github.com/jackc/pgx/v5"

	"example.com/omni/internal/ticketmigrate"
)

// runMigrateTickets handles `server migrate-tickets` — the one-time data
// migration from the fat template-discriminated Tickets table to the
// anchor + typed-extension shape. Sequencing per deployment:
//
//  1. stop mci (the resident ticket writer)
//  2. server migrate-tickets            — this command (idempotent)
//  3. POST /schema/apply with the new schema.dsl, allowDestructive
//     (drops the moved columns, adds the enum checks, creates the
//     read views; the differ converges this command's DDL)
//  4. start the new mci / garnish builds
//
// --dry-run executes the full conversion in its transaction, prints the
// counts, and rolls back.
func runMigrateTickets(args []string) {
	fs := flag.NewFlagSet("migrate-tickets", flag.ExitOnError)
	dryRun := fs.Bool("dry-run", false, "run the conversion, print counts, roll back")
	_ = fs.Parse(args)

	dsn := resolveDatabaseURL()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		log.Fatalf("migrate-tickets: connect: %v", err)
	}
	defer conn.Close(ctx)

	rep, err := ticketmigrate.Run(ctx, conn, ticketmigrate.Options{DryRun: *dryRun})
	if err != nil {
		log.Fatalf("migrate-tickets: %v", err)
	}
	fmt.Println("migrate-tickets:", rep)
}
