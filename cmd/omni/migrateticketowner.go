package main

import (
	"context"
	"flag"
	"log"

	"github.com/jackc/pgx/v5"

	"example.com/omni/internal/ticketmigrate"
)

// runMigrateTicketOwner handles `server migrate-ticket-owner` — the
// data-preserving half of the Plan 101 column rename. The native schema
// migrator cannot detect renames (it would plan a drop plus an add, which
// either refuses or destroys every ticket's owner), so the rename runs here
// as explicit DDL. Sequencing per deployment:
//
//  1. server migrate-ticket-owner     — this command (idempotent)
//  2. POST /schema/apply with the new schema.dsl, or `migrate apply`
//     (plans no column ops for the anchor — only the recreated kind views)
//  3. start the new mci / garnish builds
//
// The server also runs the same function on every boot before self-migrate,
// so a plain reboot with the new OMNI_SCHEMA_DIR converges without this
// command. Fresh installs no-op (CREATE TABLE already carries
// owner_user_id).
//
// --dry-run reports what would be renamed and rolls back.
func runMigrateTicketOwner(args []string) {
	fs := flag.NewFlagSet("migrate-ticket-owner", flag.ExitOnError)
	dryRun := fs.Bool("dry-run", false, "report what would be renamed, roll back")
	_ = fs.Parse(args)

	dsn := resolveDatabaseURL()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		log.Fatalf("migrate-ticket-owner: connect: %v", err)
	}
	defer conn.Close(ctx)

	rep, err := ticketmigrate.RenameTicketOwnerColumn(ctx, conn, ticketmigrate.Options{DryRun: *dryRun})
	if err != nil {
		log.Fatalf("migrate-ticket-owner: %v", err)
	}
	if rep.DryRun {
		log.Printf("migrate-ticket-owner (dry run, rolled back): %s", rep)
		return
	}
	log.Printf("migrate-ticket-owner: %s", rep)
}
