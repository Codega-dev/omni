// The ticket-comment audience backfill (Plan 210).
//
// TicketComments gained audience and audience_group_id: a group-audience
// comment is visible only to members of its audience group (or an
// ancestor). A comment written before the columns existed carries the
// column default (audience = group) and no audience group, which the
// visibility filter would hide from everyone but its author. This moves
// every such comment into its ticket's group — the audience it already
// had, since a comment was always readable by whoever could read its
// ticket. Nothing else moves.
//
// The engine runs it from engine.New, after the schema load has added the
// columns, so a plain reboot converges. Fresh installs and a database
// whose columns do not exist yet skip it.
//
// **invariant:** BackfillCommentAudience is idempotent — it selects only
// group-audience comments with no audience group, so a second run finds
// nothing and a comment given another audience group is never touched.
package ticketmigrate

import (
	"context"
	"fmt"
)

// CommentAudienceReport is what BackfillCommentAudience did (or would do,
// under DryRun).
type CommentAudienceReport struct {
	// Backfilled is the number of comments given their ticket's group.
	Backfilled int64
	DryRun     bool
}

func (r CommentAudienceReport) String() string {
	verb := "backfilled"
	if r.DryRun {
		verb = "would backfill"
	}
	return fmt.Sprintf("%s audience group on %d ticket comments", verb, r.Backfilled)
}

// BackfillCommentAudience stamps audience = group and audience_group_id =
// the ticket's group_id on every comment that has no audience group yet.
// The caller owns db.
func BackfillCommentAudience(ctx context.Context, db ownerDB, opts Options) (CommentAudienceReport, error) {
	rep := CommentAudienceReport{DryRun: opts.DryRun}

	var ready bool
	if err := db.QueryRow(ctx,
		`SELECT to_regclass('ticketcomments') IS NOT NULL
		    AND to_regclass('tickets') IS NOT NULL
		    AND (SELECT count(*) FROM information_schema.columns
		          WHERE table_name = 'ticketcomments'
		            AND column_name IN ('audience', 'audience_group_id')) = 2`).Scan(&ready); err != nil {
		return rep, fmt.Errorf("comment audience backfill: probe: %w", err)
	}
	if !ready {
		return rep, nil
	}

	tx, err := db.Begin(ctx)
	if err != nil {
		return rep, fmt.Errorf("comment audience backfill: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx,
		`UPDATE ticketcomments c
		    SET audience = 'group', audience_group_id = t.group_id
		   FROM tickets t
		  WHERE t.id = c.ticket_id
		    AND c.audience = 'group'
		    AND c.audience_group_id IS NULL`)
	if err != nil {
		return rep, fmt.Errorf("comment audience backfill: update: %w", err)
	}
	rep.Backfilled = tag.RowsAffected()

	if opts.DryRun {
		return rep, tx.Rollback(ctx)
	}
	if err := tx.Commit(ctx); err != nil {
		return rep, fmt.Errorf("comment audience backfill: commit: %w", err)
	}
	return rep, nil
}
