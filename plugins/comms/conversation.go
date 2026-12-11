package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/mail"
	"sort"
	"strings"

	"example.com/omni-plugin-comms/internal/render"
	"example.com/omni/plugin"
)

// maxReferences bounds the References header: the newest ids of the
// thread, which is what clients and RFC 5322 guidance keep.
const maxReferences = 10

// threadMsg is one CommMessages row of a ticket's thread.
type threadMsg struct {
	ID        string `json:"id"`
	MessageID string `json:"messageId"`
	Mailbox   string `json:"mailbox"`
	Direction string `json:"direction"`
	ContactID string `json:"contactId"`
	CreatedAt string `json:"createdAt"`
}

type ticketRow struct {
	ID          string `json:"id"`
	GroupID     string `json:"groupId"`
	Title       string `json:"title"`
	OwnerUserID string `json:"ownerUserId"`
}

// authorizeGroup refuses a caller outside the group a row is scoped to.
// The plugin's own GraphQL key sees every group, so the caller's
// membership — the server-vouched identity — is checked here, and a
// foreign row reads as missing rather than forbidden.
func authorizeGroup(ctx context.Context, groupID string) error {
	id, ok := plugin.IdentityFromContext(ctx)
	if !ok {
		return fmt.Errorf("no caller identity")
	}
	if id.Kind == plugin.KindServer {
		return nil
	}
	for _, g := range id.GroupIDs {
		if g == groupID {
			return nil
		}
	}
	return fmt.Errorf("not found")
}

func (s *server) loadTicket(ctx context.Context, ticketID string) (ticketRow, error) {
	raw, err := s.threadLog.Execute(ctx,
		`query($id: UUID!) { tickets(filter: {id: {_eq: $id}}) { id groupId title ownerUserId } }`,
		map[string]any{"id": ticketID})
	if err != nil {
		return ticketRow{}, fmt.Errorf("load ticket: %w", err)
	}
	var res struct {
		Tickets []ticketRow `json:"tickets"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return ticketRow{}, fmt.Errorf("load ticket: decode: %w", err)
	}
	if len(res.Tickets) == 0 {
		return ticketRow{}, fmt.Errorf("ticket not found")
	}
	if err := authorizeGroup(ctx, res.Tickets[0].GroupID); err != nil {
		return ticketRow{}, fmt.Errorf("ticket %s: %w", ticketID, err)
	}
	return res.Tickets[0], nil
}

// threadOf lists a ticket's thread, oldest first.
func (s *server) threadOf(ctx context.Context, ticketID string) ([]threadMsg, error) {
	raw, err := s.threadLog.Execute(ctx,
		`query($t: UUID!) { commMessages(filter: {ticketId: {_eq: $t}}) { id messageId mailbox direction contactId createdAt } }`,
		map[string]any{"t": ticketID})
	if err != nil {
		return nil, fmt.Errorf("load thread: %w", err)
	}
	var res struct {
		CommMessages []threadMsg `json:"commMessages"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("load thread: decode: %w", err)
	}
	sort.SliceStable(res.CommMessages, func(i, j int) bool {
		return res.CommMessages[i].CreatedAt < res.CommMessages[j].CreatedAt
	})
	return res.CommMessages, nil
}

