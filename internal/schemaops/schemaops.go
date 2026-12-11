// Package schemaops is the in-process schema plan/apply core. It turns DSL
// bytes into a migration plan (Plan) or applies it to a live database
// (Apply), reusing gen/migration. Unlike devops it takes DSL as bytes and an
// open connection — no disk, no DATABASE_URL env — so the running server can
// expose plan/apply over HTTP against its DDL pool.
//
// **invariant:** Plan executes nothing (read-only: introspect + diff). Apply
// runs DDL inside migration.Migrate's single transaction; extensions and
// series DDL run as idempotent statements around it.
package schemaops

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/migration"
	"example.com/omni/gen/parser"
)

// Step is one op a plan would run or an apply ran.
type Step struct {
	Description string `json:"description"`
	SQL         string `json:"sql"`
	Destructive bool   `json:"destructive"`
	// Standing marks an op emitted on every plan that changes nothing
	// once its rows have converged (a row rename; see
	// migration.RenameRows.Standing).
	Standing bool `json:"standing,omitempty"`
	// Rows is how many rows a standing step changes, counted in plan
	// order before it ran. Set only when the op arrived counted with Rows
	// greater than 0; omitted otherwise.
	Rows int64 `json:"rows,omitempty"`
}

// Result is the output of Plan or Apply: the ordered steps, whether any is
// destructive, whether it's a no-op, and the parsed IR (for the caller to
// reload its engine without re-parsing). IR is not serialised.
type Result struct {
	Steps       []Step `json:"steps"`
	Destructive bool   `json:"destructive"`
	// NoOp means there is no step to report. A standing row rename that
	// would change no row is not a step in a Plan or Apply result, so a
	// converged schema with a rename block is NoOp.
	NoOp bool      `json:"noOp"`
	IR   ir.Schema `json:"-"`
}

// Parse turns DSL bytes into a validated ir.Schema. Exposed so callers can
// validate without a database.
func Parse(dsl []byte) (ir.Schema, error) {
	return parser.Parse("schema.dsl", dsl)
}

// Plan computes the migration the DSL would require against the live schema
// on conn. Read-only: it delegates to migration.Plan, which introspects,
// diffs and counts row renames but executes nothing — safe to call against
// any database. Destructive ops are returned, not refused (Apply is the one
// that gates on the caller's allowDestructive).
func Plan(ctx context.Context, conn *pgx.Conn, dsl []byte) (Result, error) {
	s, err := Parse(dsl)
	if err != nil {
		return Result{}, fmt.Errorf("parse: %w", err)
	}
	ops, err := migration.Plan(ctx, conn, s, migration.PlanOptions{AllowDestructive: true})
	if err != nil {
		return Result{IR: s}, err
	}
	return resultFromOps(s, ops), nil
}

// Apply runs the migration the DSL requires against conn: install required
// extensions, apply the DDL (one transaction inside Migrate), then the
// series/hypertable DDL. Returns the applied steps + the parsed IR. A
// destructive op aborts unless allowDestructive — the error satisfies
// migration.IsDestructiveError.
func Apply(ctx context.Context, conn *pgx.Conn, dsl []byte, allowDestructive bool) (Result, error) {
	s, err := Parse(dsl)
	if err != nil {
		return Result{}, fmt.Errorf("parse: %w", err)
	}
	if err := ensureExtensions(ctx, conn, s); err != nil {
		return Result{IR: s}, err
	}
	// Ticket read views select their kind's columns, so a view blocks any
	// column drop the plan asks for. Drop them up front — nothing depends
	// on them and applyTicketDDL recreates every one afterwards.
	if sql := migration.DropTicketViewsSQL(s); sql != "" {
		if _, err := conn.Exec(ctx, sql); err != nil {
			return Result{IR: s}, fmt.Errorf("drop ticket views: %w", err)
		}
	}
	ops, err := migration.Migrate(ctx, conn, s, migration.PlanOptions{AllowDestructive: allowDestructive})
	if err != nil {
		return Result{IR: s}, err
	}
	if err := applySeriesDDL(ctx, conn, s); err != nil {
		return Result{IR: s}, err
	}
	if err := applyTicketDDL(ctx, conn, s); err != nil {
		return Result{IR: s}, err
	}
	return resultFromOps(s, ops), nil
}

func resultFromOps(s ir.Schema, ops []migration.Op) Result {
	res := Result{IR: s, NoOp: len(ops) == 0}
	for _, op := range ops {
		if op.Destructive() {
			res.Destructive = true
		}
		standing, _ := op.(interface{ Standing() bool })
		step := Step{
			Description: op.Description(),
			SQL:         op.SQL(),
			Destructive: op.Destructive(),
			Standing:    standing != nil && standing.Standing(),
		}
		if rr, ok := op.(migration.RenameRows); ok && rr.Counted && rr.Rows > 0 {
			step.Rows = rr.Rows
		}
		res.Steps = append(res.Steps, step)
	}
	return res
}

// Changes returns the steps that are not standing: what the plan
// changes on a database whose standing rows have already converged.
func (r Result) Changes() []Step {
	var out []Step
	for _, s := range r.Steps {
		if !s.Standing {
			out = append(out, s)
		}
	}
	return out
}

// ensureExtensions installs the Postgres extensions the schema needs (ltree,
// vector, timescaledb…) before the migrator runs. CREATE EXTENSION IF NOT
// EXISTS is idempotent; the extension names come from a controlled allow-list
// in gen/migration, so they're safe to interpolate.
func ensureExtensions(ctx context.Context, conn *pgx.Conn, s ir.Schema) error {
	for _, ext := range migration.RequiredExtensions(s) {
		if _, err := conn.Exec(ctx, "create extension if not exists "+ext); err != nil {
			return fmt.Errorf("ensure extension %s: %w", ext, err)
		}
	}
	return nil
}

// applySeriesDDL turns series tables into TimescaleDB hypertables + retention
// policies. No-op when the schema has no series; each statement is idempotent.
func applySeriesDDL(ctx context.Context, conn *pgx.Conn, s ir.Schema) error {
	sql := migration.GenerateSeriesDDL(s)
	if sql == "" {
		return nil
	}
	if _, err := conn.Exec(ctx, sql); err != nil {
		return fmt.Errorf("series DDL: %w", err)
	}
	return nil
}

// applyTicketDDL (re)creates each ticket kind's anchor⋈extension read
// view. No-op when the schema has no ticket blocks; the script is
// idempotent (DROP VIEW IF EXISTS + CREATE VIEW).
func applyTicketDDL(ctx context.Context, conn *pgx.Conn, s ir.Schema) error {
	sql := migration.GenerateTicketViewDDL(s)
	if sql == "" {
		return nil
	}
	if _, err := conn.Exec(ctx, sql); err != nil {
		return fmt.Errorf("ticket view DDL: %w", err)
	}
	return nil
}
