// The WorkflowStates.kind retirement backfill.
//
// kind (initial/human/plugin/terminal) was the legacy lifecycle tag beside
// state_type and turn. New converge code writes state_type/turn (and the
// bound handler) directly and no longer writes kind; the column is dropped
// from the schema after this backfill runs. Rows that predate
// state_type/turn carry NULLs there — this migration derives both from the
// kind the vocabulary derived in the first place, so dropping the column
// loses no information the engine still needs.
//
// The mapping mirrors the vocabulary's deriveKind in reverse:
//
//	initial  -> todo / human        (the entry state; entry-ness itself is
//	                                 declared per owner, not stored here)
//	human    -> todo / human
//	plugin   -> in_progress / computer
//	terminal -> done / human
//
// It is best-effort by construction: kind alone cannot recover every row
// (a human-kind state may truly be in_progress, a terminal truly be
// computer-closed). Rows the mapping gets wrong are healed by the next
// vocabulary converge, which patches state_type/turn by name — the same
// converge-heals-drift contract deriveKind documents. Only NULL columns
// are ever written, so the backfill never clobbers a converged value.
//
// Sequencing: run while the kind column still exists; the /schema/apply
// that drops it comes after. Against a database past the drop (no kind
// column on workflowstates) this is a no-op success. Everything runs in
// one transaction; DryRun rolls back at the end.
package ticketmigrate

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// BackfillReport is what BackfillKind did (or would do, under DryRun).
type BackfillReport struct {
	// Backfilled counts rows that gained a state_type, a turn, or both.
	Backfilled int64
	DryRun     bool
}

func (r BackfillReport) String() string {
	verb := "backfilled"
	if r.DryRun {
		verb = "would backfill"
	}
	return fmt.Sprintf("%s state_type/turn on %d workflow states", verb, r.Backfilled)
}

// kindBackfillValues maps one legacy kind to its (state_type, turn). ok
// is false for empty or unknown kinds — the caller leaves those columns
// alone rather than invent a value.
func kindBackfillValues(kind string) (stateType, turn string, ok bool) {
	switch kind {
	case "initial":
		return "todo", "human", true
	case "human":
		return "todo", "human", true
	case "plugin":
		return "in_progress", "computer", true
	case "terminal":
		return "done", "human", true
	default:
		return "", "", false
	}
}

// backfillDDL is the idempotent pre-step: the columns exist on every live
// database already (the schema has carried them since before kind was
// retired); the IF NOT EXISTS guards ancient ones the self-migrate never
// saw. Types stay text here — the /schema/apply after this backfill is
// the authority that converges them to the enums.
var backfillDDL = []string{
	`ALTER TABLE workflowstates ADD COLUMN IF NOT EXISTS state_type text`,
	`ALTER TABLE workflowstates ADD COLUMN IF NOT EXISTS turn text`,
}

// backfillUpdate fills only NULL columns from kind, leaving converged
// values and unmappable kinds alone. Rows already complete match no
// predicate, so re-runs are safe.
const backfillUpdate = `UPDATE workflowstates
	SET state_type = COALESCE(state_type, CASE kind
			WHEN 'initial' THEN 'todo'
			WHEN 'human' THEN 'todo'
			WHEN 'plugin' THEN 'in_progress'
			WHEN 'terminal' THEN 'done'
		END),
		turn = COALESCE(turn, CASE kind
			WHEN 'initial' THEN 'human'
			WHEN 'human' THEN 'human'
			WHEN 'plugin' THEN 'computer'
			WHEN 'terminal' THEN 'human'
		END)
	WHERE state_type IS NULL OR turn IS NULL`

// BackfillKind derives state_type/turn from kind for legacy workflow
// states. See the package comment for sequencing; the caller owns conn.
func BackfillKind(ctx context.Context, conn *pgx.Conn, opts Options) (BackfillReport, error) {
	rep := BackfillReport{DryRun: opts.DryRun}

	var hasKind bool
	if err := conn.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM information_schema.columns
		  WHERE table_name = 'workflowstates' AND column_name = 'kind')`).Scan(&hasKind); err != nil {
		return rep, fmt.Errorf("ticketmigrate: backfill precondition: %w", err)
	}
	if !hasKind {
		// Past the column drop: nothing to derive from, nothing to do.
		return rep, nil
	}

	tx, err := conn.Begin(ctx)
	if err != nil {
		return rep, fmt.Errorf("ticketmigrate: backfill begin: %w", err)
	}
	defer tx.Rollback(ctx)

	for _, stmt := range backfillDDL {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return rep, fmt.Errorf("ticketmigrate: backfill ddl: %w", err)
		}
	}
	tag, err := tx.Exec(ctx, backfillUpdate)
	if err != nil {
		return rep, fmt.Errorf("ticketmigrate: backfill update: %w", err)
	}
	rep.Backfilled = tag.RowsAffected()

	if opts.DryRun {
		return rep, tx.Rollback(ctx)
	}
	if err := tx.Commit(ctx); err != nil {
		return rep, fmt.Errorf("ticketmigrate: backfill commit: %w", err)
	}
	return rep, nil
}
