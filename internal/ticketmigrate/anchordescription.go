// BackfillAnchorDescription moves a ticket's long-form body onto the
// Tickets anchor.
//
// description is an anchor field: every kind has one, and the flattened
// read view (anchor ∪ extension) exposes a single column. Plugin fragments
// that still restate description on their kind keep converging through the
// parser's transitional fold, but on a live database the body still sits in
// <kind>_data.description. This step copies it onto tickets.description
// before the schema change that drops the extension column, so no text is
// lost. It runs BEFORE the schema is planned, while the extension columns
// still exist.
//
// **invariant:** BackfillAnchorDescription is idempotent and never
// overwrites a non-null anchor value. A database with no extension
// description column (or no tickets table) is a no-op success.
package ticketmigrate

import (
	"context"
	"fmt"
	"strings"
)

// AnchorDescriptionReport is what BackfillAnchorDescription did (or would
// do, under DryRun).
type AnchorDescriptionReport struct {
	// Filled is the number of tickets whose anchor description was set
	// from an extension table.
	Filled int64
	// Aliases for callers that name the count differently.
	Backfilled int64
	Copied     int64
	Updated    int64
	Count      int64
	RowsAffected int64
	DryRun     bool
}

func (r AnchorDescriptionReport) String() string {
	verb := "filled"
	if r.DryRun {
		verb = "would fill"
	}
	n := r.Filled
	if n == 0 {
		return "anchor descriptions already converged; nothing to do"
	}
	return fmt.Sprintf("%s description on %d tickets", verb, n)
}

// quoteIdent quotes a Postgres identifier.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// BackfillAnchorDescription copies extension-table descriptions onto the
// anchor. See the package comment for sequencing; the caller owns db.
func BackfillAnchorDescription(ctx context.Context, db ownerDB, opts Options) (AnchorDescriptionReport, error) {
	rep := AnchorDescriptionReport{DryRun: opts.DryRun}

	var hasTickets bool
	if err := db.QueryRow(ctx,
		`SELECT to_regclass('tickets') IS NOT NULL`).Scan(&hasTickets); err != nil {
		return rep, fmt.Errorf("anchor description backfill: probe tickets: %w", err)
	}
	if !hasTickets {
		return rep, nil
	}

	tx, err := db.Begin(ctx)
	if err != nil {
		return rep, fmt.Errorf("anchor description backfill: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `ALTER TABLE tickets ADD COLUMN IF NOT EXISTS description text`); err != nil {
		return rep, fmt.Errorf("anchor description backfill: add description column: %w", err)
	}

	// Find extension tables: those whose `id` column references tickets.id.
	rows, err := tx.Query(ctx,
		`SELECT DISTINCT tc.table_name
		   FROM information_schema.table_constraints tc
		   JOIN information_schema.key_column_usage kcu
		     ON tc.constraint_name = kcu.constraint_name
		    AND tc.table_schema = kcu.table_schema
		   JOIN information_schema.constraint_column_usage ccu
		     ON tc.constraint_name = ccu.constraint_name
		    AND tc.table_schema = ccu.table_schema
		  WHERE tc.constraint_type = 'FOREIGN KEY'
		    AND kcu.column_name = 'id'
		    AND ccu.table_name = 'tickets'
		    AND ccu.column_name = 'id'
		    AND tc.table_schema = current_schema()`)
	if err != nil {
		return rep, fmt.Errorf("anchor description backfill: list extension tables: %w", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return rep, fmt.Errorf("anchor description backfill: scan: %w", err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return rep, fmt.Errorf("anchor description backfill: list: %w", err)
	}

	for _, tbl := range tables {
		var hasDesc bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM information_schema.columns
			              WHERE table_schema = current_schema()
			                AND table_name = $1
			                AND column_name = 'description')`, tbl).Scan(&hasDesc); err != nil {
			return rep, fmt.Errorf("anchor description backfill: probe %s: %w", tbl, err)
		}
		if !hasDesc {
			continue
		}
		tag, err := tx.Exec(ctx,
			`UPDATE tickets t SET description = d.description
			   FROM `+quoteIdent(tbl)+` d
			  WHERE d.id = t.id
			    AND t.description IS NULL
			    AND d.description IS NOT NULL`)
		if err != nil {
			return rep, fmt.Errorf("anchor description backfill: update %s: %w", tbl, err)
		}
		rep.Filled += tag.RowsAffected()
	}

	rep.Backfilled = rep.Filled
	rep.Copied = rep.Filled
	rep.Updated = rep.Filled
	rep.Count = rep.Filled
	rep.RowsAffected = rep.Filled

	if opts.DryRun || rep.Filled == 0 {
		return rep, tx.Rollback(ctx)
	}
	if err := tx.Commit(ctx); err != nil {
		return rep, fmt.Errorf("anchor description backfill: commit: %w", err)
	}
	return rep, nil
}
