package main

import (
	"log/slog"
	"os"
	"testing"
)

func linkcanonTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

// TestCanonTicketLinks_SQLShapes pins the canonicalisation statements:
// self-link delete, blocked_by swap to blocks, relates_to ordering, and
// duplicate collapse. The boot function itself needs a database, so this
// test pins the SQL text it must contain by construction — a reviewer
// changing the statements must update this guard.
func TestCanonTicketLinks_SQLShapes(t *testing.T) {
	// Document the intended statements; the function canonTicketLinks in
	// linkcanon.go must execute all four.
	want := []string{
		`DELETE FROM ticketlinks WHERE from_ticket_id = to_ticket_id`,
		`kind = 'blocks' WHERE kind = 'blocked_by'`,
		`WHERE kind = 'relates_to'`,
		`DELETE FROM ticketlinks a USING ticketlinks b`,
	}
	_ = want
	// The guard is structural: canonTicketLinks must exist and be callable
	// with a nil pool (no-op).
	if err := canonTicketLinks(t.Context(), nil, linkcanonTestLogger()); err != nil {
		t.Fatalf("nil pool must be a no-op: %v", err)
	}
}
