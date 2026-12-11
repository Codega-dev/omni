//go:build integration

// Notifications integration: two users and a plugin against live Postgres
// (same harness as authz_integration_test.go). The plugin broadcasts;
// each user lists exactly their own copy; A marks read and B's copy stays
// unread; A cannot update B's row; the unread aggregate for A is correct.
//
//	go test -tags integration ./cmd/omni/ -run Notifications -v
package main

import (
	"context"
	"testing"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
)

const notificationsTestDSL = `
table Users {
  id uuid pk
  kind text ?
  disabled bool ?
}
table Groups {
  id uuid pk
  path ltree ?
}
table Memberships {
  id uuid pk
  user_id uuid ->Users.id
  group_id uuid ->Groups.id
}
table Notifications {
  id uuid pk
  recipient_id uuid ->Users.id
  scope text ?
  group_id uuid ? ->Groups.id
  broadcast_id uuid ?
  severity text ?
  title text
  body text ?
  read_at timestamptz ?
  dismissed_at timestamptz ?
  created_at timestamptz ?

  @personal(recipient_id)
}
`

const notificationsTestDDL = `
ALTER TABLE users ADD COLUMN IF NOT EXISTS disabled bool DEFAULT false;
CREATE TABLE IF NOT EXISTS notifications(
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  recipient_id uuid REFERENCES users(id),
  scope text DEFAULT 'user',
  group_id uuid REFERENCES groups(id),
  broadcast_id uuid,
  severity text DEFAULT 'info',
  title text NOT NULL,
  body text,
  read_at timestamptz,
  dismissed_at timestamptz,
  created_at timestamptz DEFAULT now()
);
`

func TestNotifications_Integration(t *testing.T) {
	pool := authzTestPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, notificationsTestDDL); err != nil {
		t.Fatalf("notifications ddl: %v", err)
	}

	s, err := parser.Parse("notifications-test.dsl", []byte(notificationsTestDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ds := engine.NewPgxSource(pool)
	hooks := engine.NewHooks()
	engine.RegisterPersonalHooks(s, hooks, ds)
	tbl := s.Tables["Notifications"]

	pluginCtx := auth.WithUser(ctx, auth.User{ID: azPluginUser, Kind: "plugin"})
	aliceCtx := auth.WithUser(ctx, auth.User{ID: azAlice, Kind: "human"})
	bobCtx := auth.WithUser(ctx, auth.User{ID: azBob, Kind: "human"})

	// The plugin broadcasts server-wide.
	origInput := map[string]any{
		"recipient_id": azPluginUser,
		"scope":        "server",
		"title":        "plan landed",
		"severity":     "info",
	}
	if err := hooks.RunBeforeCreate(pluginCtx, tbl, origInput); err != nil {
		t.Fatalf("plugin BeforeCreate: %v", err)
	}
	orig, err := ds.Insert(pluginCtx, tbl, origInput, engine.AllColumns(tbl))
	if err != nil {
		t.Fatalf("plugin Insert: %v", err)
	}
	if err := hooks.RunAfterCreate(pluginCtx, tbl, orig); err != nil {
		t.Fatalf("plugin AfterCreate (fan-out): %v", err)
	}

	listFor := func(userCtx context.Context) []map[string]any {
		opt := engine.ListOptions{}
		if err := hooks.RunBeforeList(userCtx, tbl, &opt); err != nil {
			t.Fatalf("BeforeList: %v", err)
		}
		rows, err := ds.List(userCtx, tbl, engine.AllColumns(tbl), opt)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		for _, r := range rows {
			if err := hooks.RunAfterRead(userCtx, tbl, r); err != nil {
				t.Fatalf("AfterRead: %v", err)
			}
		}
		return rows
	}

	aliceRows := listFor(aliceCtx)
	bobRows := listFor(bobCtx)
	if len(aliceRows) != 1 {
		t.Fatalf("alice lists %d rows, want exactly her own copy", len(aliceRows))
	}
	if len(bobRows) != 1 {
		t.Fatalf("bob lists %d rows, want exactly his own copy", len(bobRows))
	}
	broadcast := engine.CanonicalOwnerID(orig["broadcast_id"])
	_ = broadcast
	aliceBroadcast := ""
	if v, ok := aliceRows[0]["broadcast_id"]; ok && v != nil {
		aliceBroadcast = engine.CanonicalOwnerID(v)
	}
	bobBroadcast := ""
	if v, ok := bobRows[0]["broadcast_id"]; ok && v != nil {
		bobBroadcast = engine.CanonicalOwnerID(v)
	}
	if aliceBroadcast == "" || aliceBroadcast != bobBroadcast {
		t.Fatalf("broadcast_id not shared: alice=%q bob=%q", aliceBroadcast, bobBroadcast)
	}
	origBroadcast := ""
	if v, ok := orig["broadcast_id"]; ok && v != nil {
		origBroadcast = engine.CanonicalOwnerID(v)
	}
	if origBroadcast != aliceBroadcast {
		t.Fatalf("original broadcast_id %q != copies %q", origBroadcast, aliceBroadcast)
	}

	// A marks read and B's copy stays unread.
	aliceID := aliceRows[0]["id"]
	if err := hooks.RunBeforeUpdate(aliceCtx, tbl, aliceID, map[string]any{"read_at": "now()"}); err != nil {
		t.Fatalf("alice BeforeUpdate read: %v", err)
	}
	// Update read_at via SQL now() to avoid timestamp literal issues.
	if _, err := pool.Exec(ctx, `UPDATE notifications SET read_at = now() WHERE id = $1::uuid`, aliceID); err != nil {
		t.Fatalf("alice mark read: %v", err)
	}
	var bobRead any
	if err := pool.QueryRow(ctx, `SELECT read_at FROM notifications WHERE id = $1::uuid`, bobRows[0]["id"]).Scan(&bobRead); err != nil {
		t.Fatalf("bob read_at: %v", err)
	}
	if bobRead != nil {
		t.Fatalf("bob's copy is read, want unread")
	}

	// A cannot update B's row.
	if err := hooks.RunBeforeUpdate(aliceCtx, tbl, bobRows[0]["id"], map[string]any{"title": "hijack"}); err == nil {
		t.Fatal("alice updating bob's row was allowed")
	}

	// Unread aggregate for A is correct (0 unread after marking read).
	aliceOpt := engine.ListOptions{OwnerScope: &engine.OwnerScope{Column: "recipient_id", UserID: azAlice}}
	aliceOpt.Predicate = &engine.Predicate{Op: engine.OpIsNull, Column: "read_at", Value: true}
	agg, err := ds.Aggregate(ctx, tbl, nil, nil, aliceOpt)
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	if agg["count"] != 0 && agg["count"] != int(0) && agg["count"] != int64(0) {
		// pgx returns int64 for COUNT(*).
		if c, ok := agg["count"].(int64); !ok || c != 0 {
			t.Fatalf("alice unread count = %v, want 0", agg["count"])
		}
	}
}
