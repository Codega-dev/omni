package migration

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"example.com/omni/gen/ir"
	"github.com/jackc/pgx/v5"
)

// PlanOptions controls Plan and Migrate behaviour.
type PlanOptions struct {
	// AllowDestructive lets ops with Op.Destructive() == true into
	// the returned plan. Default false — Plan returns a
	// DestructiveError on the first destructive op, leaving the
	// caller to opt in explicitly via cmd-line flag or config.
	//
	// Destructive ops include: DropTable, DropColumn,
	// AlterColumnType, AlterColumnNullable (when adding NOT NULL),
	// DropIndex, DropForeignKey, DropCheck, DropPrimaryKey, plus
	// AddColumn that produces a NOT NULL column without a default.
	AllowDestructive bool
}

// DestructiveError is returned by Plan when the diff contains an op
// classified as destructive and AllowDestructive is false. The error
// carries the first offending op so callers can render a useful
// message ("refusing to drop column X").
type DestructiveError struct {
	Op Op
	// All carries every destructive op the plan would have emitted,
	// in order. Useful for dry-run output ("here's what would happen
	// if you passed --allow-destructive").
	All []Op
}

func (e *DestructiveError) Error() string {
	return fmt.Sprintf(
		"refusing destructive op: %s (re-run with --allow-destructive to permit; %d destructive op(s) total)",
		e.Op.Description(), len(e.All),
	)
}

// IsDestructiveError reports whether err is (or wraps) a
// DestructiveError.
func IsDestructiveError(err error) bool {
	var de *DestructiveError
	return errors.As(err, &de)
}

// rowCounter is the read-only slice of a connection that
// filterSettledRenames uses: one SELECT count(*) per standing rename,
// in DSL order. The counts observe the live schema on the same conn
// (or tx) Plan already holds — before the plan's DDL runs — so a count
// never sees a table the plan is about to create or alter.
type rowCounter interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// countRenameRows runs rr.CountSQL() and reports the live row count
// together with whether the count succeeded. Any error keeps the
// rename uncounted — (0, false) — and never fails the plan: counting
// is a display concern, not a correctness one, and a broken count
// query must degrade to "rename shown without a row suffix", not to a
// refused migration.
func countRenameRows(ctx context.Context, conn rowCounter, rr RenameRows) (int64, bool) {
	var n int64
	if err := conn.QueryRow(ctx, rr.CountSQL()).Scan(&n); err != nil {
		return 0, false
	}
	return n, true
}

// countable says which row renames can be counted on the database as it is:
// not one whose table is absent, or whose matched column this plan adds or
// renames into place. Counting those fails, and inside Migrate's transaction
// one failed query aborts every statement after it, so a fresh database could
// not be created. Uncounted renames are kept.
func countable(current Schema, ops []Op) func(RenameRows) bool {
	pending := map[[2]string]bool{}
	for _, op := range ops {
		switch o := op.(type) {
		case AddColumn:
			pending[[2]string{o.Table, o.Column.Name}] = true
		case RenameColumn:
			pending[[2]string{o.Table, o.To}] = true
		}
	}
	return func(rr RenameRows) bool {
		if current.FindTable(rr.Table) == nil {
			return false
		}
		for _, m := range rr.Match {
			if pending[[2]string{rr.Table, m.Column}] {
				return false
			}
		}
		return true
	}
}

// feedsPrior reports whether prior's SET lands exactly where next's
// WHERE looks: same table, and every assignment in next.Match has the
// same column with the same value in prior.Set, with at least one such
// match assignment. When true, a rename that executes prior first feeds
// rows into next's WHERE clause — so next's live count can read zero
// even though the chain would converge rows if the plan ran.
func feedsPrior(prior, next RenameRows) bool {
	if prior.Table != next.Table {
		return false
	}
	fed := false
	for _, m := range next.Match {
		found := false
		for _, s := range prior.Set {
			if s.Column == m.Column && s.Value == m.Value {
				found = true
				break
			}
		}
		if !found {
			return false
		}
		fed = true
	}
	return fed
}

// filterSettledRenames drops standing renames that would change zero
// rows, in DSL order, forwarding in-order: a rename's effective count
// is its live count plus the maximum Rows over earlier *kept* counted
// renames that feed it (zero when none feeds). Maximum, not sum — a
// row matching two feeders' set clauses once is one row, and each
// rename's Rows is already its own live count.
//
// Invariants:
//   - Read-only: the only conn call is CountSQL (a SELECT); the live
//     schema is observed on the same conn Plan uses, before its DDL
//     runs.
//   - Never fail: a count query error leaves the rename uncounted
//     (Counted stays false, no row suffix) and the plan goes on; when
//     in doubt the step is shown.
//   - Never hide uncounted: an uncounted rename is always kept, even
//     when a counted prior feeds it — a missing count is not evidence
//     the rows converged.
//   - Chained renames survive: an `a to b` then `b to c` pair never
//     loses the second rename when its live count is zero, because the
//     first rename feeds it and its counted Rows carry forward.
//   - Non-standing ops pass through untouched; only RenameRows with
//     Standing() true are candidates.
func filterSettledRenames(ctx context.Context, conn rowCounter, canCount func(RenameRows) bool, ops []Op) []Op {
	kept := make([]Op, 0, len(ops))
	var countedRenames []RenameRows
	for _, op := range ops {
		rr, ok := op.(RenameRows)
		if !ok || !rr.Standing() {
			kept = append(kept, op)
			continue
		}
		var live int64
		counted := false
		if canCount == nil || canCount(rr) {
			live, counted = countRenameRows(ctx, conn, rr)
		}
		var effective int64 = live
		for _, prior := range countedRenames {
			if feedsPrior(prior, rr) && prior.Rows > effective {
				effective = prior.Rows
			}
		}
		if counted && effective == 0 {
			// Settled: the owner reads no zero-row step.
			continue
		}
		if counted {
			rr.Rows = effective
			rr.Counted = true
		}
		kept = append(kept, rr)
		if counted {
			countedRenames = append(countedRenames, rr)
		}
	}
	return kept
}

