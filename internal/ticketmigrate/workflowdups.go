// Duplicate workflow rows made unique (Plan 273).
//
// WorkflowStates gains @unique(ticket_kind, name) and
// @unique(template_id, name); WorkflowTransitions gains
// @unique(from_state_id, to_state_id, name). A database that already holds
// duplicates would fail the self-migrate that applies them, so this step
// runs BEFORE the schema load and renames every duplicate but the oldest of
// each set to "<name> (duplicate <first 8 characters of its id>)".
//
// It deletes nothing and repoints nothing: every ticket and every
// transition keeps the row it referenced.
//
// **invariant:** RenameDuplicateWorkflowRows is idempotent — once the names
// are unique it finds no set and changes nothing; it is a no-op when the
// tables do not exist yet.
package ticketmigrate

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// DupRow is one workflow row as the duplicate selection sees it.
type DupRow struct {
	ID        string
	Table     string // "workflowstates" or "workflowtransitions"
	Scope     string // the uniqueness scope: kind, template, or from/to pair
	Name      string
	CreatedAt time.Time
}

// DupRename is one row to rename.
type DupRename struct {
	ID      string
	Table   string
	OldName string
	NewName string
}

// DuplicateWorkflowReport is what RenameDuplicateWorkflowRows did (or would
// do, under DryRun).
type DuplicateWorkflowReport struct {
	Renamed []DupRename
	DryRun  bool
}

func (r DuplicateWorkflowReport) String() string {
	verb := "renamed"
	if r.DryRun {
		verb = "would rename"
	}
	if len(r.Renamed) == 0 {
		return "no duplicate workflow rows; nothing to do"
	}
	return fmt.Sprintf("%s %d duplicate workflow rows", verb, len(r.Renamed))
}

// planDuplicateRenames is the pure selection: within each (table, scope,
// name) set it keeps the oldest row (created_at, then id) and renames every
// other one.
func planDuplicateRenames(rows []DupRow) []DupRename {
	type key struct{ table, scope, name string }
	sets := map[key][]DupRow{}
	for _, r := range rows {
		k := key{r.Table, r.Scope, r.Name}
		sets[k] = append(sets[k], r)
	}
	var out []DupRename
	for _, set := range sets {
		if len(set) < 2 {
			continue
		}
		sort.Slice(set, func(i, j int) bool {
			if !set[i].CreatedAt.Equal(set[j].CreatedAt) {
				return set[i].CreatedAt.Before(set[j].CreatedAt)
			}
			return set[i].ID < set[j].ID
		})
		for _, r := range set[1:] {
			prefix := r.ID
			if len(prefix) > 8 {
				prefix = prefix[:8]
			}
			out = append(out, DupRename{
				ID: r.ID, Table: r.Table, OldName: r.Name,
				NewName: fmt.Sprintf("%s (duplicate %s)", r.Name, prefix),
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Table != out[j].Table {
			return out[i].Table < out[j].Table
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// RenameDuplicateWorkflowRows renames duplicate workflow states and
// transitions in place. logf, when non-nil, receives one line per renamed
// row. The caller owns db.
func RenameDuplicateWorkflowRows(ctx context.Context, db ownerDB, opts Options, logf func(format string, args ...any)) (DuplicateWorkflowReport, error) {
	rep := DuplicateWorkflowReport{DryRun: opts.DryRun}

	tx, err := db.Begin(ctx)
	if err != nil {
		return rep, fmt.Errorf("workflow duplicate rename: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	var rows []DupRow
	scan := func(table, query string) error {
		var present bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&present); err != nil {
			return fmt.Errorf("probe %s: %w", table, err)
		}
		if !present {
			return nil
		}
		rs, err := tx.Query(ctx, query)
		if err != nil {
			return fmt.Errorf("list %s: %w", table, err)
		}
		defer rs.Close()
		for rs.Next() {
			r := DupRow{Table: table}
			if err := rs.Scan(&r.ID, &r.Scope, &r.Name, &r.CreatedAt); err != nil {
				return fmt.Errorf("scan %s: %w", table, err)
			}
			rows = append(rows, r)
		}
		return rs.Err()
	}
	if err := scan("workflowstates",
		`SELECT id::text, CASE WHEN ticket_kind IS NOT NULL THEN 'kind:' || ticket_kind ELSE 'template:' || template_id::text END,
		        name, created_at FROM workflowstates`); err != nil {
		return rep, fmt.Errorf("workflow duplicate rename: %w", err)
	}
	if err := scan("workflowtransitions",
		`SELECT id::text, from_state_id::text || '>' || to_state_id::text, name, created_at FROM workflowtransitions`); err != nil {
		return rep, fmt.Errorf("workflow duplicate rename: %w", err)
	}

	rep.Renamed = planDuplicateRenames(rows)
	for _, r := range rep.Renamed {
		if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET name = $1 WHERE id = $2::uuid`, r.Table), r.NewName, r.ID); err != nil {
			return rep, fmt.Errorf("workflow duplicate rename: rename %s %s: %w", r.Table, r.ID, err)
		}
		if logf != nil {
			logf("workflow duplicate rename: %s %s %q -> %q", r.Table, r.ID, r.OldName, r.NewName)
		}
	}
	if opts.DryRun || len(rep.Renamed) == 0 {
		return rep, tx.Rollback(ctx)
	}
	if err := tx.Commit(ctx); err != nil {
		return rep, fmt.Errorf("workflow duplicate rename: commit: %w", err)
	}
	return rep, nil
}
