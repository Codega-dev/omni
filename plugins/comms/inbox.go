package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"example.com/omni-plugin-comms/internal/inbound"
	"example.com/omni-plugin-comms/internal/scan"
)

// inboxSettings are the inbound knobs read from the ini (see Config).
type inboxSettings struct {
	authservID       string
	maxPerSenderHour int
}

// floodGate caps how many messages one sender may file per hour. Counts
// live in memory: a restart resets them, which only ever lets a burst
// through once, never loses mail.
type floodGate struct {
	mu   sync.Mutex
	seen map[string][]time.Time
}

func newFloodGate() *floodGate { return &floodGate{seen: map[string][]time.Time{}} }

// allow reports whether sender is under max messages in the hour to now,
// counting this one when it is. max <= 0 disables the cap.
func (g *floodGate) allow(sender string, max int, now time.Time) bool {
	if max <= 0 {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	cut := now.Add(-time.Hour)
	kept := g.seen[sender][:0]
	for _, t := range g.seen[sender] {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= max {
		g.seen[sender] = kept
		return false
	}
	g.seen[sender] = append(kept, now)
	return true
}

// inbox files one mailbox's arrivals. Replies become external comments
// written here; new conversations go to the mailbox's owner handler.
//
// **invariant:** nothing here acts on what a mail says. A message is
// content — never a verb — and the verdict rides on the message row so
// the widget can flag a failing one.
type inbox struct {
	client  gql
	call    PluginCaller
	box     mailbox
	scanner scan.Scanner
	up      uploader
	set     inboxSettings
	now     func() time.Time
	flood   *floodGate
	known   map[string]knownMsg
}

// noTextBody stands in for a reply that carried only attachments.
const noTextBody = "(no text)"

func (in *inbox) handle(ctx context.Context, handler string, msg inbound.Message, ticket string, d inbound.Decision) error {
	now := in.now()
	if !in.flood.allow(msg.From, in.set.maxPerSenderHour, now) {
		log.Printf("comms plugin: message %q skipped: sender %s over %d/hour", msg.ID, msg.From, in.set.maxPerSenderHour)
		return nil
	}
	verdict := inbound.AuthVerdict(msg, in.set.authservID)
	attached, notes, err := prepareAttachments(ctx, in.scanner, in.up, msg)
	if err != nil {
		return err
	}
	rawFileID := ""
	if len(msg.Raw) > 0 {
		rawFileID, err = in.storeRaw(ctx, msg)
		if err != nil {
			return err
		}
	}
	if d == inbound.DecisionNew && handler == "" {
		log.Printf("comms plugin: message %q skipped: new conversation and mailbox %s has no handler (ticket_kind %q: generic filing is not built)",
			msg.ID, in.box.address, in.box.ticketKind)
		return nil
	}
	contactID, err := upsertContact(ctx, in.client, msg.From, msg.FromName, now)
	if err != nil {
		return fmt.Errorf("contact: %w", err)
	}
	rec := msgRecord{
		MessageID: msg.ID, Mailbox: in.box.address, Direction: "in",
		ContactID: contactID, FromAddress: msg.From, Subject: msg.Subject,
		InReplyTo: msg.InReplyTo, AuthVerdict: verdict, Status: "received", RawFileID: rawFileID,
	}
	if d == inbound.DecisionReply {
		return in.fileReply(ctx, msg, ticket, attached, notes, rec)
	}
	return in.fileNew(ctx, handler, msg, attached, notes, verdict, rawFileID, contactID, rec)
}

// storeRaw scans the original and stores it as a File. An infected
// original is not stored (the row keeps a null raw_file_id).
func (in *inbox) storeRaw(ctx context.Context, msg inbound.Message) (string, error) {
	name := inbound.HashedName("message.eml", msg.Raw)
	verdicts, err := in.scanner.Scan(ctx, []scan.File{{Name: name, Data: msg.Raw}})
	if err != nil {
		return "", fmt.Errorf("scan original: %w", err)
	}
	for _, v := range verdicts {
		if v.Err != nil {
			return "", fmt.Errorf("scan original: %w", v.Err)
		}
		if v.Infected {
			log.Printf("comms plugin: original of %q not stored: %s", msg.ID, v.Signature)
			return "", nil
		}
	}
	id, err := in.up.Upload(ctx, name, "message/rfc822", msg.Raw)
	if err != nil {
		return "", fmt.Errorf("store original: %w", err)
	}
	return id, nil
}

// fileReply inserts the reply as an external comment authored by the
// contact, under the comment of the message it answers. No owner handler
// is called.
func (in *inbox) fileReply(ctx context.Context, msg inbound.Message, ticket string, attached []attachPayload, notes []string, rec msgRecord) error {
	groupID, err := in.ticketGroup(ctx, ticket)
	if err != nil {
		return err
	}
	parentMsg, _ := inbound.ThreadParent(msg, ticketIDs(in.known))
	parentComment := in.known[parentMsg].CommentID

	body := replyBody(msg.Text, notes)
	input := map[string]any{
		"ticketId": ticket, "groupId": groupID, "body": body,
		"audience": "external", "authorName": firstNonEmpty(msg.FromName, msg.From), "authorAddress": msg.From,
	}
	if parentComment != "" {
		input["parentId"] = parentComment
	}
	raw, err := in.client.Execute(ctx,
		`mutation($in: TicketCommentsCreateInput!) { createTicketComments(input: $in) { id } }`,
		map[string]any{"in": input})
	if err != nil {
		return fmt.Errorf("file reply comment: %w", err)
	}
	var created struct {
		Create struct {
			ID string `json:"id"`
		} `json:"createTicketComments"`
	}
	if err := json.Unmarshal(raw, &created); err != nil || created.Create.ID == "" {
		return fmt.Errorf("file reply comment: no id in response")
	}
	commentID := created.Create.ID
	for _, a := range attached {
		if _, err := in.client.Execute(ctx,
			`mutation($in: TicketAttachmentsCreateInput!) { createTicketAttachments(input: $in) { id } }`,
			map[string]any{"in": map[string]any{
				"ticketId": ticket, "groupId": groupID, "fileId": a.FileID, "kind": a.Kind, "commentId": commentID,
			}}); err != nil {
			return fmt.Errorf("link attachment %s: %w", a.Filename, err)
		}
	}
	rec.TicketID, rec.CommentID = ticket, commentID
	if _, err := recordMessage(ctx, in.client, rec); err != nil {
		log.Printf("comms plugin: thread store write deferred: %v", err)
	}
	if rec.AuthVerdict == "fail" {
		log.Printf("comms plugin: reply %q filed with failing sender authentication (From %s)", msg.ID, msg.From)
	}
	return nil
}

// replyBody is the comment text: new lines only (quoted history and the
// signature stripped), escaped inert, with attachment notes appended.
func replyBody(text string, notes []string) string {
	body := inbound.EscapeGLFM(inbound.StripQuoted(inbound.StripSignature(text)))
	if len(notes) > 0 {
		var b strings.Builder
		b.WriteString(body)
		for _, n := range notes {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(inbound.EscapeGLFM(n))
		}
		body = b.String()
	}
	if strings.TrimSpace(body) == "" {
		return noTextBody
	}
	return body
}

// ticketGroup reads the ticket's group, which the comment and
// attachment rows are scoped to.
func (in *inbox) ticketGroup(ctx context.Context, ticket string) (string, error) {
	raw, err := in.client.Execute(ctx,
		`query($id: UUID!) { tickets(filter: {id: {_eq: $id}}) { id groupId } }`,
		map[string]any{"id": ticket})
	if err != nil {
		return "", fmt.Errorf("ticket %s: %w", ticket, err)
	}
	var res struct {
		Tickets []struct {
			GroupID string `json:"groupId"`
		} `json:"tickets"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || len(res.Tickets) == 0 {
		return "", fmt.Errorf("ticket %s not found", ticket)
	}
	return res.Tickets[0].GroupID, nil
}

// fileNew hands a new conversation to the mailbox's owner handler: the
// established body plus the contact, the authentication verdict and the
// stored original.
func (in *inbox) fileNew(ctx context.Context, handler string, msg inbound.Message, attached []attachPayload, notes []string, verdict, rawFileID, contactID string, rec msgRecord) error {
	var out struct {
		TicketID string `json:"ticketId"`
		Action   string `json:"action"`
	}
	body := map[string]any{
		"messageId": msg.ID, "from": msg.From,
		"subject": msg.Subject, "text": msg.Text,
		"inReplyTo": msg.InReplyTo, "ticket": "",
		"new":         true,
		"attachments": attached, "notes": notes,
		"contact":     map[string]string{"address": msg.From, "name": msg.FromName},
		"authVerdict": verdict, "rawFileId": rawFileID,
	}
	if err := in.call(ctx, handler, body, &out); err != nil {
		return err
	}
	rec.TicketID = out.TicketID
	if _, err := recordMessage(ctx, in.client, rec); err != nil {
		log.Printf("comms plugin: thread store write deferred: %v", err)
	}
	return nil
}

// pollLoop ticks one mailbox: fetch unseen, file each, record threading
// ids, advance seen only on success. Errors log and retry next tick; the
// loop never exits on a bad tick.
func pollLoop(ctx context.Context, src inbound.Source, in *inbox, own []string, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := in.pollOnce(ctx, src, own); err != nil {
				log.Printf("comms plugin: inbox poll deferred: %v", err)
			}
		}
	}
}

func (in *inbox) pollOnce(ctx context.Context, src inbound.Source, own []string) error {
	known, err := loadKnown(ctx, in.client)
	if err != nil {
		log.Printf("comms plugin: thread store unreadable, all mail files new: %v", err)
		known = map[string]knownMsg{}
	}
	in.known = known
	return inbound.PollOnce(ctx, src, inbound.PollConfig{
		Own: own, Known: ticketIDs(known), Handler: in.box.handler,
	}, in.handle)
}