// Plan builds the ordered ops needed to bring conn's current schema
// in line with `schema`. It does NOT execute them — Apply does that.
// Plan is safe to run as a dry-run preview.
//
// Before anything is planned, a ticket-kind table rename whose old
// and new kind names both already own workflow states is refused
// (checkWorkflowKindConflict): the identity UPDATE would collide on
// WorkflowStates' unique (ticket_kind, name), and the plan stops
// naming both kinds before anything is changed.
//
// Table renames from the schema's `rename` blocks run first as a
// pre-pass (TableRenameOps renames the physical table and adopts the
// desired constraint and index names, so Diff sees no drop/add);
// column renames run next (ColumnRenameOps rewrites the introspected
// shape the same way); DDL comes from Diff (drops → alters → creates,
// per its ordering); the ticket-kind identity UPDATEs a table rename
// emits (tickets.kind, workflowstates.ticket_kind, role
// permissions, saved-view and board-layout text) append after all
// DDL, then the row renames from the same blocks in DSL declaration
// order, so widened constraints accept the new values in the same
// transaction (see renames.go, tablerenames.go).
//
// When AllowDestructive is false, Plan inspects the ops for any
// Op.Destructive() == true and returns DestructiveError carrying
// the first one (and all of them in DestructiveError.All).
func Plan(ctx context.Context, conn PGConn, schema ir.Schema, opts PlanOptions) ([]Op, error) {
	current, err := Introspect(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("introspect: %w", err)
	}
	if err := checkWorkflowKindConflict(ctx, conn, current, schema); err != nil {
		return nil, err
	}
	tableOps, identityOps, afterTables, err := TableRenameOps(schema, current)
	if err != nil {
		return nil, err
	}
	columnOps, rewritten := ColumnRenameOps(schema, afterTables)
	desired := BuildDesired(schema)
	ops := append(tableOps, columnOps...)
	ops = append(ops, Diff(desired, rewritten)...)
	// The ticket-kind identity UPDATEs run after all DDL, like every
	// other row rename: a widened constraint must accept the new kind
	// name before the rows carry it.
	ops = append(ops, identityOps...)
	ops = append(ops, RenameOps(schema)...)
	ops = filterSettledRenames(ctx, conn, countable(current, ops), ops)
	if !opts.AllowDestructive {
		var destructive []Op
		for _, op := range ops {
			if op.Destructive() {
				destructive = append(destructive, op)
			}
		}
		if len(destructive) > 0 {
			return ops, &DestructiveError{Op: destructive[0], All: destructive}
		}
	}
	return ops, nil
}

// checkWorkflowKindConflict refuses a ticket-kind table rename in
// flight whose old and new kind names both already own workflow
// states: the identity UPDATE moves the old rows onto the new kind
// name, and WorkflowStates is unique on (ticket_kind, name), so a
// state name owned by both kinds would collide mid-transaction. The
// plan stops naming both kinds before anything is changed; the
// operator resolves the duplicate first. A rename that is not in
// flight (the old table is gone — converged or never existed) owns
// no UPDATE and is not checked. Read-only: the only conn calls are
// counts.
func checkWorkflowKindConflict(ctx context.Context, conn PGConn, current Schema, schema ir.Schema) error {
	for _, r := range schema.Renames {
		if r.OldTable == "" {
			continue
		}
		t, ok := schema.Tables[r.Table]
		if !ok || t.Ticket == nil {
			continue
		}
		oldLower := strings.ToLower(r.OldTable)
		newLower := strings.ToLower(r.Table)
		inFlight := current.FindTable(oldLower) != nil || current.FindTable(oldLower+"_data") != nil
		if !inFlight || current.FindTable("workflowstates") == nil {
			continue
		}
		var oldN, newN int64
		if err := conn.QueryRow(ctx,
			`SELECT count(*) FROM workflowstates WHERE ticket_kind = $1`, oldLower).Scan(&oldN); err != nil {
			return fmt.Errorf("rename %q: count workflow states for kind %q: %w", r.Table, oldLower, err)
		}
		if oldN == 0 {
			continue
		}
		if err := conn.QueryRow(ctx,
			`SELECT count(*) FROM workflowstates WHERE ticket_kind = $1`, newLower).Scan(&newN); err != nil {
			return fmt.Errorf("rename %q: count workflow states for kind %q: %w", r.Table, newLower, err)
		}
		if newN > 0 {
			return fmt.Errorf("rename %q: workflow states exist under both kind names %q and %q — the rename would collide on WorkflowStates' unique (ticket_kind, name); resolve the duplicate before renaming", r.Table, oldLower, newLower)
		}
	}
	return nil
}
