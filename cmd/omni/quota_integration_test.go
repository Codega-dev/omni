//go:build integration

// Quota integration tests: the enrichQuota read path (user + billing
// group axes, NULL-group exclusion, month rollover, clamping, fail-open
// sentinels) and the 0 -> -1 sentinel migration, run against a live
// Postgres in scratch databases this file owns end to end.
package main

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/pluginproto"
)

// quotaTestDDL is the minimal billing shape enrichQuota reads: the Plan
// 179 columns (Plans defaults, Groups.plan_id, Users.billing_group_id,
// StorageDelta/AiCalls.group_id) without the rest of core-auth.
const quotaTestDDL = `
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE TABLE plans(
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name text,
  max_storage_bytes bigint NOT NULL DEFAULT(-1),
  max_ai_spend_cents_month bigint NOT NULL DEFAULT(-1)
);
CREATE TABLE groups(
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name text,
  plan_id uuid REFERENCES plans(id)
);
CREATE TABLE users(
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  email text,
  plan_id uuid REFERENCES plans(id),
  billing_group_id uuid REFERENCES groups(id)
);
CREATE TABLE storagedelta(
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  user_id uuid NOT NULL REFERENCES users(id),
  group_id uuid REFERENCES groups(id),
  bytes_delta bigint NOT NULL,
  recorded_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE aicalls(
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  user_id uuid NOT NULL REFERENCES users(id),
  group_id uuid REFERENCES groups(id),
  amount_cents bigint NOT NULL,
  recorded_at timestamptz NOT NULL DEFAULT now()
);
`

// quotaTestPool creates the scratch database, applies quotaTestDDL, and
// returns a pool into it. The database is dropped on cleanup. Skips
// without a live Postgres, like the other integration pools.
func quotaTestPool(t *testing.T, dbName string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	dsn := os.Getenv("CODEGEN_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://postgres:postgres@localhost:5432/codegen_engine_test?sslmode=disable"
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Skipf("bad test DSN: %v", err)
	}
	cfg.ConnConfig.Database = "postgres"
	admin, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Skipf("no live Postgres: %v", err)
	}
	t.Cleanup(admin.Close)
	if err := admin.Ping(ctx); err != nil {
		t.Skipf("no live Postgres: %v", err)
	}
	if _, err := admin.Exec(ctx, `DROP DATABASE IF EXISTS `+dbName); err != nil {
		t.Fatalf("drop scratch db: %v", err)
	}
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+dbName); err != nil {
		t.Fatalf("create scratch db: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+dbName); err != nil {
			t.Errorf("drop scratch db: %v", err)
		}
	})
	cfg.ConnConfig.Database = dbName
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect scratch db: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, quotaTestDDL); err != nil {
		t.Fatalf("scratch DDL: %v", err)
	}
	return pool
}

const (
	quotaPlanUser  = "11111111-1111-1111-1111-111111111111" // storage 1000, ai 1000
	quotaPlanGroup = "22222222-2222-2222-2222-222222222222" // storage 500, ai 100
	quotaPlanTight = "33333333-3333-3333-3333-333333333333" // storage 10, ai 10
	quotaPlanDeny  = "44444444-4444-4444-4444-444444444444" // 0,0 = deny-all

	quotaGroup1     = "a0000000-0000-0000-0000-000000000001" // plan group
	quotaGroupTight = "a0000000-0000-0000-0000-000000000002" // plan tight
	quotaGroupNaked = "a0000000-0000-0000-0000-000000000003" // no plan

	quotaUserBothUnder = "b0000000-0000-0000-0000-000000000001" // plan user, billing g1
	quotaUserOver      = "b0000000-0000-0000-0000-000000000002" // plan user over, billing g1
	quotaUserGroupOver = "b0000000-0000-0000-0000-000000000003" // plan user under, billing gtight
	quotaUserNoPlan    = "b0000000-0000-0000-0000-000000000004" // no plan
	quotaUserDeny      = "b0000000-0000-0000-0000-000000000005" // deny-all plan
	quotaUserMulti     = "b0000000-0000-0000-0000-000000000006" // no billing, two groups
	quotaUserClamp     = "b0000000-0000-0000-0000-000000000007" // plan user, deletes overshoot
)

