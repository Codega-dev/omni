//go:build integration

package engine

import (
	"context"
	"strings"
	"testing"

	"example.com/omni/gen/parser"
)

// TestIntegration_ReparentRewrite exercises the real ltree rewrite: one
// UPDATE re-roots the moved row and every descendant atomically.
func TestIntegration_ReparentRewrite(t *testing.T) {
	const dsl = `
table Groups {
  id        uuid pk default(gen_random_uuid())
  name      text
  parent_id uuid ? ->Groups.id
  path      ltree
}
`
	h := newHarness(t, dsl)
	ctx := context.Background()
	if _, err := h.pool.Exec(ctx, `INSERT INTO groups (name, path) VALUES
		('root', 'root'),
		('child', 'root.child'),
		('grand', 'root.child.grand'),
		('other', 'other')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s, err := parser.Parse("test.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := NewPgxSource(h.pool)
	n, err := src.MoveSubtree(ctx, s.Tables["Groups"], "root.child", "other", 1)
	if err != nil {
		t.Fatalf("MoveSubtree: %v", err)
	}
	if n != 2 {
		t.Errorf("rows moved = %d, want 2 (child + grand)", n)
	}
	got := map[string]string{}
	rows, err := h.pool.Query(ctx, `SELECT name, path::text FROM groups`)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, path string
		rows.Scan(&name, &path)
		got[name] = path
	}
	if got["child"] != "other.child" {
		t.Errorf("child = %q, want other.child", got["child"])
	}
	if got["grand"] != "other.child.grand" {
		t.Errorf("grand = %q, want other.child.grand", got["grand"])
	}
	if got["root"] != "root" || got["other"] != "other" {
		t.Errorf("untouched rows moved: %+v", got)
	}
}

// TestIntegration_TicketLinksConstraints pins the CHECK (no self links)
// and the unique (from, to, kind) on ticketlinks.
func TestIntegration_TicketLinksConstraints(t *testing.T) {
	const dsl = `
table Groups {
  id   uuid pk default(gen_random_uuid())
  name text
}
table Tickets {
  id        uuid pk default(gen_random_uuid())
  group_id  uuid ->Groups.id
  title     text
  path      ltree
  parent_id uuid ? ->Tickets.id
}
table TicketLinks {
  id             uuid pk default(gen_random_uuid())
  group_id       uuid ->Groups.id
  from_ticket_id uuid ->Tickets.id filter check(from_ticket_id <> to_ticket_id)
  to_ticket_id   uuid ->Tickets.id filter
  kind           enum(relates_to,blocks,validates,mitigates,duplicates,part_of) filter
  @scoped
  @unique(from_ticket_id, to_ticket_id, kind)
}
`
	h := newHarness(t, dsl)
	ctx := context.Background()
	var g, a, b string
	if err := h.pool.QueryRow(ctx, `INSERT INTO groups (name) VALUES ('g') RETURNING id::text`).Scan(&g); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	if err := h.pool.QueryRow(ctx, `INSERT INTO tickets (group_id, title, path) VALUES ($1, 'a', 'a') RETURNING id::text`, g).Scan(&a); err != nil {
		t.Fatalf("seed a: %v", err)
	}
	if err := h.pool.QueryRow(ctx, `INSERT INTO tickets (group_id, title, path) VALUES ($1, 'b', 'b') RETURNING id::text`, g).Scan(&b); err != nil {
		t.Fatalf("seed b: %v", err)
	}
	if _, err := h.pool.Exec(ctx, `INSERT INTO ticketlinks (group_id, from_ticket_id, to_ticket_id, kind) VALUES ($1, $2, $2, 'blocks')`, g, a); err == nil {
		t.Fatal("self link must fail the CHECK")
	} else if !strings.Contains(err.Error(), "check") && !strings.Contains(err.Error(), "23514") {
		t.Logf("self-link error (want CHECK): %v", err)
	}
	if _, err := h.pool.Exec(ctx, `INSERT INTO ticketlinks (group_id, from_ticket_id, to_ticket_id, kind) VALUES ($1, $2, $3, 'blocks')`, g, a, b); err != nil {
		t.Fatalf("first link: %v", err)
	}
	if _, err := h.pool.Exec(ctx, `INSERT INTO ticketlinks (group_id, from_ticket_id, to_ticket_id, kind) VALUES ($1, $2, $3, 'blocks')`, g, a, b); err == nil {
		t.Fatal("duplicate link must fail the unique index")
	}
}
