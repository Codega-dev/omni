package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
)

// canonTicketLinks rewrites legacy TicketLinks rows to the canonical
// vocabulary before the new CHECK and unique index land: one kind per
// relationship, no blocked_by, no self links. Idempotent; runs on every
// boot before loadSchemaIR so the CHECK finds clean rows. Guarded by
// to_regclass so fresh installs (no table yet) are a no-op.
//
//   - delete self links (from = to)
//   - blocked_by A->B becomes blocks B->A (column swap)
//   - order relates_to endpoints (LEAST/GREATEST) so the unique index
//     catches A~B vs B~A
//   - drop later duplicates of (from,to,kind), keeping the earliest row
func canonTicketLinks(ctx context.Context, db *pgxpool.Pool, log *slog.Logger) error {
	if db == nil {
		return nil
	}
	var present bool
	if err := db.QueryRow(ctx, `SELECT to_regclass('ticketlinks') IS NOT NULL`).Scan(&present); err != nil {
		return fmt.Errorf("canon ticket links: probe table: %w", err)
	}
	if !present {
		return nil
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("canon ticket links: begin: %w", err)
	}
	defer tx.Rollback(ctx)
	var nSelf, nSwap, nOrder, nDedup int64
	if tag, err := tx.Exec(ctx, `DELETE FROM ticketlinks WHERE from_ticket_id = to_ticket_id`); err != nil {
		return fmt.Errorf("canon ticket links: delete self links: %w", err)
	} else {
		nSelf = tag.RowsAffected()
	}
	if tag, err := tx.Exec(ctx, `UPDATE ticketlinks SET from_ticket_id = to_ticket_id, to_ticket_id = from_ticket_id, kind = 'blocks' WHERE kind = 'blocked_by'`); err != nil {
		return fmt.Errorf("canon ticket links: rewrite blocked_by: %w", err)
	} else {
		nSwap = tag.RowsAffected()
	}
	if tag, err := tx.Exec(ctx, `UPDATE ticketlinks SET from_ticket_id = LEAST(from_ticket_id, to_ticket_id), to_ticket_id = GREATEST(from_ticket_id, to_ticket_id) WHERE kind = 'relates_to' AND from_ticket_id > to_ticket_id`); err != nil {
		return fmt.Errorf("canon ticket links: order relates_to: %w", err)
	} else {
		nOrder = tag.RowsAffected()
	}
	if tag, err := tx.Exec(ctx, `DELETE FROM ticketlinks a USING ticketlinks b WHERE a.kind = b.kind AND a.from_ticket_id = b.from_ticket_id AND a.to_ticket_id = b.to_ticket_id AND a.id > b.id`); err != nil {
		return fmt.Errorf("canon ticket links: dedup: %w", err)
	} else {
		nDedup = tag.RowsAffected()
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("canon ticket links: commit: %w", err)
	}
	if total := nSelf + nSwap + nOrder + nDedup; total > 0 {
		log.Info("ticket links canonicalised", "self", nSelf, "blocked_by", nSwap, "reordered", nOrder, "duplicates", nDedup)
		auditAdmin(ctx, db, log, adminAuditEvent{Action: "ticketlinks.canon", ResourceType: "ticketlinks",
			Message: fmt.Sprintf("canonicalised %d link rows (self=%d blocked_by=%d reordered=%d duplicates=%d)", total, nSelf, nSwap, nOrder, nDedup), Source: "admin"})
	}
	return nil
}