// seedQuotaTest writes the fixture: a multi-group user, NULL-group
// backfill rows, and last-month AI rows that must not leak into this
// month's sums.
//
// Resulting axes (storage/ai):
//   - bothunder user: 400/1000, 60/1000; g1 group: 350/500, 90/100 → allow
//   - userover user: 1050/1000 (over), 40/1000; g1 under → deny via user
//   - groupover user: 55/1000, 51/1000; gtight: 55/10, 50/10 → deny via group
func seedQuotaTest(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	seed := `
INSERT INTO plans(id, name, max_storage_bytes, max_ai_spend_cents_month) VALUES
 ('` + quotaPlanUser + `','user',1000,1000),
 ('` + quotaPlanGroup + `','group',500,100),
 ('` + quotaPlanTight + `','tight',10,10),
 ('` + quotaPlanDeny + `','deny',0,0);
INSERT INTO groups(id, name, plan_id) VALUES
 ('` + quotaGroup1 + `','g1','` + quotaPlanGroup + `'),
 ('` + quotaGroupTight + `','gtight','` + quotaPlanTight + `'),
 ('` + quotaGroupNaked + `','gnaked',NULL);
INSERT INTO users(id, email, plan_id, billing_group_id) VALUES
 ('` + quotaUserBothUnder + `','bothunder@x', '` + quotaPlanUser + `', '` + quotaGroup1 + `'),
 ('` + quotaUserOver + `','userover@x', '` + quotaPlanUser + `', '` + quotaGroup1 + `'),
 ('` + quotaUserGroupOver + `','groupover@x', '` + quotaPlanUser + `', '` + quotaGroupTight + `'),
 ('` + quotaUserNoPlan + `','noplan@x', NULL, NULL),
 ('` + quotaUserDeny + `','deny@x', '` + quotaPlanDeny + `', NULL),
 ('` + quotaUserMulti + `','multi@x', '` + quotaPlanUser + `', NULL),
 ('` + quotaUserClamp + `','clamp@x', '` + quotaPlanUser + `', NULL);
INSERT INTO storagedelta(user_id, group_id, bytes_delta) VALUES
 ('` + quotaUserBothUnder + `','` + quotaGroup1 + `',300),
 ('` + quotaUserBothUnder + `',NULL,100),
 ('` + quotaUserOver + `','` + quotaGroup1 + `',50),
 ('` + quotaUserOver + `',NULL,1000),
 ('` + quotaUserGroupOver + `','` + quotaGroupTight + `',5),
 ('` + quotaUserGroupOver + `','` + quotaGroupTight + `',50),
 ('` + quotaUserDeny + `',NULL,0),
 ('` + quotaUserClamp + `',NULL,-500);
INSERT INTO aicalls(user_id, group_id, amount_cents, recorded_at) VALUES
 ('` + quotaUserBothUnder + `','` + quotaGroup1 + `',50, now()),
 ('` + quotaUserBothUnder + `','` + quotaGroup1 + `',5000, date_trunc('month', now()) - interval '1 month'),
 ('` + quotaUserBothUnder + `',NULL,10, now()),
 ('` + quotaUserOver + `','` + quotaGroup1 + `',40, now()),
 ('` + quotaUserGroupOver + `','` + quotaGroupTight + `',50, now()),
 ('` + quotaUserGroupOver + `',NULL,1, now());
`
	if _, err := pool.Exec(ctx, seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

// TestIntegration_EnrichQuota_DualAxes seeds plans/users/groups/usage —
// including a multi-group user, NULL-group backfill rows, and
// last-month AI rows — and pins the whole read path: user sums, group
// sums filtered on group_id, month rollover, clamping, sentinels, and
// the AND enforcement rule.
func TestIntegration_EnrichQuota_DualAxes(t *testing.T) {
	pool := quotaTestPool(t, "omni_quota_test")
	ctx := context.Background()
	seedQuotaTest(t, ctx, pool)

	// Both under: explicit billing group; NULL backfill and last-month
	// rows must not leak into the group axis or this month's sums.
	uq, gq, err := enrichQuota(ctx, pool, quotaUserBothUnder, []string{quotaGroup1})
	if err != nil {
		t.Fatalf("enrichQuota: %v", err)
	}
	if uq.MaxStorageBytes != 1000 || uq.StorageBytesUsed != 400 {
		t.Errorf("user quota = %+v, want max 1000 used 400 (300 stamped + 100 NULL-group)", uq)
	}
	if uq.MaxAISpendCents != 1000 || uq.AISpendCentsMonth != 60 {
		t.Errorf("user ai = %+v, want max 1000 month 60 (50 + 10 NULL-group, last month excluded)", uq)
	}
	if gq.MaxStorageBytes != 500 || gq.StorageBytesUsed != 350 {
		t.Errorf("group quota = %+v, want max 500 used 350 (300 + 50 stamped, NULL excluded)", gq)
	}
	if gq.MaxAISpendCents != 100 || gq.AISpendCentsMonth != 90 {
		t.Errorf("group ai = %+v, want max 100 month 90 (50 + 40 stamped, last month excluded)", gq)
	}
	if !pluginproto.Allow(uq, gq) {
		t.Error("both-under must allow")
	}

	// User over (1050/1000), group under → deny via the user axis.
	uq, gq, err = enrichQuota(ctx, pool, quotaUserOver, []string{quotaGroup1})
	if err != nil {
		t.Fatalf("enrichQuota: %v", err)
	}
	if !uq.StorageOver() {
		t.Errorf("user storage 1050/1000 must be over: %+v", uq)
	}
	if uq.AIOver() {
		t.Errorf("user ai 40/1000 must be under: %+v", uq)
	}
	if gq.Over() {
		t.Errorf("group must be under: %+v", gq)
	}
	if pluginproto.Allow(uq, gq) {
		t.Error("user-over must deny while group-under allows")
	}

	// User under (55/1000, 51/1000), group over (55/10, 50/10) → deny
	// via the group axis.
	uq, gq, err = enrichQuota(ctx, pool, quotaUserGroupOver, []string{quotaGroupTight})
	if err != nil {
		t.Fatalf("enrichQuota: %v", err)
	}
	if uq.Over() {
		t.Errorf("user must be under: %+v", uq)
	}
	if !gq.Over() {
		t.Errorf("group must be over: %+v", gq)
	}
	if pluginproto.Allow(uq, gq) {
		t.Error("group-over must deny while user-under allows")
	}

	// No plan and unknown user → explicit unlimited sentinel, not zero.
	uq, gq, err = enrichQuota(ctx, pool, quotaUserNoPlan, nil)
	if err != nil {
		t.Fatalf("enrichQuota: %v", err)
	}
	if uq != pluginproto.UnlimitedQuota() || gq != pluginproto.UnlimitedQuota() {
		t.Errorf("no-plan = %+v / %+v, want -1/-1 sentinels", uq, gq)
	}
	uq, gq, err = enrichQuota(ctx, pool, "00000000-0000-0000-0000-000000000000", nil)
	if err == nil {
		t.Error("unknown user should return an error (quotas still sentinels)")
	}
	if uq != pluginproto.UnlimitedQuota() || gq != pluginproto.UnlimitedQuota() {
		t.Errorf("unknown user = %+v / %+v, want -1/-1 sentinels", uq, gq)
	}

	// Deny-all plan (0,0) denies even at zero usage.
	uq, _, err = enrichQuota(ctx, pool, quotaUserDeny, nil)
	if err != nil {
		t.Fatalf("enrichQuota: %v", err)
	}
	if !uq.Over() {
		t.Errorf("zero-limit plan must deny at zero usage: %+v", uq)
	}

	// Multi-group user with no billing_group_id: group axis unlimited
	// (never an ambiguous merged sum).
	uq, gq, err = enrichQuota(ctx, pool, quotaUserMulti, []string{quotaGroup1, quotaGroupTight})
	if err != nil {
		t.Fatalf("enrichQuota: %v", err)
	}
	if gq != pluginproto.UnlimitedQuota() {
		t.Errorf("multi-group without billing_group_id must be unlimited, got %+v", gq)
	}

	// Single direct group derives the billing group when no explicit one
	// is set (clamp user has billing_group_id NULL).
	_, gq, err = enrichQuota(ctx, pool, quotaUserClamp, []string{quotaGroup1})
	if err != nil {
		t.Fatalf("enrichQuota: %v", err)
	}
	if gq.MaxStorageBytes != 500 {
		t.Errorf("single-direct-group must resolve g1, got %+v", gq)
	}

	// Group with no plan → group axis unlimited.
	if _, err := pool.Exec(ctx, `UPDATE users SET billing_group_id = '`+quotaGroupNaked+`' WHERE id = '`+quotaUserMulti+`'`); err != nil {
		t.Fatal(err)
	}
	_, gq, err = enrichQuota(ctx, pool, quotaUserMulti, []string{quotaGroup1, quotaGroupTight})
	if err != nil {
		t.Fatalf("enrichQuota: %v", err)
	}
	if gq != pluginproto.UnlimitedQuota() {
		t.Errorf("plan-less group must be unlimited, got %+v", gq)
	}

	// Deletes that overshoot clamp to zero, never negative.
	uq, _, err = enrichQuota(ctx, pool, quotaUserClamp, nil)
	if err != nil {
		t.Fatalf("enrichQuota: %v", err)
	}
	if uq.StorageBytesUsed != 0 {
		t.Errorf("overshoot deletes must clamp to 0, got %d", uq.StorageBytesUsed)
	}
}

// TestIntegration_MigrateQuotaSentinel pins the 0 -> -1 data migration:
// legacy zeros converge, -1 and positive limits are untouched, and a
// second run is a no-op.
func TestIntegration_MigrateQuotaSentinel(t *testing.T) {
	pool := quotaTestPool(t, "omni_quota_sentinel_test")
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
INSERT INTO plans(id, name, max_storage_bytes, max_ai_spend_cents_month) VALUES
 (gen_random_uuid(),'legacy-zero',0,0),
 (gen_random_uuid(),'mixed',0,250),
 (gen_random_uuid(),'already',-1,-1),
 (gen_random_uuid(),'capped',500,100);`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := migrateQuotaSentinel(ctx, pool, testLogger()); err != nil {
		t.Fatalf("migrateQuotaSentinel: %v", err)
	}
	var zeros int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM plans WHERE max_storage_bytes = 0 OR max_ai_spend_cents_month = 0`).Scan(&zeros); err != nil {
		t.Fatal(err)
	}
	if zeros != 0 {
		t.Errorf("zeros remain after migration: %d", zeros)
	}
	var negOnes int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM plans WHERE max_storage_bytes = -1 AND max_ai_spend_cents_month = -1`).Scan(&negOnes); err != nil {
		t.Fatal(err)
	}
	if negOnes != 2 {
		t.Errorf("fully-unlimited plans = %d, want 2 (legacy-zero, already)", negOnes)
	}
	var storage, ai int
	if err := pool.QueryRow(ctx, `SELECT max_storage_bytes, max_ai_spend_cents_month FROM plans WHERE name = 'mixed'`).Scan(&storage, &ai); err != nil {
		t.Fatal(err)
	}
	if storage != -1 || ai != 250 {
		t.Errorf("mixed plan = %d/%d, want -1/250", storage, ai)
	}
	if err := pool.QueryRow(ctx, `SELECT max_storage_bytes, max_ai_spend_cents_month FROM plans WHERE name = 'capped'`).Scan(&storage, &ai); err != nil {
		t.Fatal(err)
	}
	if storage != 500 || ai != 100 {
		t.Errorf("capped plan changed to %d/%d", storage, ai)
	}
	// Second run converges to zero rows touched (no error, still clean).
	if err := migrateQuotaSentinel(ctx, pool, testLogger()); err != nil {
		t.Fatalf("second run: %v", err)
	}
}

// TestIntegration_EnrichQuota_ErrorIsFailOpen pins fail-open on query
// error: against a database without the billing tables, both axes come
// back as the unlimited sentinel (never zero-value deny).
func TestIntegration_EnrichQuota_ErrorIsFailOpen(t *testing.T) {
	pool := quotaTestPool(t, "omni_quota_bare_test")
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP TABLE storagedelta, aicalls, users, groups, plans`); err != nil {
		t.Fatalf("drop: %v", err)
	}
	uq, gq, err := enrichQuota(ctx, pool, quotaUserBothUnder, []string{quotaGroup1})
	if err == nil {
		t.Error("missing tables should error")
	}
	if uq != pluginproto.UnlimitedQuota() || gq != pluginproto.UnlimitedQuota() {
		t.Errorf("error path = %+v / %+v, want -1/-1 sentinels", uq, gq)
	}
}
