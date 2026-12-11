//go:build integration

// pgOAuthStore against a live Postgres, with the tables created from
// schema/core-auth.dsl so the columns the SQL names are the shipped ones.
//
//	go test -tags integration ./cmd/omni/ -run TestIntegration_OAuthStore
package main

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// oauthStorePool returns a scratch database holding core-auth.dsl's tables,
// the store over it, and two people.
func oauthStorePool(t *testing.T) (*pgxpool.Pool, pgOAuthStore, [2]string) {
	t.Helper()
	ctx := context.Background()
	pool := selfMigratePool(t)
	// core-auth.dsl references tables the other core fragments declare, so
	// the whole core schema parses together.
	files, err := filepath.Glob(filepath.Join("..", "..", "schema", "core-*.dsl"))
	if err != nil || len(files) == 0 {
		t.Fatalf("core schema fragments: %v %v", files, err)
	}
	var dsl []byte
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		dsl = append(append(dsl, b...), '\n')
	}
	bootCfg := testBootConfig(t, "", "")
	if _, err := selfMigrate(ctx, pool, dsl, testLogger(), false, bootCfg.backupPolicy()); err != nil {
		t.Fatalf("create core-auth tables: %v", err)
	}
	for _, name := range []string{"users", "oauthclients", "oauthgrants"} {
		if !tableExists(t, ctx, pool, name) {
			t.Fatalf("table %s not created from core-auth.dsl", name)
		}
	}
	var ids [2]string
	for i, email := range []string{"alice@example.com", "bob@example.com"} {
		if err := pool.QueryRow(ctx, `INSERT INTO users (email) VALUES ($1) RETURNING id::text`, email).Scan(&ids[i]); err != nil {
			t.Fatalf("seed user: %v", err)
		}
	}
	st := pgOAuthStore{db: pool}
	if err := st.insertClient(ctx, oauthClient{ClientID: "c1", Name: "Claude Code", RedirectURIs: []string{"http://127.0.0.1/cb", "https://x.example/cb"}}); err != nil {
		t.Fatalf("insertClient: %v", err)
	}
	return pool, st, ids
}

func pendingGrant(user, code, placeholder string) oauthGrant {
	return oauthGrant{ClientID: "c1", UserID: user, RefreshHash: placeholder, CodeHash: code,
		CodeChallenge: "challenge", RedirectURI: "http://127.0.0.1/cb", Resource: "https://omni.example.com/mcp"}
}

func TestIntegration_OAuthStore_ClientsAndEmail(t *testing.T) {
	ctx := context.Background()
	_, st, ids := oauthStorePool(t)

	c, err := st.client(ctx, "c1")
	if err != nil || c.Name != "Claude Code" || len(c.RedirectURIs) != 2 || c.RedirectURIs[1] != "https://x.example/cb" {
		t.Fatalf("client = %+v, %v", c, err)
	}
	if _, err := st.client(ctx, "nope"); err != errOAuthNoClient {
		t.Errorf("unknown client err = %v", err)
	}
	if err := st.insertClient(ctx, oauthClient{ClientID: "c1", Name: "dup"}); err == nil {
		t.Error("duplicate client_id accepted")
	}
	if email, err := st.userEmail(ctx, ids[0]); err != nil || email != "alice@example.com" {
		t.Errorf("userEmail = %q, %v", email, err)
	}
}

