package main

import (
	"context"
	"fmt"
	"time"

	"example.com/omni/plugin"
)

// Ticket reporting — DECIDED: default-on with a quiet flag. Every linked
// job posts a one-line terminal-state comment (success and failure, with
// the job id) unless enqueued with quiet: true. Rationale: a ticket with
// no comment is ambiguously "not run / retrying / died silently" —
// silence must positively mean not yet terminal. Bulk callers use quiet
// by convention; high-volume ticket types set it as their own default.

// CommentWriter posts a comment to a ticket. The pgClient in production
// implements it through the GraphQL API (best-effort: a comment that
// fails to land is logged, never fails the job); tests use a fake.
type CommentWriter interface {
	PostTicketComment(ctx context.Context, ticketID, body string) error
}

// formatSuccessComment is the one-liner for a linked job that finished.
func formatSuccessComment(job Job) string {
	return fmt.Sprintf("relay: job %s (%s) succeeded", job.ID, job.Handler)
}

// formatFailureComment is the one-liner for a linked job that died or is
// backing off. When there is a next retry, the comment says when — an
// operator reading the ticket knows whether to wait or to intervene.
func formatFailureComment(job Job) string {
	if job.Status == JobDead {
		return fmt.Sprintf("relay: job %s (%s) failed permanently after %d attempt(s): %s",
			job.ID, job.Handler, job.Attempts, truncateErr(job.LastError))
	}
	if job.NextRunAt != nil {
		return fmt.Sprintf("relay: job %s (%s) failed (attempt %d/%d), retrying at %s: %s",
			job.ID, job.Handler, job.Attempts, job.MaxMoves,
			job.NextRunAt.UTC().Format(time.RFC3339), truncateErr(job.LastError))
	}
	return fmt.Sprintf("relay: job %s (%s) failed (attempt %d/%d): %s",
		job.ID, job.Handler, job.Attempts, job.MaxMoves, truncateErr(job.LastError))
}

func truncateErr(s string) string {
	const max = 300
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// maybeReportTerminal posts the terminal-state comment for a linked job:
// success and failure, with the job id; quiet suppresses; unlinked jobs
// report nothing. Silence positively means not yet terminal.
func maybeReportTerminal(ctx context.Context, w CommentWriter, job Job) error {
	if job.Quiet || job.TicketID == "" {
		return nil
	}
	var body string
	switch job.Status {
	case JobDone:
		body = formatSuccessComment(job)
	case JobDead, JobBacking:
		body = formatFailureComment(job)
	default:
		return nil
	}
	return w.PostTicketComment(ctx, job.TicketID, body)
}

// graphQLCommentWriter posts ticket comments through the engine API. The
// plugin identity it authenticates with is attributed as the comment
// author (actor_kind=plugin), never a human.
type graphQLCommentWriter struct {
	p *plugin.Plugin
}

const createTicketCommentMutation = `mutation($t: ID!, $b: String!) {
  createTicketComments(input: {ticketId: $t, body: $b}) {
    id
  }
}`

func (w *graphQLCommentWriter) PostTicketComment(ctx context.Context, ticketID, body string) error {
	var resp struct {
		CreateTicketComments struct {
			ID string `json:"id"`
		} `json:"createTicketComments"`
	}
	return w.p.Mutate(ctx, createTicketCommentMutation, map[string]any{
		"t": ticketID, "b": body,
	}, &resp)
}
