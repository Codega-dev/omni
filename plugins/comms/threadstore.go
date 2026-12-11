package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"example.com/omni/plugin"
)

// gql is the slice of *plugin.Client the thread store needs; tests
// substitute an in-memory fake so nothing here needs a server.
type gql interface {
	Execute(ctx context.Context, query string, vars map[string]any) (json.RawMessage, error)
}

var _ gql = (*plugin.Client)(nil)

// mailbox is one converged CommMailboxes row worth polling.
type mailbox struct {
	address    string
	handler    string
	groupID    string
	ticketKind string
}

// convergeMailbox ensures the inbox row by natural key (address) through
// the public API and is safe to re-run. The owner handler is optional;
// when given it must match an existing row. A missing schema reads as
// needs-schema downstream — converge returns a deferrable error and the
// loop stays dormant instead of crash-looping.
func convergeMailbox(ctx context.Context, client gql, address, handler, groupID, ticketKind string) (mailbox, error) {
	address = strings.TrimSpace(address)
	handler = strings.TrimSpace(handler)
	groupID = strings.TrimSpace(groupID)
	ticketKind = strings.TrimSpace(ticketKind)
	if address == "" {
		return mailbox{}, fmt.Errorf("mailbox address is required")
	}
	var found struct {
		CommMailboxes []struct {
			ID         string `json:"id"`
			Handler    string `json:"handler"`
			GroupID    string `json:"groupId"`
			TicketKind string `json:"ticketKind"`
		} `json:"commMailboxes"`
	}
	raw, err := client.Execute(ctx,
		`query($a: String!) { commMailboxes(filter: {address: {_eq: $a}}) { id handler groupId ticketKind } }`,
		map[string]any{"a": address})
	if err != nil {
		return mailbox{}, fmt.Errorf("converge mailbox: %w", err)
	}
	if err := json.Unmarshal([]byte(raw), &found); err != nil {
		return mailbox{}, fmt.Errorf("converge mailbox: decode: %w", err)
	}
	if len(found.CommMailboxes) > 0 {
		row := found.CommMailboxes[0]
		if handler != "" && row.Handler != "" && !strings.EqualFold(row.Handler, handler) {
			return mailbox{}, fmt.Errorf("converge mailbox: %q is routed to %q, not %q — fix the row or the handler",
				address, row.Handler, handler)
		}
		// The row is the operator's source of truth once it exists;
		// settings only fill what it leaves empty.
		in := map[string]any{}
		if row.Handler == "" && handler != "" {
			in["handler"] = handler
		}
		if row.GroupID == "" && groupID != "" {
			in["groupId"] = groupID
		}
		if row.TicketKind == "" && ticketKind != "" {
			in["ticketKind"] = ticketKind
		}
		if len(in) > 0 {
			if _, err := client.Execute(ctx,
				`mutation($id: UUID!, $in: CommMailboxesUpdateInput!) { updateCommMailboxes(id: $id, input: $in) { id } }`,
				map[string]any{"id": row.ID, "in": in}); err != nil {
				return mailbox{}, fmt.Errorf("converge mailbox: update: %w", err)
			}
		}
		return mailbox{
			address:    address,
			handler:    firstNonEmpty(row.Handler, handler),
			groupID:    firstNonEmpty(row.GroupID, groupID),
			ticketKind: firstNonEmpty(row.TicketKind, ticketKind),
		}, nil
	}
	in := map[string]any{"address": address}
	if handler != "" {
		in["handler"] = handler
	}
	if groupID != "" {
		in["groupId"] = groupID
	}
	if ticketKind != "" {
		in["ticketKind"] = ticketKind
	}
	if _, err := client.Execute(ctx,
		`mutation($in: CommMailboxesCreateInput!) { createCommMailboxes(input: $in) { id } }`,
		map[string]any{"in": in}); err != nil {
		return mailbox{}, fmt.Errorf("converge mailbox: create: %w", err)
	}
	log.Printf("comms plugin: converged mailbox %q -> %s", address, firstNonEmpty(handler, "(no handler)"))
	return mailbox{address: address, handler: handler, groupID: groupID, ticketKind: ticketKind}, nil
}

// knownMsg is one thread-store row as threading needs it.
type knownMsg struct {
	ID        string
	TicketID  string
	CommentID string
	Mailbox   string
}

// loadKnown reads the thread store keyed by message-id. Tolerant by
// design — the poll loop treats unreadable as empty (all mail files
// new; Seen flags still guard redelivery).
func loadKnown(ctx context.Context, client gql) (map[string]knownMsg, error) {
	raw, err := client.Execute(ctx,
		`query { commMessages { id messageId mailbox ticketId commentId } }`, nil)
	if err != nil {
		return nil, err
	}
	var res struct {
		CommMessages []struct {
			ID        string `json:"id"`
			MessageID string `json:"messageId"`
			Mailbox   string `json:"mailbox"`
			TicketID  string `json:"ticketId"`
			CommentID string `json:"commentId"`
		} `json:"commMessages"`
	}
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		return nil, fmt.Errorf("thread store: decode: %w", err)
	}
	out := make(map[string]knownMsg, len(res.CommMessages))
	for _, row := range res.CommMessages {
		if row.MessageID != "" {
			out[row.MessageID] = knownMsg{ID: row.ID, TicketID: row.TicketID, CommentID: row.CommentID, Mailbox: row.Mailbox}
		}
	}
	return out, nil
}

