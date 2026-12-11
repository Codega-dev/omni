package inbound

import (
	"context"
	"log"
)

// OwnerFunc hands one routed message to its owner handler: handler names
// the reverse-RPC route (e.g. helpdesk.mail.receive), ticket carries the
// threaded ticket id for replies ("" for new filings).
type OwnerFunc func(ctx context.Context, handler string, msg Message, ticket string, decision Decision) error

// PollConfig is everything one poll tick needs beyond the source.
type PollConfig struct {
	// Own lists our addresses for loop suppression.
	Own []string
	// Allowlist gates senders when non-empty; empty means open mailbox.
	Allowlist []string
	// Known maps seen message-ids to ticket ids for reply threading.
	Known map[string]string
	// Handler is the owner route for this mailbox.
	Handler string
}

// PollOnce fetches unseen mail and routes each message: parse, skip
// rules, thread resolution, owner handoff. Seen advances only on
// owner-ok (or on a recorded skip decision) — a failed handoff leaves
// the message unseen for the next tick, and a poison message that
// cannot parse is marked seen with a log line rather than wedging the
// loop forever.
func PollOnce(ctx context.Context, src Source, cfg PollConfig, owner OwnerFunc) error {
	fetched, err := src.Fetch(ctx)
	if err != nil {
		return err
	}
	var seen []uint32
	for _, f := range fetched {
		msg, err := Parse(f.Raw)
		if err != nil {
			log.Printf("inbound: unparseable message uid %d skipped: %v", f.UID, err)
			seen = append(seen, f.UID)
			continue
		}
		msg.Raw = f.Raw
		if reason := SkipReason(msg, cfg.Own, cfg.Allowlist); reason != "" {
			log.Printf("inbound: message %q skipped: %s", msg.ID, reason)
			seen = append(seen, f.UID)
			continue
		}
		if cfg.Known != nil {
			if _, dup := cfg.Known[msg.ID]; dup {
				seen = append(seen, f.UID)
				continue
			}
		}
		decision, ticket := Route(msg, cfg.Known)
		if err := owner(ctx, cfg.Handler, msg, ticket, decision); err != nil {
			return err
		}
		seen = append(seen, f.UID)
	}
	return src.MarkSeen(ctx, seen)
}
