package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// signingDDL is the part of schema/core-*.dsl the signing store touches.
var signingDDL = []string{
	`CREATE TABLE users(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), email text NOT NULL UNIQUE, kind text NOT NULL DEFAULT 'human', permission_version int NOT NULL DEFAULT 0, disabled bool NOT NULL DEFAULT false)`,
	`CREATE TABLE oauthidentities(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid NOT NULL REFERENCES users(id), provider text NOT NULL, subject text NOT NULL, email text, UNIQUE(provider, subject))`,
	`CREATE TABLE idempotencykeys(key text PRIMARY KEY, user_id uuid NOT NULL REFERENCES users(id), operation text NOT NULL, result jsonb NOT NULL DEFAULT '{}', created_at timestamptz NOT NULL DEFAULT now())`,
}

// signingTestPool returns a scratch database with two people in it. Skips
// without a live Postgres.
func signingTestPool(t *testing.T) (*pgxpool.Pool, [2]string) {
	t.Helper()
	pool := sharedScratchDB(t, "omni_signing_test", signingDDL)
	var ids [2]string
	for i, email := range []string{"alice@example.com", "bob@example.com"} {
		if err := pool.QueryRow(context.Background(), `INSERT INTO users (email) VALUES ($1) RETURNING id::text`, email).Scan(&ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	return pool, ids
}

// Two server processes are two pools on one database: of many simultaneous
// uses of one proof across both, exactly one is first, and it stays used for a
// process that starts later.
func TestSigningStoreUsesAProofOnceAcrossServers(t *testing.T) {
	ctx := context.Background()
	pool, ids := signingTestPool(t)
	second, err := pgxpool.NewWithConfig(ctx, pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	stores := []pgSigningStore{{db: pool}, {db: second}}
	var won atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			first, err := stores[i%2].consumeProof(ctx, ids[0], "proof-1")
			if err != nil {
				t.Error(err)
			}
			if first {
				won.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if won.Load() != 1 {
		t.Errorf("%d uses were first, want 1", won.Load())
	}
	later, err := pgxpool.NewWithConfig(ctx, pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer later.Close()
	if first, err := (pgSigningStore{db: later}).consumeProof(ctx, ids[0], "proof-1"); err != nil || first {
		t.Errorf("after a restart: first=%v, %v", first, err)
	}
	if first, err := stores[0].consumeProof(ctx, ids[0], "proof-2"); err != nil || !first {
		t.Errorf("another proof: first=%v, %v", first, err)
	}
}

func TestSigningStoreAccountAndLink(t *testing.T) {
	ctx := context.Background()
	pool, ids := signingTestPool(t)
	st := pgSigningStore{db: pool}
	if a, err := st.account(ctx, ids[0]); err != nil || a.Email != "alice@example.com" || a.Kind != "human" {
		t.Errorf("account = %+v, %v", a, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE users SET disabled = true WHERE id = $1::uuid`, ids[1]); err != nil {
		t.Fatal(err)
	}
	if _, err := st.account(ctx, ids[1]); !errors.Is(err, errAccountDisabled) {
		t.Errorf("disabled account: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO oauthidentities (user_id, provider, subject) VALUES ($1::uuid, 'corp', 's1')`, ids[0]); err != nil {
		t.Fatal(err)
	}
	if id, err := st.linkedUser(ctx, "corp", "s1"); err != nil || id != ids[0] {
		t.Errorf("linked = %q, %v", id, err)
	}
	if id, err := st.linkedUser(ctx, "corp", "s2"); err != nil || id != "" {
		t.Errorf("unlinked = %q, %v", id, err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM oauthidentities`).Scan(&n); err != nil || n != 1 {
		t.Errorf("looking up an identity left %d links, %v", n, err)
	}
}
