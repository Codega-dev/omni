//go:build integration

// Shipped-schema convergence: the repository's own schema/ directory,
// booted onto a fresh database, must plan to nothing on the next pass.
// It needs a live Postgres (see selfmigrate_integration_test.go):
//
//	go test -tags integration ./cmd/omni/ -run TestIntegration_ShippedSchema
package main

import (
	"context"
	"testing"

	"example.com/omni/gen/migration"
	"example.com/omni/gen/parser"
	"example.com/omni/internal/schemaops"
)

// shippedSchemaDir is the repository's schema/ directory, seen from
// this package.
const shippedSchemaDir = "../../schema"

// TestIntegration_ShippedSchemaConverges boots the shipped schema onto
// a fresh database, then plans the recorded DSL again: the plan must be
// non-destructive and NoOp — zero steps, since a rename row appears only
// when it would change rows. A default or a check that compares unequal
// with what Postgres stores shows up here as a step on every boot — and
// a check as a destructive one.
func TestIntegration_ShippedSchemaConverges(t *testing.T) {
	ctx := context.Background()
	pool := selfMigratePool(t)
	bootCfg := testBootConfig(t, "", "")

	parsed, err := parser.ParseDir(shippedSchemaDir)
	if err != nil {
		t.Fatalf("parse %s: %v", shippedSchemaDir, err)
	}
	for _, ext := range migration.RequiredExtensions(parsed) {
		var available bool
		if err := pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM pg_available_extensions WHERE name=$1)`, ext).Scan(&available); err != nil {
			t.Fatalf("check extension %s: %v", ext, err)
		}
		if !available {
			t.Skipf("Postgres on this box lacks extension %s, which the shipped schema needs", ext)
		}
	}

	if _, err := loadSchemaIR(ctx, pool, shippedSchemaDir, testLogger(), false, bootCfg); err != nil {
		t.Fatalf("boot the shipped schema: %v", err)
	}
	dsl, ok, err := schemaops.LatestSchemaDSL(ctx, pool)
	if err != nil {
		t.Fatalf("read recorded schema: %v", err)
	}
	if !ok {
		t.Fatal("no schema version recorded after boot")
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	res, err := schemaops.Plan(ctx, conn.Conn(), dsl)
	if err != nil {
		t.Fatalf("plan after boot: %v", err)
	}
	if res.Destructive {
		t.Error("second plan of the shipped schema is destructive — a boot without --allow-destructive would refuse it every time")
	}
	if len(res.Steps) != 0 {
		t.Errorf("second plan of the shipped schema holds %d steps, want 0 (a converged plan is NoOp, zero-row renames omitted)", len(res.Steps))
	}
	if !res.NoOp {
		t.Error("second plan of the shipped schema is not NoOp, want NoOp")
	}
}
