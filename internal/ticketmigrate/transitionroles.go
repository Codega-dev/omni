// Transition roles filled from the old columns.
//
// WorkflowTransitions.roles supersedes actor_kind, auto_fire and
// plugin_user_id. Rows written before the column existed carry null roles;
// this step gives each one its role list from the row's actor_kind and
// auto_fire. It runs BEFORE the schema change that drops the old columns,
// while they still exist, so no row reaches the drop with a null list.
//
// **invariant:** BackfillTransitionRoles is idempotent and never overwrites
// a non-null list. Sequencing: run while actor_kind and auto_fire still
// exist; the /schema/apply that drops them comes after (see kindbackfill.go
// for the sequencing pattern). A database that predates the roles column
// gets it first (ADD COLUMN IF NOT EXISTS, as kindbackfill.go's pre-step
// does), so a jump straight past the column's introduction still derives
// every list. Against a database past the drop (no old columns on
// workflowtransitions) this is a no-op success.
package ticketmigrate

import (
	"context"
	"encoding/json"
	"fmt"

	"example.com/omni/workflow"
)

// legacyTransitionRoles derives a role list from the superseded actor_kind
// and auto_fire columns: plugin gives [kind:plugin]; human with autoFire
// gives [kind:human, kind:plugin]; anything else gives [kind:human]. It
// lives here (not in the workflow package) because the backfill is its
// only caller — the columns are gone everywhere else.
func legacyTransitionRoles(actorKind string, autoFire bool) []string {
	switch {
	case actorKind == "plugin":
		return []string{workflow.RoleKindPlugin}
	case actorKind == "human" && autoFire:
		return []string{workflow.RoleKindHuman, workflow.RoleKindPlugin}
	default:
		return []string{workflow.RoleKindHuman}
	}
}

// TransitionRolesReport is what BackfillTransitionRoles did (or would do,
// under DryRun).
type TransitionRolesReport struct {
	Filled int64
	DryRun bool
}

func (r TransitionRolesReport) String() string {
	verb := "filled"
	if r.DryRun {
		verb = "would fill"
	}
	if r.Filled == 0 {
		return "transition roles already converged; nothing to do"
	}
	return fmt.Sprintf("%s roles on %d workflow transitions", verb, r.Filled)
}

// BackfillTransitionRoles fills every null roles list from the row's
// actor_kind and auto_fire. The caller owns db.
func BackfillTransitionRoles(ctx context.Context, db ownerDB, opts Options) (TransitionRolesReport, error) {
	rep := TransitionRolesReport{DryRun: opts.DryRun}

	var ready bool
	if err := db.QueryRow(ctx,
		`SELECT to_regclass('workflowtransitions') IS NOT NULL
		    AND (SELECT count(*) FROM information_schema.columns
		          WHERE table_name = 'workflowtransitions'
		            AND column_name IN ('actor_kind', 'auto_fire')) = 2`).Scan(&ready); err != nil {
		return rep, fmt.Errorf("transition roles backfill: probe: %w", err)
	}
	if !ready {
		return rep, nil
	}

	tx, err := db.Begin(ctx)
	if err != nil {
		return rep, fmt.Errorf("transition roles backfill: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	// The schema apply after this step converges the type, nullability and
	// default; here the column only has to exist to hold the derived lists.
	if _, err := tx.Exec(ctx, `ALTER TABLE workflowtransitions ADD COLUMN IF NOT EXISTS roles jsonb`); err != nil {
		return rep, fmt.Errorf("transition roles backfill: add roles column: %w", err)
	}

	rs, err := tx.Query(ctx,
		`SELECT DISTINCT actor_kind, auto_fire FROM workflowtransitions WHERE roles IS NULL`)
	if err != nil {
		return rep, fmt.Errorf("transition roles backfill: list: %w", err)
	}
	type pair struct {
		kind string
		auto bool
	}
	var pairs []pair
	for rs.Next() {
		var p pair
		if err := rs.Scan(&p.kind, &p.auto); err != nil {
			rs.Close()
			return rep, fmt.Errorf("transition roles backfill: scan: %w", err)
		}
		pairs = append(pairs, p)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return rep, fmt.Errorf("transition roles backfill: list: %w", err)
	}
	for _, p := range pairs {
		raw, err := json.Marshal(legacyTransitionRoles(p.kind, p.auto))
		if err != nil {
			return rep, err
		}
		tag, err := tx.Exec(ctx,
			`UPDATE workflowtransitions SET roles = $1::jsonb
			  WHERE roles IS NULL AND actor_kind = $2 AND auto_fire = $3`, string(raw), p.kind, p.auto)
		if err != nil {
			return rep, fmt.Errorf("transition roles backfill: update: %w", err)
		}
		rep.Filled += tag.RowsAffected()
	}
	if opts.DryRun || rep.Filled == 0 {
		return rep, tx.Rollback(ctx)
	}
	if err := tx.Commit(ctx); err != nil {
		return rep, fmt.Errorf("transition roles backfill: commit: %w", err)
	}
	return rep, nil
}
