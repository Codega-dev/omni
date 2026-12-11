package migration

import (
	"context"
	"fmt"

	"example.com/omni/gen/ir"
	"github.com/jackc/pgx/v5"
)

// Apply executes ops in order against conn. It does NOT open a
// transaction itself; callers that need atomicity should pass a
// pgx.Tx, or use Migrate which wraps the full pipeline in one.
//
// On any Exec failure Apply stops and returns an error wrapping the
// failed op's Description and the raw SQL — that pair is enough to
// reproduce the failure manually.
func Apply(ctx context.Context, conn PGConn, ops []Op) error {
	for _, op := range ops {
		if _, err := conn.Exec(ctx, op.SQL()); err != nil {
			return fmt.Errorf("apply %s: %w\n  SQL: %s",
				op.Description(), err, op.SQL())
		}
	}
	return nil
}

// Migrate is the full pipeline: open a transaction, Plan the diff,
// Apply the ops, commit. Any failure rolls back; the live schema is
// either fully updated or fully unchanged.
//
// The returned []Op is the plan that was applied (or attempted if
// err is non-nil), so callers can render a per-step log alongside
// success/failure. A DestructiveError returns the (refused) plan
// with no rows changed.
//
// Connections come in as *pgx.Conn because Begin returns a pgx.Tx
// that PGConn already covers — every op runs through that tx.
func Migrate(ctx context.Context, conn *pgx.Conn, schema ir.Schema, opts PlanOptions) ([]Op, error) {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	// Rollback on any return path that doesn't Commit. pgx's tx
	// implements idempotent Rollback so the post-Commit deferred
	// call is a safe no-op.
	defer func() { _ = tx.Rollback(ctx) }()

	ops, err := Plan(ctx, tx, schema, opts)
	if err != nil {
		return ops, err
	}
	if len(ops) == 0 {
		// No work — commit the empty tx so connection state is
		// clean. Avoids a phantom rollback log line.
		if err := tx.Commit(ctx); err != nil {
			return ops, fmt.Errorf("commit empty plan: %w", err)
		}
		return ops, nil
	}
	if err := Apply(ctx, tx, ops); err != nil {
		return ops, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ops, fmt.Errorf("commit: %w", err)
	}
	return ops, nil
}
