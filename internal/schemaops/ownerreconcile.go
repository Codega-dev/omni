package schemaops

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
)

// legacyGroupPrefix names a group fragment as it was recorded before
// fragments were named for the owner's handle: `group:<group id>`. It is
// read here only: to backfill the owner columns of a row that has none, and
// to rename a group-owned row still carrying it once its group has a
// handle. Nothing else parses a name for ownership.
const legacyGroupPrefix = "group:"

// OwnerChange is one row the boot reconcile writes: the owner columns set,
// and for a group fragment whose group has a handle, the rename to it.
type OwnerChange struct {
	Name      string // the row's current name
	NewName   string // the name after the change (== Name when not renamed)
	OwnerKind string
	OwnerID   string
}

// PlanOwnerBackfill decides, for every fragment with no owner columns, who
// owns it:
//
//   - core / core-* → core;
//   - group:<uuid> → the group with that id, renamed to the group's handle
//     when handles (group id → handle) has one, and left as is, still
//     refusing applies, when it has none;
//   - anything else → the plugin named for the fragment.
//
// A group fragment that already carries its owner but still holds its
// legacy group:<uuid> name (its group had no handle on an earlier run and
// has set one since) is renamed to the handle the same way.
//
// A rename whose target is already another fragment's name is not made (the
// row is still given its owner). Rows that already carry columns and need
// no rename produce no change, which is what makes the reconcile
// idempotent. Pure: no I/O.
func PlanOwnerBackfill(frags []Fragment, handles map[string]string) []OwnerChange {
	taken := make(map[string]bool, len(frags))
	for _, f := range frags {
		taken[f.Name] = true
	}
	var out []OwnerChange
	for _, f := range frags {
		if f.OwnerKind == OwnerGroup && f.Name == legacyGroupPrefix+f.OwnerID {
			if h := handles[f.OwnerID]; h != "" && !taken[h] {
				taken[h] = true
				out = append(out, OwnerChange{Name: f.Name, NewName: h, OwnerKind: f.OwnerKind, OwnerID: f.OwnerID})
			}
			continue
		}
		if f.OwnerKind != "" {
			continue
		}
		ch := OwnerChange{Name: f.Name, NewName: f.Name}
		switch {
		case IsCoreFragment(f.Name):
			ch.OwnerKind = OwnerCore
		case strings.HasPrefix(f.Name, legacyGroupPrefix) && strings.TrimSpace(strings.TrimPrefix(f.Name, legacyGroupPrefix)) != "":
			gid := strings.TrimSpace(strings.TrimPrefix(f.Name, legacyGroupPrefix))
			ch.OwnerKind, ch.OwnerID = OwnerGroup, gid
			if h := handles[gid]; h != "" && !taken[h] {
				ch.NewName = h
				taken[h] = true
			}
		default:
			ch.OwnerKind, ch.OwnerID = OwnerPlugin, f.Name
		}
		out = append(out, ch)
	}
	return out
}

// ApplyOwnerChanges returns frags with changes applied, for tests and for
// callers that hold the set in memory.
func ApplyOwnerChanges(frags []Fragment, changes []OwnerChange) []Fragment {
	by := make(map[string]OwnerChange, len(changes))
	for _, c := range changes {
		by[c.Name] = c
	}
	out := make([]Fragment, len(frags))
	for i, f := range frags {
		if c, ok := by[f.Name]; ok {
			f.Name, f.OwnerKind, f.OwnerID = c.NewName, c.OwnerKind, c.OwnerID
		}
		out[i] = f
	}
	return out
}

// ReconcileFragmentOwners backfills the owner columns of every fragment row
// that has none, renaming a legacy group fragment to its group's handle.
// Idempotent, and logged per row changed. A database whose Groups table has
// no handle column yet (the schema has not migrated) reads as no handles:
// group fragments get their owner and keep their name until a later run.
func ReconcileFragmentOwners(ctx context.Context, db DB, logger *slog.Logger) ([]OwnerChange, error) {
	frags, err := LoadSchemaFragments(ctx, db)
	if err != nil {
		return nil, err
	}
	handles, err := groupHandles(ctx, db)
	if err != nil {
		return nil, err
	}
	changes := PlanOwnerBackfill(frags, handles)
	for _, c := range changes {
		if _, err := db.Exec(ctx,
			`update schema_fragments set name = $2, owner_kind = $3, owner_id = nullif($4, '') where name = $1`,
			c.Name, c.NewName, c.OwnerKind, c.OwnerID); err != nil {
			return changes, fmt.Errorf("reconcile fragment owner %q: %w", c.Name, err)
		}
		if logger != nil {
			logger.Info("schema fragment owner backfilled",
				"fragment", c.Name, "renamed_to", c.NewName, "owner_kind", c.OwnerKind, "owner_id", c.OwnerID)
		}
	}
	return changes, nil
}

// groupHandles reads group id → handle, or nothing when the Groups table or
// its handle column does not exist yet.
func groupHandles(ctx context.Context, db DB) (map[string]string, error) {
	var has bool
	if err := db.QueryRow(ctx,
		`select exists(select 1 from information_schema.columns
			where table_schema = current_schema() and table_name = 'groups' and column_name = 'handle')`).Scan(&has); err != nil {
		return nil, fmt.Errorf("probe groups.handle: %w", err)
	}
	out := map[string]string{}
	if !has {
		return out, nil
	}
	rows, err := db.Query(ctx, `select id::text, handle from groups where handle is not null and handle <> ''`)
	if err != nil {
		return nil, fmt.Errorf("read group handles: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, h string
		if err := rows.Scan(&id, &h); err != nil {
			return nil, err
		}
		out[id] = h
	}
	return out, rows.Err()
}