func TestIntegration_OAuthStore_CodeLifecycle(t *testing.T) {
	ctx := context.Background()
	_, st, ids := oauthStorePool(t)

	if err := st.insertCode(ctx, pendingGrant(ids[0], "code1", "ph1")); err != nil {
		t.Fatalf("insertCode: %v", err)
	}
	g, err := st.grantByCode(ctx, "code1")
	if err != nil {
		t.Fatalf("grantByCode: %v", err)
	}
	if g.ID == "" || g.ClientName != "Claude Code" || g.UserID != ids[0] || g.CodeChallenge != "challenge" ||
		g.RedirectURI != "http://127.0.0.1/cb" || g.Resource != "https://omni.example.com/mcp" || g.RevokedAt != nil || g.CreatedAt.IsZero() {
		t.Errorf("pending grant = %+v", g)
	}
	if _, err := st.grantByCode(ctx, "missing"); err != errOAuthNoGrant {
		t.Errorf("missing code err = %v", err)
	}
	// A pending code is not yet a live grant.
	if gs, err := st.userGrants(ctx, ids[0]); err != nil || len(gs) != 0 {
		t.Errorf("userGrants before redeem = %v, %v", gs, err)
	}

	ok, err := st.redeemCode(ctx, "code1", "r1")
	if err != nil || !ok {
		t.Fatalf("redeemCode = %v, %v", ok, err)
	}
	if ok, _ := st.redeemCode(ctx, "code1", "r1b"); ok {
		t.Error("second redeem of the same code succeeded")
	}
	g, err = st.grantByCode(ctx, "code1")
	if err != nil || g.CodeChallenge != "" || g.RefreshHash != "r1" {
		t.Errorf("redeemed grant = %+v, %v", g, err)
	}
	byRefresh, err := st.grantByRefresh(ctx, "r1")
	if err != nil || byRefresh.ID != g.ID {
		t.Errorf("grantByRefresh = %+v, %v", byRefresh, err)
	}
	if _, err := st.grantByRefresh(ctx, "zz"); err != errOAuthNoGrant {
		t.Errorf("missing refresh err = %v", err)
	}
	if gs, err := st.userGrants(ctx, ids[0]); err != nil || len(gs) != 1 || gs[0].ID != g.ID {
		t.Errorf("userGrants after redeem = %v, %v", gs, err)
	}

	// Rotation: the old hash stops working, the new one is current.
	if ok, err := st.rotateRefresh(ctx, "r1", "r2"); err != nil || !ok {
		t.Fatalf("rotateRefresh = %v, %v", ok, err)
	}
	if ok, _ := st.rotateRefresh(ctx, "r1", "r3"); ok {
		t.Error("rotating a stale hash succeeded")
	}
	if _, err := st.grantByRefresh(ctx, "r1"); err != errOAuthNoGrant {
		t.Errorf("old refresh still resolves: %v", err)
	}
	// A pending (unredeemed) grant's placeholder cannot be rotated.
	if err := st.insertCode(ctx, pendingGrant(ids[0], "code2", "ph2")); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.rotateRefresh(ctx, "ph2", "x"); ok {
		t.Error("rotated an unredeemed grant")
	}

	// revokeGrant ends the grant for refresh and listing alike.
	if err := st.revokeGrant(ctx, g.ID); err != nil {
		t.Fatalf("revokeGrant: %v", err)
	}
	if ok, _ := st.rotateRefresh(ctx, "r2", "r4"); ok {
		t.Error("rotated a revoked grant")
	}
	if gs, _ := st.userGrants(ctx, ids[0]); len(gs) != 0 {
		t.Errorf("revoked grant still listed: %v", gs)
	}
}

