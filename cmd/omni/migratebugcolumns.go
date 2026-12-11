package main

import (
	"context"
	"flag"
	"log"

	"github.com/jackc/pgx/v5"

	"example.com/omni/internal/ticketmigrate"
)

// runMigrateBugColumns handles `server migrate-bug-columns` — the one-time
// backfill that lifts component / repo / file location out of a bug's `data`
// side-channel into the typed columns that now hold them. Sequencing per
// deployment:
//
//  1. POST /schema/apply with the new schema.dsl (adds the three nullable
//     columns; no data is touched and nothing is dropped)
//  2. server migrate-bug-columns        — this command (idempotent)
//  3. start the new mci / garnish builds
//
// Order matters only in that the columns must exist first; the command says so
// rather than failing obscurely. Old builds keep working throughout, because
// the readers prefer the column and fall back to `data`, which this leaves in
// place.
//
// --dry-run performs the updates in its transaction, prints the counts, and
// rolls back.
func runMigrateBugColumns(args []string) {
	fs := flag.NewFlagSet("migrate-bug-columns", flag.ExitOnError)
	dryRun := fs.Bool("dry-run", false, "run the backfill, print counts, roll back")
	_ = fs.Parse(args)

	dsn := resolveDatabaseURL()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		log.Fatalf("migrate-bug-columns: connect: %v", err)
	}
	defer conn.Close(ctx)

	rep, err := ticketmigrate.BackfillBugColumns(ctx, conn, ticketmigrate.Options{DryRun: *dryRun})
	if err != nil {
		log.Fatalf("migrate-bug-columns: %v", err)
	}
	if rep.DryRun {
		log.Printf("migrate-bug-columns (dry run, rolled back): %s", rep)
		return
	}
	log.Printf("migrate-bug-columns: %s", rep)
}
