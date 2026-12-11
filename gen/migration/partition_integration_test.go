//go:build integration

package migration

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"example.com/omni/gen/parser"
)

// auditLikeDSL is the AuditEvents shape at small scale: a pk the
// partition key joins, a sort column, and enum-style checks. The
// conversion below mirrors cmd/omni/audit.go's ensureAuditPartitions
// (rename, recreate PARTITION BY RANGE, PK(id, occurred_at), forensic
// indexes, monthly partitions).
const auditLikeDSL = `
table AuditTrail {
  id          uuid        pk default(gen_random_uuid())
  occurred_at timestamptz default(now()) sort
  action      text        filter
  result      text        default('ok') filter check(result in ('ok', 'denied'))
}
`

// TestIntegration_PartitionedParentConverges is the 42P16 regression
// test: a partitioned table must plan as a no-op against its DSL.
// Before the fix, introspection read each partition as an ordinary
// table and planned ALTER TABLE <partition> DROP CONSTRAINT for the
// inherited checks — which Postgres refuses (SQLSTATE 42P16) — plus
// DROP TABLE for the partitions themselves, blocking every fragment
// apply on any database with audit partitions (including fresh ones).
func TestIntegration_PartitionedParentConverges(t *testing.T) {
	conn := integrationConn(t)
	ctx := context.Background()

	// The migrator creates the logical shape first, exactly as
	// self-migrate does on a fresh database.
	applyDSL(t, conn, auditLikeDSL)

	// Then the operational layer converts it, exactly as the fixed
	// ensureAuditPartitions does: rename away, drop the empty
	// original BEFORE recreating (so the canonical constraint names
	// are free — creating first disambiguates them with a check1
	// suffix that mismatches the DSL forever), recreate partitioned
	// with the key in the PK, reindex, attach monthly partitions.
	convertLikeEnsureAuditPartitions(t, conn, false)

	// The partitions are physical artifacts: invisible to introspection.
	got, err := Introspect(ctx, conn)
	if err != nil {
		t.Fatalf("introspect: %v", err)
	}
	if got.FindTable("audittrail_2026_10") != nil || got.FindTable("audittrail_2026_11") != nil {
		t.Error("partitions are introspected as tables — phantom drops follow")
	}
	parent := got.FindTable("audittrail")
	if parent == nil {
		t.Fatal("partitioned parent is not introspected")
	}
	if parent.PrimaryKey == nil || len(parent.PrimaryKey.Columns) != 1 || parent.PrimaryKey.Columns[0] != "id" {
		t.Errorf("parent PK = %+v, want the logical (id) with the partition key normalised out", parent.PrimaryKey)
	}

	// The whole point: planning against the partitioned reality is a
	// no-op, with the strict policy on. No allowDestructive, no
	// refusal, no ops.
	s, err := parser.Parse("t.dsl", []byte(auditLikeDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ops, err := Plan(ctx, conn, s, PlanOptions{})
	if err != nil {
		t.Fatalf("plan refused: %v", err)
	}
	if len(ops) != 0 {
		t.Fatalf("plan not empty (%d ops):\n%s", len(ops), opSummary(ops))
	}

	// And the round-trip property holds through Diff directly.
	assertRoundTrip(t, conn, auditLikeDSL)

	// Belt and braces: no op may name a partition, whatever the plan.
	for _, op := range ops {
		if strings.Contains(op.Description(), "audittrail_2026") {
			t.Errorf("partition op planned: %s", op.Description())
		}
	}
}

// convertLikeEnsureAuditPartitions replays the operational half the DSL
// cannot express: the logical table becomes a RANGE parent with the
// partition key in its PK, checks ride along as inherited constraints,
// and two monthly partitions attach. legacy=true replays the PRE-fix
// ordering (recreate before drop, no explicit names), which is how
// existing databases acquired their check1-suffixed constraints.
func convertLikeEnsureAuditPartitions(t *testing.T, conn *pgx.Conn, legacy bool) {
	t.Helper()
	ctx := context.Background()
	check := `CHECK (result in ('ok', 'denied'))`
	if !legacy {
		check = `CONSTRAINT audittrail_result_check CHECK (result in ('ok', 'denied'))`
	}
	stmts := []string{
		`ALTER TABLE audittrail RENAME TO audittrail_unpartitioned`,
		`CREATE TABLE audittrail (
			id uuid NOT NULL DEFAULT gen_random_uuid(),
			occurred_at timestamptz NOT NULL DEFAULT now(),
			action text NOT NULL,
			result text NOT NULL DEFAULT 'ok' ` + check + `,
			PRIMARY KEY (id, occurred_at)
		) PARTITION BY RANGE (occurred_at)`,
	}
	if !legacy {
		stmts = append(stmts, `DROP TABLE audittrail_unpartitioned`)
	}
	stmts = append(stmts,
		`CREATE INDEX IF NOT EXISTS audittrail_occurred_at_idx ON audittrail (occurred_at)`,
		`CREATE INDEX IF NOT EXISTS audittrail_action_idx ON audittrail (action)`,
		`CREATE INDEX IF NOT EXISTS audittrail_result_idx ON audittrail (result)`,
	)
	if legacy {
		stmts = append(stmts, `DROP TABLE audittrail_unpartitioned`)
	}
	stmts = append(stmts,
		`CREATE TABLE audittrail_2026_10 PARTITION OF audittrail FOR VALUES FROM ('2026-10-01') TO ('2026-11-01')`,
		`CREATE TABLE audittrail_2026_11 PARTITION OF audittrail FOR VALUES FROM ('2026-11-01') TO ('2026-12-01')`,
	)
	for _, stmt := range stmts {
		if _, err := conn.Exec(ctx, stmt); err != nil {
			t.Fatalf("convert: %s: %v", stmt, err)
		}
	}
}

// TestIntegration_LegacyCheckSuffixHealsWithOneFlaggedApply pins the
// migration path for databases converted BEFORE the naming fix (the
// 42P16 reporter's shape: parent and partitions carrying
// result_check1): the strict policy still refuses, the flagged plan
// touches the parent only — never a partition, never a table — and one
// flagged apply converges permanently.
func TestIntegration_LegacyCheckSuffixHealsWithOneFlaggedApply(t *testing.T) {
	conn := integrationConn(t)
	ctx := context.Background()

	applyDSL(t, conn, auditLikeDSL)
	convertLikeEnsureAuditPartitions(t, conn, true)

	s, err := parser.Parse("t.dsl", []byte(auditLikeDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	// Strict policy refuses: the legacy suffix genuinely differs.
	if _, err := Plan(ctx, conn, s, PlanOptions{}); !IsDestructiveError(err) {
		t.Fatalf("strict plan = %v, want DestructiveError", err)
	}

	// Flagged plan: parent rename-pair only. Anything naming a
	// partition or dropping a table here would be the old bug.
	ops, err := Plan(ctx, conn, s, PlanOptions{AllowDestructive: true})
	if err != nil {
		t.Fatalf("flagged plan: %v", err)
	}
	for _, op := range ops {
		d := op.Description()
		if strings.Contains(d, "audittrail_2026") {
			t.Errorf("partition op planned: %s", d)
		}
		if strings.HasPrefix(d, "drop table") {
			t.Errorf("table drop planned: %s", d)
		}
	}
	var sawDrop, sawAdd bool
	for _, op := range ops {
		switch op.(type) {
		case DropCheck:
			sawDrop = true
		case AddCheck:
			sawAdd = true
		}
	}
	if !sawDrop || !sawAdd {
		t.Errorf("want the check1→check rename pair, got:\n%s", opSummary(ops))
	}

	// One flagged apply converges; the strict plan is empty after.
	if _, err := Migrate(ctx, conn, s, PlanOptions{AllowDestructive: true}); err != nil {
		t.Fatalf("healing apply: %v", err)
	}
	if ops, err := Plan(ctx, conn, s, PlanOptions{}); err != nil || len(ops) != 0 {
		t.Fatalf("post-heal plan = (%d ops, %v), want empty", len(ops), err)
	}
}
