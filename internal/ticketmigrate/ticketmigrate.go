// Package ticketmigrate converts a pre-restructure Tickets table (the
// fat template-discriminated shape) into the anchor + typed-extension
// shape: `tickets` sheds its kind-specific columns into per-kind
// `_data` extension tables, rows gain a `kind` discriminator, and the
// Requirement/Bug workflow states re-key from their retired templates
// to ticket_kind.
//
// It runs BETWEEN deployments of the schema: against a database whose
// live schema is still the old shape. It creates the extension tables
// itself (idempotent DDL matching what the new schema.dsl wants — the
// subsequent /schema/apply converges any drift, adds the enum checks,
// creates the read views, and drops the moved columns). Everything runs
// in one transaction; DryRun rolls back at the end.
//
// **invariant:** Run is idempotent — conversion is keyed on
// kind = 'ticket' (the freshly-added column's default), so re-running
// converts only rows the previous run didn't reach.
package ticketmigrate

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Options tunes one Run.
type Options struct {
	// DryRun executes the full conversion, reports counts, then rolls
	// the transaction back.
	DryRun bool
}

// Report is what Run did (or would do, under DryRun).
type Report struct {
	Requirements    int64
	Bugs            int64
	Tests           int64
	TemplateTickets int64
	StatesRekeyed   int64
	DryRun          bool
}

func (r Report) String() string {
	verb := "converted"
	if r.DryRun {
		verb = "would convert"
	}
	return fmt.Sprintf("%s %d requirements, %d bugs, %d tests, %d template tickets; re-keyed %d workflow states",
		verb, r.Requirements, r.Bugs, r.Tests, r.TemplateTickets, r.StatesRekeyed)
}

// ddl is the idempotent pre-conversion DDL: the kind discriminator, the
// workflow re-key columns, and the five extension tables. Types mirror
// schema.dsl's ticket blocks; the post-migration /schema/apply is the
// authority that converges any drift (and adds the enum checks).
var ddl = []string{
	`ALTER TABLE tickets ADD COLUMN IF NOT EXISTS kind text NOT NULL DEFAULT 'ticket'`,
	`ALTER TABLE workflowstates ADD COLUMN IF NOT EXISTS ticket_kind text`,
	`ALTER TABLE workflowstates ALTER COLUMN template_id DROP NOT NULL`,
	`CREATE TABLE IF NOT EXISTS templatetickets_data (
		id           uuid PRIMARY KEY REFERENCES tickets(id) ON DELETE CASCADE,
		description  text,
		data         jsonb NOT NULL DEFAULT '{}',
		template_id  uuid REFERENCES tickettemplates(id),
		priority     text NOT NULL DEFAULT 'medium',
		story_points int,
		start_date   timestamptz,
		end_date     timestamptz,
		resolved_at  timestamptz
	)`,
	`CREATE TABLE IF NOT EXISTS requirements_data (
		id       uuid PRIMARY KEY REFERENCES tickets(id) ON DELETE CASCADE,
		origin   text NOT NULL DEFAULT 'authored',
		test_ref text,
		details  text,
		tree     jsonb,
		tests    jsonb
	)`,
	`CREATE TABLE IF NOT EXISTS bugs_data (
		id             uuid PRIMARY KEY REFERENCES tickets(id) ON DELETE CASCADE,
		severity       text,
		requirement_id uuid REFERENCES tickets(id),
		filed_by       text,
		description    text,
		data           jsonb NOT NULL DEFAULT '{}'
	)`,
	`CREATE TABLE IF NOT EXISTS tests_data (
		id          uuid PRIMARY KEY REFERENCES tickets(id) ON DELETE CASCADE,
		test_ref    text NOT NULL,
		state       text NOT NULL DEFAULT 'unknown',
		last_run_at timestamptz
	)`,
}

// templateKinds maps each retired template name to its typed kind value
// and the SQL that fills the kind's extension rows from the old fat
// columns. Every INSERT selects by the freshly-stamped kind and is
// ON CONFLICT DO NOTHING, so re-runs are safe.
// Legacy "Component" template tickets have no typed kind in the current
// schema (components are a denormalized column on requirements, not a
// ticket kind). They are intentionally absent here, so they fall through
// to the generic templatetickets catch-all below rather than being
// stamped into a kind the schema no longer defines.
var templateKinds = []struct {
	template string
	kind     string
	insert   string
}{
	{"Requirement", "requirements",
		`INSERT INTO requirements_data (id, origin, test_ref, details, tree, tests)
		 SELECT id,
		        CASE WHEN data->>'origin' IN ('authored','extracted','inherited')
		             THEN data->>'origin' ELSE 'authored' END,
		        NULLIF(data->>'test_ref', ''),
		        description,
		        data->'tree',
		        data->'tests'
		 FROM tickets WHERE kind = 'requirements'
		 ON CONFLICT (id) DO NOTHING`},
	{"Bug", "bugs",
		`INSERT INTO bugs_data (id, severity, requirement_id, filed_by, description, data)
		 SELECT id,
		        CASE WHEN data->>'severity' IN ('low','medium','high','critical')
		             THEN data->>'severity' END,
		        (NULLIF(data->>'requirement_id', ''))::uuid,
		        NULLIF(data->>'filed_by', ''),
		        description,
		        COALESCE(data, '{}'::jsonb)
		 FROM tickets WHERE kind = 'bugs'
		 ON CONFLICT (id) DO NOTHING`},
	{"Test", "tests",
		`INSERT INTO tests_data (id, test_ref, state, last_run_at)
		 SELECT id,
		        COALESCE(NULLIF(data->>'test_ref', ''), title),
		        CASE WHEN data->>'state' IN ('pass','fail','unknown')
		             THEN data->>'state' ELSE 'unknown' END,
		        (NULLIF(data->>'last_run_at', ''))::timestamptz
		 FROM tickets WHERE kind = 'tests'
		 ON CONFLICT (id) DO NOTHING`},
}

