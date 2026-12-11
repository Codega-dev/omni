package ticketmigrate

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// BugColumnsReport is what BackfillBugColumns did (or would do, under DryRun).
type BugColumnsReport struct {
	Component int64
	Repo      int64
	FilePath  int64
	Source    int64
	// UnmappedSource counts bugs whose side-channel source is a value no
	// current fixer family recognises. They stay NULL — invisible to the fix
	// worker — so this is reported rather than hidden in a success count.
	UnmappedSource int64
	DryRun         bool
}

func (r BugColumnsReport) String() string {
	s := fmt.Sprintf("component=%d repo=%d file_path=%d source=%d", r.Component, r.Repo, r.FilePath, r.Source)
	if r.UnmappedSource > 0 {
		s += fmt.Sprintf(" (%d bug(s) have a source no fixer family recognises and stay unrouted)", r.UnmappedSource)
	}
	return s
}

// BackfillBugColumns lifts a bug's component, repo, and file location out of the
// `data` side-channel into the typed columns that now hold them.
//
// Those three are the contract garnish resolves a badge from, so leaving old
// rows behind is not a cosmetic gap: every bug filed before the columns existed
// would arrive with an empty component and silently badge nothing, which from a
// reviewer's chair is the entire open queue vanishing.
//
// The old keys are left in `data` rather than deleted. The read paths prefer the
// column and fall back, so a half-migrated database is consistent either way,
// and a rollback to a build that only reads `data` still works. Dropping the
// keys is a later, separate step once no such build is deployed.
//
// Idempotent: it only fills columns that are still null, so re-running is a
// no-op and a rerun after a partial failure resumes.
func BackfillBugColumns(ctx context.Context, conn *pgx.Conn, opts Options) (BugColumnsReport, error) {
	rep := BugColumnsReport{DryRun: opts.DryRun}

	// The columns must exist — /schema/apply adds them. Running this first would
	// otherwise fail per-statement with a confusing "column does not exist".
	for _, col := range []string{"component", "repo", "file_path", "source"} {
		var ok bool
		if err := conn.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM information_schema.columns
			   WHERE table_name = 'bugs_data' AND column_name = $1)`, col).Scan(&ok); err != nil {
			return rep, fmt.Errorf("checking for bugs_data.%s: %w", col, err)
		}
		if !ok {
			return rep, fmt.Errorf("bugs_data has no %s column yet — POST the new schema.dsl to /schema/apply first, then run this", col)
		}
	}

	tx, err := conn.Begin(ctx)
	if err != nil {
		return rep, err
	}
	defer tx.Rollback(ctx)

	// data->>'path' becomes file_path: the anchor already owns `path` for the
	// ltree position, so the column could not reuse the name.
	for _, m := range []struct {
		column, key string
		count       *int64
	}{
		{"component", "component", &rep.Component},
		{"repo", "repo", &rep.Repo},
		{"file_path", "path", &rep.FilePath},
	} {
		tag, err := tx.Exec(ctx, fmt.Sprintf(
			`UPDATE bugs_data SET %s = data->>'%s'
			  WHERE %s IS NULL AND data->>'%s' IS NOT NULL AND data->>'%s' <> ''`,
			m.column, m.key, m.column, m.key, m.key))
		if err != nil {
			return rep, fmt.Errorf("backfilling bugs_data.%s from data->>'%s': %w", m.column, m.key, err)
		}
		*m.count = tag.RowsAffected()
	}

	// source is the one the fix worker ROUTES on, so a bug that kept it in the
	// side-channel is not merely missing metadata — it is invisible to the
	// worker, which from a person's chair reads as the AI ignoring their bug.
	//
	// It gets its own statement because it is the only one whose vocabulary
	// CHANGED: the family filed as "pagecheck" was renamed "visual" when the
	// visual fixer stopped being pagecheck-specific, and the column's enum
	// constraint rejects the old spelling. A row is mapped, not skipped —
	// skipping would leave exactly the invisible-bug state this fixes. Any
	// other unrecognised value is left NULL for a person to look at, because
	// guessing a fixer family picks who edits the code.
	tag, err := tx.Exec(ctx,
		`UPDATE bugs_data
		    SET source = CASE data->>'source' WHEN 'pagecheck' THEN 'visual' ELSE data->>'source' END
		  WHERE source IS NULL
		    AND data->>'source' IS NOT NULL
		    AND (CASE data->>'source' WHEN 'pagecheck' THEN 'visual' ELSE data->>'source' END)
		        IN ('conformance','visual','runtime','human','coverage')`)
	if err != nil {
		return rep, fmt.Errorf("backfilling bugs_data.source from data->>'source': %w", err)
	}
	rep.Source = tag.RowsAffected()

	var unmapped int64
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM bugs_data
		  WHERE source IS NULL AND coalesce(data->>'source','') <> ''`).Scan(&unmapped); err != nil {
		return rep, fmt.Errorf("counting unmapped bug sources: %w", err)
	}
	rep.UnmappedSource = unmapped

	if opts.DryRun {
		return rep, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return rep, fmt.Errorf("committing the bug-column backfill: %w", err)
	}
	return rep, nil
}