// mailboxFor is the address a ticket's mail is sent from: the mailbox of
// the thread's first message, else the ticket group's mailbox, else "".
func (s *server) mailboxFor(ctx context.Context, t ticketRow, thread []threadMsg) (string, error) {
	if len(thread) > 0 && strings.TrimSpace(thread[0].Mailbox) != "" {
		return strings.TrimSpace(thread[0].Mailbox), nil
	}
	raw, err := s.threadLog.Execute(ctx,
		`query($g: UUID!) { commMailboxes(filter: {groupId: {_eq: $g}, enabled: {_eq: true}}) { address } }`,
		map[string]any{"g": t.GroupID})
	if err != nil {
		return "", fmt.Errorf("load mailbox: %w", err)
	}
	var res struct {
		CommMailboxes []struct {
			Address string `json:"address"`
		} `json:"commMailboxes"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("load mailbox: decode: %w", err)
	}
	if len(res.CommMailboxes) > 0 {
		return strings.TrimSpace(res.CommMailboxes[0].Address), nil
	}
	return "", nil
}

type commentSendRequest struct {
	CommentID string   `json:"commentId"`
	To        []string `json:"to"`
	Cc        []string `json:"cc"`
}

type commentSendResponse struct {
	MessageID string `json:"messageId"`
	Status    string `json:"status"`
}

// commentSend is `comms.comment.send`: one external comment out as mail,
// threaded under the conversation, recorded with its recipients. Retry is
// the same call: a failed attempt leaves a failed row, never a half-sent
// state, and the next attempt is a new message.
func (s *server) commentSend(ctx context.Context, body []byte) ([]byte, error) {
	var req commentSendRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("comms.comment.send: malformed request: %w", err)
	}
	if s.threadLog == nil {
		return nil, fmt.Errorf("comms.comment.send: thread store unavailable")
	}
	to, cc := trimAddrs(req.To), trimAddrs(req.Cc)
	if len(to) == 0 {
		return nil, fmt.Errorf("comms.comment.send: at least one recipient in to is required")
	}
	if len(to)+len(cc) > s.maxRecipients {
		return nil, fmt.Errorf("comms.comment.send: %d recipients exceeds the limit of %d", len(to)+len(cc), s.maxRecipients)
	}
	for _, a := range append(append([]string{}, to...), cc...) {
		if !validRecipient("email", a) {
			return nil, fmt.Errorf("comms.comment.send: invalid address %q", a)
		}
	}

	raw, err := s.threadLog.Execute(ctx,
		`query($id: UUID!) { ticketComments(filter: {id: {_eq: $id}}) { id ticketId groupId body audience } }`,
		map[string]any{"id": req.CommentID})
	if err != nil {
		return nil, fmt.Errorf("comms.comment.send: load comment: %w", err)
	}
	var cres struct {
		TicketComments []struct {
			ID       string `json:"id"`
			TicketID string `json:"ticketId"`
			GroupID  string `json:"groupId"`
			Body     string `json:"body"`
			Audience string `json:"audience"`
		} `json:"ticketComments"`
	}
	if err := json.Unmarshal(raw, &cres); err != nil {
		return nil, fmt.Errorf("comms.comment.send: load comment: decode: %w", err)
	}
	if len(cres.TicketComments) == 0 {
		return nil, fmt.Errorf("comms.comment.send: comment not found")
	}
	c := cres.TicketComments[0]
	if err := authorizeGroup(ctx, c.GroupID); err != nil {
		return nil, fmt.Errorf("comms.comment.send: comment not found")
	}
	if c.Audience != "external" {
		return nil, fmt.Errorf("comms.comment.send: only an external comment can be sent as mail (audience is %q)", c.Audience)
	}
	t, err := s.loadTicket(ctx, c.TicketID)
	if err != nil {
		return nil, fmt.Errorf("comms.comment.send: %w", err)
	}
	thread, err := s.threadOf(ctx, c.TicketID)
	if err != nil {
		return nil, fmt.Errorf("comms.comment.send: %w", err)
	}
	from, err := s.mailboxFor(ctx, t, thread)
	if err != nil {
		return nil, fmt.Errorf("comms.comment.send: %w", err)
	}
	if from == "" {
		return nil, fmt.Errorf("comms.comment.send: no mailbox to send from")
	}

	text, htm := render.Render(c.Body, s.userNames(ctx, render.MentionIDs(c.Body)))
	msg := outgoingMail{
		FromName:  s.fromName,
		FromAddr:  from,
		To:        to,
		Cc:        cc,
		Subject:   "Re: " + strings.TrimSpace(t.Title),
		Text:      text,
		HTML:      htm,
		MessageID: newMessageID(smtpHostForID(s.sender)),
	}
	var refs []string
	for _, m := range thread {
		if m.MessageID != "" && strings.HasPrefix(m.MessageID, "<") {
			refs = append(refs, m.MessageID)
		}
	}
	if len(refs) > 0 {
		msg.InReplyTo = refs[len(refs)-1]
		if len(refs) > maxReferences {
			refs = refs[len(refs)-maxReferences:]
		}
		msg.References = refs
	}

	rec := msgRecord{
		MessageID: msg.MessageID, Mailbox: from, Direction: "out", TicketID: c.TicketID, CommentID: c.ID,
		FromAddress: from, Subject: msg.Subject, InReplyTo: msg.InReplyTo, Status: "sent",
	}
	sendErr := s.sender.Send(ctx, msg)
	if sendErr != nil {
		rec.Status, rec.Error = "failed", sendErr.Error()
		log.Printf("comms: comment send %s failed for %s: %v", msg.MessageID, senderLabel(ctx), sendErr)
	} else {
		log.Printf("comms: comment send %s accepted for %d recipient(s) requested by %s",
			msg.MessageID, len(to)+len(cc), senderLabel(ctx))
	}
	// The row is written either way: the attempt is history, and a lost
	// row costs only that history, never the delivery.
	if rowID, err := recordMessage(ctx, s.threadLog, rec); err != nil {
		log.Printf("comms: thread store write deferred: %v", err)
	} else if rowID != "" {
		var rcpts []recipient
		for _, a := range to {
			rcpts = append(rcpts, recipient{"to", a})
		}
		for _, a := range cc {
			rcpts = append(rcpts, recipient{"cc", a})
		}
		if err := recordRecipients(ctx, s.threadLog, rowID, rcpts); err != nil {
			log.Printf("comms: recipient write deferred: %v", err)
		}
	}
	if sendErr != nil {
		return nil, sendErr
	}
	return json.Marshal(commentSendResponse{MessageID: msg.MessageID, Status: "sent"})
}

// userNames resolves mention targets to display names in one pass; a
// user it cannot read falls back to the link text in the renderer.
func (s *server) userNames(ctx context.Context, ids []string) render.Names {
	names := map[string]string{}
	for _, id := range ids {
		if _, done := names[id]; done {
			continue
		}
		names[id] = ""
		raw, err := s.threadLog.Execute(ctx,
			`query($id: UUID!) { users(filter: {id: {_eq: $id}}) { id name email } }`,
			map[string]any{"id": id})
		if err != nil {
			continue
		}
		var res struct {
			Users []struct {
				Name  string `json:"name"`
				Email string `json:"email"`
			} `json:"users"`
		}
		if json.Unmarshal(raw, &res) == nil && len(res.Users) > 0 {
			names[id] = firstNonEmpty(res.Users[0].Name, res.Users[0].Email)
		}
	}
	return func(id string) string { return names[id] }
}

type party struct {
	Address string `json:"address"`
	Name    string `json:"name"`
}

type partiesResponse struct {
	Mailbox string  `json:"mailbox"`
	Parties []party `json:"parties"`
}

// parties is `comms.conversation.parties`: who the composer may prefill
// — the ticket owner (a human user) and every inbound contact on the
// ticket's messages, deduplicated by address. Comms adds nobody else.
func (s *server) parties(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		TicketID string `json:"ticketId"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("comms.conversation.parties: malformed request: %w", err)
	}
	if s.threadLog == nil {
		return nil, fmt.Errorf("comms.conversation.parties: thread store unavailable")
	}
	t, err := s.loadTicket(ctx, req.TicketID)
	if err != nil {
		return nil, fmt.Errorf("comms.conversation.parties: %w", err)
	}
	thread, err := s.threadOf(ctx, req.TicketID)
	if err != nil {
		return nil, fmt.Errorf("comms.conversation.parties: %w", err)
	}
	box, err := s.mailboxFor(ctx, t, thread)
	if err != nil {
		return nil, fmt.Errorf("comms.conversation.parties: %w", err)
	}
	out := partiesResponse{Mailbox: box, Parties: []party{}}
	seen := map[string]bool{}
	add := func(addr, name string) {
		addr = strings.TrimSpace(addr)
		if _, err := mail.ParseAddress(addr); err != nil || seen[strings.ToLower(addr)] {
			return
		}
		seen[strings.ToLower(addr)] = true
		out.Parties = append(out.Parties, party{Address: addr, Name: name})
	}

	if t.OwnerUserID != "" {
		raw, err := s.threadLog.Execute(ctx,
			`query($id: UUID!) { users(filter: {id: {_eq: $id}}) { id name email kind disabled } }`,
			map[string]any{"id": t.OwnerUserID})
		if err != nil {
			return nil, fmt.Errorf("comms.conversation.parties: load owner: %w", err)
		}
		var res struct {
			Users []struct {
				Name     string `json:"name"`
				Email    string `json:"email"`
				Kind     string `json:"kind"`
				Disabled bool   `json:"disabled"`
			} `json:"users"`
		}
		if json.Unmarshal(raw, &res) == nil && len(res.Users) > 0 {
			if u := res.Users[0]; u.Kind == "human" && !u.Disabled && u.Email != "" {
				add(u.Email, u.Name)
			}
		}
	}
	var contactIDs []string
	have := map[string]bool{}
	for _, m := range thread {
		if m.Direction == "in" && m.ContactID != "" && !have[m.ContactID] {
			have[m.ContactID] = true
			contactIDs = append(contactIDs, m.ContactID)
		}
	}
	if len(contactIDs) > 0 {
		raw, err := s.threadLog.Execute(ctx,
			`query($ids: [UUID!]!) { commContacts(filter: {id: {_in: $ids}}) { id address displayName } }`,
			map[string]any{"ids": contactIDs})
		if err != nil {
			return nil, fmt.Errorf("comms.conversation.parties: load contacts: %w", err)
		}
		var res struct {
			CommContacts []struct {
				ID          string `json:"id"`
				Address     string `json:"address"`
				DisplayName string `json:"displayName"`
			} `json:"commContacts"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, fmt.Errorf("comms.conversation.parties: decode: %w", err)
		}
		// Keep thread order: the first sender is listed first.
		byID := map[string]int{}
		for i, c := range res.CommContacts {
			byID[c.ID] = i
		}
		for _, id := range contactIDs {
			if i, ok := byID[id]; ok {
				add(res.CommContacts[i].Address, res.CommContacts[i].DisplayName)
			}
		}
	}
	return json.Marshal(out)
}

// messageRaw is `comms.message.raw`: the stored original of one message,
// by row id or RFC Message-ID. A message with no ticket answers only the
// server; otherwise the caller must belong to the ticket's group.
func (s *server) messageRaw(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		MessageID string `json:"messageId"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("comms.message.raw: malformed request: %w", err)
	}
	if s.threadLog == nil {
		return nil, fmt.Errorf("comms.message.raw: thread store unavailable")
	}
	q, key := `query($k: UUID!) { commMessages(filter: {id: {_eq: $k}}) { id ticketId rawFileId } }`, strings.TrimSpace(req.MessageID)
	if strings.HasPrefix(key, "<") {
		q = `query($k: String!) { commMessages(filter: {messageId: {_eq: $k}}) { id ticketId rawFileId } }`
	}
	raw, err := s.threadLog.Execute(ctx, q, map[string]any{"k": key})
	if err != nil {
		return nil, fmt.Errorf("comms.message.raw: %w", err)
	}
	var res struct {
		CommMessages []struct {
			TicketID  string `json:"ticketId"`
			RawFileID string `json:"rawFileId"`
		} `json:"commMessages"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || len(res.CommMessages) == 0 {
		return nil, fmt.Errorf("comms.message.raw: message not found")
	}
	m := res.CommMessages[0]
	if m.TicketID == "" {
		if id, ok := plugin.IdentityFromContext(ctx); !ok || id.Kind != plugin.KindServer {
			return nil, fmt.Errorf("comms.message.raw: message not found")
		}
	} else if _, err := s.loadTicket(ctx, m.TicketID); err != nil {
		return nil, fmt.Errorf("comms.message.raw: message not found")
	}
	if m.RawFileID == "" {
		return nil, fmt.Errorf("comms.message.raw: no original stored for this message")
	}
	return json.Marshal(map[string]string{"fileId": m.RawFileID})
}