// Run performs the conversion on conn. See the package comment for
// sequencing; the caller owns conn.
func Run(ctx context.Context, conn *pgx.Conn, opts Options) (Report, error) {
	rep := Report{DryRun: opts.DryRun}

	// Preconditions: the old shape must still be present — the fat
	// columns are the data source. (kind may already exist from a prior
	// partial run; that's fine.)
	var hasData bool
	if err := conn.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM information_schema.columns
		  WHERE table_name = 'tickets' AND column_name = 'data')`).Scan(&hasData); err != nil {
		return rep, fmt.Errorf("ticketmigrate: precondition: %w", err)
	}
	if !hasData {
		return rep, fmt.Errorf("ticketmigrate: tickets.data is gone — this database is already past the restructure")
	}

	tx, err := conn.Begin(ctx)
	if err != nil {
		return rep, fmt.Errorf("ticketmigrate: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	for _, stmt := range ddl {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return rep, fmt.Errorf("ticketmigrate: ddl: %w", err)
		}
	}

	// Template ids by name — a template that doesn't exist (partial
	// seed) simply converts zero rows.
	templateIDs := map[string]string{}
	rows, err := tx.Query(ctx,
		`SELECT id, name FROM tickettemplates WHERE name = ANY($1)`,
		[]string{"Requirement", "Bug", "Test"})
	if err != nil {
		return rep, fmt.Errorf("ticketmigrate: templates: %w", err)
	}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return rep, fmt.Errorf("ticketmigrate: templates: %w", err)
		}
		templateIDs[name] = id
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return rep, fmt.Errorf("ticketmigrate: templates: %w", err)
	}

	counts := map[string]*int64{
		"requirements": &rep.Requirements,
		"bugs":         &rep.Bugs, "tests": &rep.Tests,
	}
	for _, tk := range templateKinds {
		tmplID, ok := templateIDs[tk.template]
		if !ok {
			continue
		}
		tag, err := tx.Exec(ctx,
			`UPDATE tickets SET kind = $1 WHERE template_id = $2 AND kind = 'ticket'`,
			tk.kind, tmplID)
		if err != nil {
			return rep, fmt.Errorf("ticketmigrate: stamp %s: %w", tk.kind, err)
		}
		*counts[tk.kind] = tag.RowsAffected()
		if _, err := tx.Exec(ctx, tk.insert); err != nil {
			return rep, fmt.Errorf("ticketmigrate: fill %s: %w", tk.kind, err)
		}
		// The template row survives (history may reference it), but its
		// tickets no longer point at it — kind is their identity now.
		if _, err := tx.Exec(ctx,
			`UPDATE tickets SET template_id = NULL WHERE kind = $1`, tk.kind); err != nil {
			return rep, fmt.Errorf("ticketmigrate: unlink %s: %w", tk.kind, err)
		}
		// Re-key the template's workflow states to the kind. Component
		// and Test have none; the UPDATE is a no-op there.
		tag, err = tx.Exec(ctx,
			`UPDATE workflowstates SET ticket_kind = $1, template_id = NULL WHERE template_id = $2`,
			tk.kind, tmplID)
		if err != nil {
			return rep, fmt.Errorf("ticketmigrate: re-key states %s: %w", tk.kind, err)
		}
		rep.StatesRekeyed += tag.RowsAffected()
	}

	// Everything still generic — templated (Feature, Task, custom) or
	// bare — becomes a TemplateTickets row so no fat-column data is
	// lost when the restructure drops those columns.
	tag, err := tx.Exec(ctx,
		`UPDATE tickets SET kind = 'templatetickets' WHERE kind = 'ticket'`)
	if err != nil {
		return rep, fmt.Errorf("ticketmigrate: stamp templatetickets: %w", err)
	}
	rep.TemplateTickets = tag.RowsAffected()
	if _, err := tx.Exec(ctx,
		`INSERT INTO templatetickets_data
		   (id, description, data, template_id, priority, story_points, start_date, end_date, resolved_at)
		 SELECT id, description, COALESCE(data, '{}'::jsonb), template_id,
		        COALESCE(priority, 'medium'), story_points, start_date, end_date, resolved_at
		 FROM tickets WHERE kind = 'templatetickets'
		 ON CONFLICT (id) DO NOTHING`); err != nil {
		return rep, fmt.Errorf("ticketmigrate: fill templatetickets: %w", err)
	}

	if opts.DryRun {
		return rep, tx.Rollback(ctx)
	}
	if err := tx.Commit(ctx); err != nil {
		return rep, fmt.Errorf("ticketmigrate: commit: %w", err)
	}
	return rep, nil
}
