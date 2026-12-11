// The Tickets.reporter_id → owner_user_id column rename (Plan 101).
//
// The native schema migrator (gen/migration) cannot detect renames: a
// renamed column surfaces as a drop plus an add, which on a populated
// Tickets table would either be refused (the new column is NOT NULL
// without a default) or destroy every row's owner. So the rename happens
// here, as explicit DDL, BEFORE the schema change is applied:
//
//  1. server migrate-ticket-owner  — this command (idempotent, --dry-run
//     supported)
//  2. POST /schema/apply with the new schema.dsl (or `migrate apply`)
//  3. start the new mci / garnish builds
//
// The server also runs this on every boot before self-migrate (warn-and-
// continue), so a plain reboot with the new OMNI_SCHEMA_DIR converges the
// same way. Fresh installs skip it: with no tickets table there is nothing
// to rename and CREATE TABLE already carries owner_user_id.
//
// **invariant:** RenameTicketOwnerColumn is idempotent — re-running after a
// successful rename is a no-op, and a rerun after a partial failure resumes:
// each rename is guarded by an existence probe.
package ticketmigrate

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ownerDB is the minimal surface the rename needs: existence probes,
// idempotent DDL, and one transaction. *pgx.Conn and *pgxpool.Pool both
// satisfy it, so one function serves `server migrate-ticket-owner` (conn)
// and the boot-time fixup (pool). RenameWorkflowStateTurnColumn
// (turncolumn.go) takes the same surface.
type ownerDB interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Begin(ctx context.Context) (pgx.Tx, error)
}

// OwnerColumnReport is what RenameTicketOwnerColumn did (or would do,
// under DryRun).
type OwnerColumnReport struct {
	// RenamedColumn is true when reporter_id became owner_user_id.
	RenamedColumn bool
	// RenamedIndex is true when tickets_reporter_id_idx became
	// tickets_owner_user_id_idx (the name the new DSL wants).
	RenamedIndex bool
	// RenamedConstraint is true when the reporter FK constraint became
	// tickets_owner_user_id_fkey.
	RenamedConstraint bool
	DryRun            bool
}

func (r OwnerColumnReport) String() string {
	verb := "renamed"
	if r.DryRun {
		verb = "would rename"
	}
	switch {
	case r.RenamedColumn:
		return fmt.Sprintf("%s tickets.reporter_id to owner_user_id (index=%v constraint=%v)",
			verb, r.RenamedIndex, r.RenamedConstraint)
	case r.RenamedIndex || r.RenamedConstraint:
		return fmt.Sprintf("column already owner_user_id; %s leftover index/constraint names (index=%v constraint=%v)",
			verb, r.RenamedIndex, r.RenamedConstraint)
	default:
		return "tickets owner column already converged; nothing to do"
	}
}

// planOwnerRename decides whether the column rename must run. It is the
// pure core of RenameTicketOwnerColumn, unit-tested without a database.
func planOwnerRename(hasTable, hasReporter, hasOwner bool) (renameColumn bool, err error) {
	if !hasTable {
		return false, nil // fresh install — CREATE TABLE carries the new name
	}
	switch {
	case hasReporter && !hasOwner:
		return true, nil
	case !hasReporter && hasOwner:
		return false, nil // already renamed; index/constraint may still lag
	case hasReporter && hasOwner:
		return false, fmt.Errorf("tickets has both reporter_id and owner_user_id — reconcile by hand which holds the owner, then drop the other")
	default:
		return false, fmt.Errorf("tickets has neither reporter_id nor owner_user_id — refusing to guess the owner column")
	}
}

// RenameTicketOwnerColumn renames tickets.reporter_id to
// tickets.owner_user_id in place, preserving every row's value, and renames
// the btree index and FK constraint to the names the new DSL declares so the
// subsequent /schema/apply plans no destructive ops for the anchor. See the
// package comment for sequencing; the caller owns db.
func RenameTicketOwnerColumn(ctx context.Context, db ownerDB, opts Options) (OwnerColumnReport, error) {
	rep := OwnerColumnReport{DryRun: opts.DryRun}

	var hasTable bool
	if err := db.QueryRow(ctx,
		`SELECT to_regclass('tickets') IS NOT NULL`).Scan(&hasTable); err != nil {
		return rep, fmt.Errorf("ticket owner rename: probe tickets table: %w", err)
	}
	var hasReporter, hasOwner bool
	if hasTable {
		if err := db.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM information_schema.columns
			  WHERE table_name = 'tickets' AND column_name = 'reporter_id')`).Scan(&hasReporter); err != nil {
			return rep, fmt.Errorf("ticket owner rename: probe reporter_id: %w", err)
		}
		if err := db.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM information_schema.columns
			  WHERE table_name = 'tickets' AND column_name = 'owner_user_id')`).Scan(&hasOwner); err != nil {
			return rep, fmt.Errorf("ticket owner rename: probe owner_user_id: %w", err)
		}
	}

	renameColumn, err := planOwnerRename(hasTable, hasReporter, hasOwner)
	if err != nil {
		return rep, fmt.Errorf("ticket owner rename: %w", err)
	}

	tx, err := db.Begin(ctx)
	if err != nil {
		return rep, fmt.Errorf("ticket owner rename: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	if renameColumn {
		// Postgres rewrites dependent view definitions on RENAME COLUMN,
		// so the flattened kind views keep resolving; the apply right
		// after recreates them from the new DSL anyway.
		if _, err := tx.Exec(ctx,
			`ALTER TABLE tickets RENAME COLUMN reporter_id TO owner_user_id`); err != nil {
			return rep, fmt.Errorf("ticket owner rename: rename column: %w", err)
		}
		rep.RenamedColumn = true
	}

	var hasOldIndex bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM pg_class WHERE relname = 'tickets_reporter_id_idx')`).Scan(&hasOldIndex); err != nil {
		return rep, fmt.Errorf("ticket owner rename: probe index: %w", err)
	}
	if hasOldIndex {
		if _, err := tx.Exec(ctx,
			`ALTER INDEX tickets_reporter_id_idx RENAME TO tickets_owner_user_id_idx`); err != nil {
			return rep, fmt.Errorf("ticket owner rename: rename index: %w", err)
		}
		rep.RenamedIndex = true
	}

	var hasOldConstraint bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM pg_constraint WHERE conname = 'tickets_reporter_id_fkey')`).Scan(&hasOldConstraint); err != nil {
		return rep, fmt.Errorf("ticket owner rename: probe constraint: %w", err)
	}
	if hasOldConstraint {
		if _, err := tx.Exec(ctx,
			`ALTER TABLE tickets RENAME CONSTRAINT tickets_reporter_id_fkey TO tickets_owner_user_id_fkey`); err != nil {
			return rep, fmt.Errorf("ticket owner rename: rename constraint: %w", err)
		}
		rep.RenamedConstraint = true
	}

	if opts.DryRun {
		return rep, tx.Rollback(ctx)
	}
	if err := tx.Commit(ctx); err != nil {
		return rep, fmt.Errorf("ticket owner rename: commit: %w", err)
	}
	return rep, nil
}
