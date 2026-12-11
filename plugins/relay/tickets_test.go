package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Ticket comment contract: terminal states post one-liners with job ids;
// quiet suppresses; failure comments include the next-retry time when
// there is one. Silence positively means not yet terminal.
func TestTerminalCommentContract(t *testing.T) {
	ctx := context.Background()
	next := time.Now().UTC().Add(2 * time.Minute).Truncate(time.Second)
	ticket := "123e4567-e89b-12d3-a456-426614174000"

	cases := []struct {
		name       string
		job        Job
		wantPosts  int
		wantSubstr []string
	}{
		{
			"success posts with job id",
			Job{ID: "j1", Handler: "billing.dunning.retry", Status: JobDone, TicketID: ticket},
			1, []string{"j1", "billing.dunning.retry", "succeeded"},
		},
		{
			"permanent failure posts attempts and error",
			Job{ID: "j2", Handler: "h", Status: JobDead, Attempts: 3, MaxMoves: 3, LastError: "refused", TicketID: ticket},
			1, []string{"j2", "permanently", "3 attempt", "refused"},
		},
		{
			"backing-off failure posts next retry",
			Job{ID: "j3", Handler: "h", Status: JobBacking, Attempts: 1, MaxMoves: 5, LastError: "timeout", NextRunAt: &next, TicketID: ticket},
			1, []string{"j3", "retrying", next.UTC().Format(time.RFC3339), "timeout"},
		},
		{
			"quiet suppresses success",
			Job{ID: "j4", Handler: "h", Status: JobDone, TicketID: ticket, Quiet: true},
			0, nil,
		},
		{
			"quiet suppresses failure",
			Job{ID: "j5", Handler: "h", Status: JobDead, Attempts: 1, TicketID: ticket, Quiet: true},
			0, nil,
		},
		{
			"unlinked jobs report nothing",
			Job{ID: "j6", Handler: "h", Status: JobDone},
			0, nil,
		},
		{
			"non-terminal states stay silent",
			Job{ID: "j7", Handler: "h", Status: JobClaimed, TicketID: ticket},
			0, nil,
		},
		{
			"queued stays silent",
			Job{ID: "j8", Handler: "h", Status: JobQueued, TicketID: ticket},
			0, nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			comments := &fakeComments{}
			if err := maybeReportTerminal(ctx, comments, tc.job); err != nil {
				t.Fatalf("report: %v", err)
			}
			bodies := comments.bodies()
			if len(bodies) != tc.wantPosts {
				t.Fatalf("posts = %d, want %d (%v)", len(bodies), tc.wantPosts, bodies)
			}
			for _, sub := range tc.wantSubstr {
				if !strings.Contains(bodies[0], sub) {
					t.Errorf("comment %q missing %q", bodies[0], sub)
				}
			}
		})
	}
}

// The comment write is best-effort: a failing writer is surfaced for
// logging, never fails the job.
func TestCommentWriterErrorSurfaces(t *testing.T) {
	comments := &fakeComments{err: context.DeadlineExceeded}
	job := Job{ID: "j", Handler: "h", Status: JobDone, TicketID: "123e4567-e89b-12d3-a456-426614174000"}
	if err := maybeReportTerminal(context.Background(), comments, job); err == nil {
		t.Fatal("want the writer error back for logging, got nil")
	}
}

// Event rules: v1 subscribes to engine table events only. Ephemeral/
// custom types are rejected at parse time, and derived keys converge
// redeliveries onto one job.
func TestParseEventRules(t *testing.T) {
	t.Run("empty means no subscriptions", func(t *testing.T) {
		rules, err := parseEventRules("")
		if err != nil || len(rules) != 0 {
			t.Fatalf("rules = %v err = %v", rules, err)
		}
	})
	t.Run("table rule parses", func(t *testing.T) {
		rules, err := parseEventRules(`[{"field": "ticketsEvents", "event_types": ["tickets.updated"], "handler": "billing.dunning.followup"}]`)
		if err != nil || len(rules) != 1 || rules[0].Field != "ticketsEvents" {
			t.Fatalf("rules = %v err = %v", rules, err)
		}
	})
	t.Run("ephemeral bulk field rejected", func(t *testing.T) {
		if _, err := parseEventRules(`[{"field": "events", "event_types": ["custom.thing"], "handler": "h"}]`); err == nil {
			t.Fatal("ephemeral event rule accepted; custom types are v2")
		}
	})
	t.Run("missing handler rejected", func(t *testing.T) {
		if _, err := parseEventRules(`[{"field": "ticketsEvents", "event_types": ["tickets.updated"]}]`); err == nil {
			t.Fatal("handler-less rule accepted")
		}
	})
}