// ticketIDs projects the known map onto message-id → ticket id, the
// shape inbound.Route threads with (rows with no ticket never thread).
func ticketIDs(known map[string]knownMsg) map[string]string {
	out := make(map[string]string, len(known))
	for id, k := range known {
		if k.TicketID != "" {
			out[id] = k.TicketID
		}
	}
	return out
}

// msgRecord is one CommMessages row to append. Empty fields are left
// out of the insert so nullable columns stay null.
type msgRecord struct {
	MessageID      string
	Mailbox        string
	Direction      string
	TicketID       string
	CommentID      string
	ContactID      string
	FromAddress    string
	Subject        string
	InReplyTo      string
	AuthVerdict    string
	Status         string
	Error          string
	RawFileID      string
	NotificationID string
}

func (r msgRecord) input() map[string]any {
	in := map[string]any{"messageId": r.MessageID, "direction": r.Direction}
	for k, v := range map[string]string{
		"mailbox": r.Mailbox, "ticketId": r.TicketID, "commentId": r.CommentID,
		"contactId": r.ContactID, "fromAddress": r.FromAddress, "subject": r.Subject,
		"inReplyTo": r.InReplyTo, "authVerdict": r.AuthVerdict, "status": r.Status,
		"error": r.Error, "rawFileId": r.RawFileID, "notificationId": r.NotificationID,
	} {
		if v != "" {
			in[k] = v
		}
	}
	return in
}

// recordMessage appends one thread-store row and returns its id. A
// duplicate message-id (owner retried after we recorded) reads as
// success with an empty id: the Seen flag already advanced, so a lost
// row only costs future threading, never mail.
func recordMessage(ctx context.Context, client gql, r msgRecord) (string, error) {
	raw, err := client.Execute(ctx,
		`mutation($in: CommMessagesCreateInput!) { createCommMessages(input: $in) { id } }`,
		map[string]any{"in": r.input()})
	if err != nil {
		if strings.Contains(err.Error(), "duplicate") || strings.Contains(err.Error(), "unique") {
			return "", nil
		}
		return "", err
	}
	var out struct {
		Create struct {
			ID string `json:"id"`
		} `json:"createCommMessages"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", nil
	}
	return out.Create.ID, nil
}

// recipient is one CommRecipients row.
type recipient struct {
	Kind    string
	Address string
}

// recordRecipients writes one row per recipient of an outbound message.
func recordRecipients(ctx context.Context, client gql, messageRowID string, rcpts []recipient) error {
	for _, r := range rcpts {
		if _, err := client.Execute(ctx,
			`mutation($in: CommRecipientsCreateInput!) { createCommRecipients(input: $in) { id } }`,
			map[string]any{"in": map[string]any{"messageId": messageRowID, "kind": r.Kind, "address": r.Address}}); err != nil {
			return err
		}
	}
	return nil
}

// upsertContact finds or creates the CommContacts row for an outside
// sender and refreshes last_seen (and the display name when the header
// carried one). Contacts are never Users rows.
func upsertContact(ctx context.Context, client gql, address, name string, now time.Time) (string, error) {
	address = strings.ToLower(strings.TrimSpace(address))
	if address == "" {
		return "", fmt.Errorf("contact: empty address")
	}
	raw, err := client.Execute(ctx,
		`query($a: String!) { commContacts(filter: {address: {_eq: $a}}) { id displayName } }`,
		map[string]any{"a": address})
	if err != nil {
		return "", err
	}
	var found struct {
		CommContacts []struct {
			ID          string `json:"id"`
			DisplayName string `json:"displayName"`
		} `json:"commContacts"`
	}
	if err := json.Unmarshal(raw, &found); err != nil {
		return "", fmt.Errorf("contact: decode: %w", err)
	}
	stamp := now.UTC().Format(time.RFC3339)
	if len(found.CommContacts) > 0 {
		row := found.CommContacts[0]
		in := map[string]any{"lastSeen": stamp}
		if name != "" && name != row.DisplayName {
			in["displayName"] = name
		}
		if _, err := client.Execute(ctx,
			`mutation($id: UUID!, $in: CommContactsUpdateInput!) { updateCommContacts(id: $id, input: $in) { id } }`,
			map[string]any{"id": row.ID, "in": in}); err != nil {
			return "", err
		}
		return row.ID, nil
	}
	in := map[string]any{"address": address, "firstSeen": stamp, "lastSeen": stamp}
	if name != "" {
		in["displayName"] = name
	}
	raw, err = client.Execute(ctx,
		`mutation($in: CommContactsCreateInput!) { createCommContacts(input: $in) { id } }`,
		map[string]any{"in": in})
	if err != nil {
		return "", err
	}
	var created struct {
		Create struct {
			ID string `json:"id"`
		} `json:"createCommContacts"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		return "", fmt.Errorf("contact: decode: %w", err)
	}
	return created.Create.ID, nil
}
