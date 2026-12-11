// The WorkflowStates.owner → turn column rename (Plan 102).
//
// owner (human/computer: whose turn it is while a ticket rests in a state)
// is now turn, leaving the word owner to mean only a person
// (Tickets.owner_user_id). The native schema migrator (gen/migration)
// cannot detect renames on its own: a renamed column surfaces as a drop
// plus an add, which would wipe every state's human/computer value. The
// DSL's `rename … { column … }` directive cannot carry this one either:
// fragments own blocks by kind+name, and the mci fragment already declares
// `rename WorkflowStates` for its row history, so a second declaration in
// core-tickets.dsl would collide on the next mci announce. So the rename
// happens here, as explicit DDL, BEFORE the schema change is applied —
// the same shape as the Plan 101 Tickets owner rename (ownercolumn.go).
//
// The server runs this on every boot before self-migrate (warn-and-
// continue), so a plain reboot with the new OMNI_SCHEMA_DIR converges.
// Fresh installs skip it: with no workflowstates table there is nothing
// to rename and CREATE TABLE already carries turn.
//
// **invariant:** RenameWorkflowStateTurnColumn is idempotent — re-running
// after a successful rename is a no-op, and a rerun after a partial failure
// resumes: each rename is guarded by an existence probe.
package ticketmigrate

import (
	"context"
	"fmt"
)

// TurnColumnReport is what RenameWorkflowStateTurnColumn did (or would do,
// under DryRun).
type TurnColumnReport struct {
	// RenamedColumn is true when owner became turn.
	RenamedColumn bool
	// RenamedIndex is true when workflowstates_owner_idx became
	// workflowstates_turn_idx (the name the new DSL wants for the filter
	// column's btree index).
	RenamedIndex bool
	// RenamedConstraint is true when the enum CHECK
	// workflowstates_owner_enum became workflowstates_turn_enum.
	RenamedConstraint bool
	DryRun            bool
}

func (r TurnColumnReport) String() string {
	verb := "renamed"
	if r.DryRun {
		verb = "would rename"
	}
	switch {
	case r.RenamedColumn:
		return fmt.Sprintf("%s workflowstates.owner to turn (index=%v constraint=%v)",
			verb, r.RenamedIndex, r.RenamedConstraint)
	case r.RenamedIndex || r.RenamedConstraint:
		return fmt.Sprintf("column already turn; %s leftover index/constraint names (index=%v constraint=%v)",
			verb, r.RenamedIndex, r.RenamedConstraint)
	default:
		return "workflow state turn column already converged; nothing to do"
	}
}

// planTurnRename decides whether the column rename must run. It is the
// pure core of RenameWorkflowStateTurnColumn, unit-tested without a
// database.
func planTurnRename(hasTable, hasOwner, hasTurn bool) (renameColumn bool, err error) {
	if !hasTable {
		return false, nil // fresh install — CREATE TABLE carries the new name
	}
	switch {
	case hasOwner && !hasTurn:
		return true, nil
	case !hasOwner && hasTurn:
		return false, nil // already renamed; index/constraint may still lag
	case hasOwner && hasTurn:
		return false, fmt.Errorf("workflowstates has both owner and turn — reconcile by hand which holds the turn, then drop the other")
	default:
		return false, fmt.Errorf("workflowstates has neither owner nor turn — refusing to guess the turn column")
	}
}

// RenameWorkflowStateTurnColumn renames workflowstates.owner to
// workflowstates.turn in place, preserving every state's human/computer
// value, and renames the btree index and enum CHECK constraint to the names
// the new DSL declares (gen/migration names them <table>_<column>_idx and
// <table>_<column>_enum) so the subsequent self-migrate plans no destructive
// ops for the table. See the file comment for sequencing; the caller owns
// db.
func RenameWorkflowStateTurnColumn(ctx context.Context, db ownerDB, opts Options) (TurnColumnReport, error) {
	rep := TurnColumnReport{DryRun: opts.DryRun}

	var hasTable bool
	if err := db.QueryRow(ctx,
		`SELECT to_regclass('workflowstates') IS NOT NULL`).Scan(&hasTable); err != nil {
		return rep, fmt.Errorf("workflow state turn rename: probe workflowstates table: %w", err)
	}
	var hasOwner, hasTurn bool
	if hasTable {
		if err := db.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM information_schema.columns
			  WHERE table_name = 'workflowstates' AND column_name = 'owner')`).Scan(&hasOwner); err != nil {
			return rep, fmt.Errorf("workflow state turn rename: probe owner: %w", err)
		}
		if err := db.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM information_schema.columns
			  WHERE table_name = 'workflowstates' AND column_name = 'turn')`).Scan(&hasTurn); err != nil {
			return rep, fmt.Errorf("workflow state turn rename: probe turn: %w", err)
		}
	}

	renameColumn, err := planTurnRename(hasTable, hasOwner, hasTurn)
	if err != nil {
		return rep, fmt.Errorf("workflow state turn rename: %w", err)
	}
	if !hasTable {
		return rep, nil
	}

	tx, err := db.Begin(ctx)
	if err != nil {
		return rep, fmt.Errorf("workflow state turn rename: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	if renameColumn {
		// Postgres rewrites the enum CHECK's expression (and any dependent
		// view) on RENAME COLUMN, so the constraint keeps guarding the
		// renamed column; only its name still says owner.
		if _, err := tx.Exec(ctx,
			`ALTER TABLE workflowstates RENAME COLUMN owner TO turn`); err != nil {
			return rep, fmt.Errorf("workflow state turn rename: rename column: %w", err)
		}
		rep.RenamedColumn = true
	}

	var hasOldIndex bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM pg_class WHERE relname = 'workflowstates_owner_idx')`).Scan(&hasOldIndex); err != nil {
		return rep, fmt.Errorf("workflow state turn rename: probe index: %w", err)
	}
	if hasOldIndex {
		if _, err := tx.Exec(ctx,
			`ALTER INDEX workflowstates_owner_idx RENAME TO workflowstates_turn_idx`); err != nil {
			return rep, fmt.Errorf("workflow state turn rename: rename index: %w", err)
		}
		rep.RenamedIndex = true
	}

	var hasOldConstraint bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM pg_constraint
		  WHERE conrelid = 'workflowstates'::regclass AND conname = 'workflowstates_owner_enum')`).Scan(&hasOldConstraint); err != nil {
		return rep, fmt.Errorf("workflow state turn rename: probe constraint: %w", err)
	}
	if hasOldConstraint {
		if _, err := tx.Exec(ctx,
			`ALTER TABLE workflowstates RENAME CONSTRAINT workflowstates_owner_enum TO workflowstates_turn_enum`); err != nil {
			return rep, fmt.Errorf("workflow state turn rename: rename constraint: %w", err)
		}
		rep.RenamedConstraint = true
	}

	if opts.DryRun {
		return rep, tx.Rollback(ctx)
	}
	if err := tx.Commit(ctx); err != nil {
		return rep, fmt.Errorf("workflow state turn rename: commit: %w", err)
	}
	return rep, nil
}
