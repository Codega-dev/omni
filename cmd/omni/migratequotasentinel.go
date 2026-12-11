package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
)

// migrateQuotaSentinel converges pre-Plan-179 plan rows to the new
// negative-means-unlimited sentinel: every 0 limit becomes -1.
// Idempotent; runs on every boot before loadSchemaIR so the new column
// defaults land on clean rows. Guarded by to_regclass so fresh installs
// (no table yet) are a no-op, and by the WHERE clause so converged
// databases match zero rows.
//
// Why a fixup and not just the DSL default: the DSL changes the column
// DEFAULT for NEW rows, but existing rows still carry 0 — which now
// means deny-all. Without this UPDATE every legacy plan would deny all
// storage and AI spend on upgrade.
func migrateQuotaSentinel(ctx context.Context, db *pgxpool.Pool, log *slog.Logger) error {
	if db == nil {
		return nil
	}
	var present bool
	if err := db.QueryRow(ctx, `SELECT to_regclass('plans') IS NOT NULL`).Scan(&present); err != nil {
		return fmt.Errorf("migrate quota sentinel: probe table: %w", err)
	}
	if !present {
		return nil
	}
	var nStorage, nAI int64
	if tag, err := db.Exec(ctx, `UPDATE plans SET max_storage_bytes = -1 WHERE max_storage_bytes = 0`); err != nil {
		return fmt.Errorf("migrate quota sentinel: storage default: %w", err)
	} else {
		nStorage = tag.RowsAffected()
	}
	if tag, err := db.Exec(ctx, `UPDATE plans SET max_ai_spend_cents_month = -1 WHERE max_ai_spend_cents_month = 0`); err != nil {
		return fmt.Errorf("migrate quota sentinel: ai default: %w", err)
	} else {
		nAI = tag.RowsAffected()
	}
	if total := nStorage + nAI; total > 0 {
		log.Info("quota sentinel migrated", "storage", nStorage, "ai_spend", nAI)
	}
	return nil
}