func TestIntegration_OAuthStore_ExpiredAndRevokedRefuse(t *testing.T) {
	ctx := context.Background()
	pool, st, ids := oauthStorePool(t)

	// Expired: neither redeem nor rotate.
	if err := st.insertCode(ctx, pendingGrant(ids[0], "old-code", "old-ph")); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE oauthgrants SET expires_at = now() - interval '1 minute' WHERE code_hash = 'old-code'`); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.redeemCode(ctx, "old-code", "x"); ok {
		t.Error("redeemed an expired code")
	}
	if err := st.insertCode(ctx, pendingGrant(ids[0], "live-code", "live-ph")); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.redeemCode(ctx, "live-code", "live-r"); !ok {
		t.Fatal("redeem live code failed")
	}
	if _, err := pool.Exec(ctx, `UPDATE oauthgrants SET expires_at = now() - interval '1 minute' WHERE refresh_hash = 'live-r'`); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.rotateRefresh(ctx, "live-r", "next"); ok {
		t.Error("rotated an expired grant")
	}
	if gs, _ := st.userGrants(ctx, ids[0]); len(gs) != 0 {
		t.Errorf("expired grant listed: %v", gs)
	}

	// Revoked: neither redeem nor rotate.
	if err := st.insertCode(ctx, pendingGrant(ids[0], "rev-code", "rev-ph")); err != nil {
		t.Fatal(err)
	}
	g, _ := st.grantByCode(ctx, "rev-code")
	if err := st.revokeGrant(ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.redeemCode(ctx, "rev-code", "x"); ok {
		t.Error("redeemed a revoked code")
	}
	if err := st.insertCode(ctx, pendingGrant(ids[0], "rev2-code", "rev2-ph")); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.redeemCode(ctx, "rev2-code", "rev2-r"); !ok {
		t.Fatal("redeem failed")
	}
	g2, _ := st.grantByCode(ctx, "rev2-code")
	if err := st.revokeGrant(ctx, g2.ID); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.rotateRefresh(ctx, "rev2-r", "n"); ok {
		t.Error("rotated a revoked grant")
	}
	if got, err := st.grantByRefresh(ctx, "rev2-r"); err != nil || got.RevokedAt == nil {
		t.Errorf("revoked grant = %+v, %v", got, err)
	}
}

func TestIntegration_OAuthStore_RacesYieldOneWinner(t *testing.T) {
	ctx := context.Background()
	_, st, ids := oauthStorePool(t)

	race := func(name string, fn func(i int) (bool, error)) {
		t.Helper()
		const n = 8
		var wins atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				ok, err := fn(i)
				if err != nil {
					t.Errorf("%s: %v", name, err)
				}
				if ok {
					wins.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if wins.Load() != 1 {
			t.Errorf("%s: %d winners, want exactly 1", name, wins.Load())
		}
	}

	if err := st.insertCode(ctx, pendingGrant(ids[0], "race-code", "race-ph")); err != nil {
		t.Fatal(err)
	}
	race("redeemCode", func(i int) (bool, error) {
		return st.redeemCode(ctx, "race-code", "race-r-"+string(rune('a'+i)))
	})

	// Rotate from whichever refresh hash won.
	g, err := st.grantByCode(ctx, "race-code")
	if err != nil {
		t.Fatal(err)
	}
	race("rotateRefresh", func(i int) (bool, error) {
		return st.rotateRefresh(ctx, g.RefreshHash, "rot-"+string(rune('a'+i)))
	})
}

func TestIntegration_OAuthStore_UserScopedRevocation(t *testing.T) {
	ctx := context.Background()
	_, st, ids := oauthStorePool(t)

	mint := func(user, code, refresh string) oauthGrant {
		t.Helper()
		if err := st.insertCode(ctx, pendingGrant(user, code, code+"-ph")); err != nil {
			t.Fatal(err)
		}
		if ok, err := st.redeemCode(ctx, code, refresh); err != nil || !ok {
			t.Fatalf("redeem %s: %v %v", code, ok, err)
		}
		g, err := st.grantByCode(ctx, code)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	a1 := mint(ids[0], "a1", "ra1")
	a2 := mint(ids[0], "a2", "ra2")
	b1 := mint(ids[1], "b1", "rb1")

	// Bob cannot revoke Alice's grant.
	if ok, err := st.revokeUserGrant(ctx, ids[1], a1.ID); err != nil || ok {
		t.Errorf("revokeUserGrant on another person's grant = %v, %v", ok, err)
	}
	if got, _ := st.grantByRefresh(ctx, "ra1"); got.RevokedAt != nil {
		t.Error("another person's revoke took effect")
	}
	if ok, err := st.revokeUserGrant(ctx, ids[0], a1.ID); err != nil || !ok {
		t.Errorf("revokeUserGrant own = %v, %v", ok, err)
	}
	if ok, _ := st.revokeUserGrant(ctx, ids[0], "not-a-uuid-at-all"); ok {
		t.Error("revoked a nonexistent grant")
	}
	if gs, _ := st.userGrants(ctx, ids[0]); len(gs) != 1 || gs[0].ID != a2.ID {
		t.Errorf("alice's live grants = %v", gs)
	}

	mint(ids[0], "a3", "ra3")
	n, err := st.revokeAllUserGrants(ctx, ids[0])
	if err != nil || n != 2 {
		t.Errorf("revokeAllUserGrants = %d, %v; want 2 (a2, a3; a1 was already revoked)", n, err)
	}
	if gs, _ := st.userGrants(ctx, ids[0]); len(gs) != 0 {
		t.Errorf("alice still has grants: %v", gs)
	}
	if gs, _ := st.userGrants(ctx, ids[1]); len(gs) != 1 || gs[0].ID != b1.ID {
		t.Errorf("bob's grants disturbed: %v", gs)
	}
}
