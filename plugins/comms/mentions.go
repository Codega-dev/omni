package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"example.com/omni/plugin"
)

// mentionEventType is the bus event a new Notifications row raises.
const mentionEventType = "notifications.inserted"

// mentionMailer sends one mail per comment-mention notification. The
// CommMessages row, keyed by notification_id, is the dedup: it is written
// before the send, so a redelivered event finds it and sends nothing.
type mentionMailer struct {
	client  gql
	sender  mailSender
	from    string
	name    string
	appURL  string
	hostFor func() string
}

func newMentionMailer(srv *server, client gql, appURL string) *mentionMailer {
	return &mentionMailer{client: client, sender: srv.sender, from: srv.fromAddr, name: srv.fromName, appURL: appURL,
		hostFor: func() string { return smtpHostForID(srv.sender) }}
}

// subscribeMentions wires the mailer to the notification events.
func subscribeMentions(p *plugin.Plugin, m *mentionMailer) {
	p.OnEventTypes([]string{mentionEventType}, func(ctx context.Context, ev plugin.Event) error {
		if p.Dedup.Seen(ev) {
			return nil
		}
		return m.handle(ctx, ev)
	})
}

func (m *mentionMailer) handle(ctx context.Context, ev plugin.Event) error {
	if ev.EventType != mentionEventType || ev.ResourceID == "" {
		return nil
	}
	raw, err := m.client.Execute(ctx,
		`query($id: UUID!) { notifications(filter: {id: {_eq: $id}}) { id recipientId title body actionUrl resourceType } }`,
		map[string]any{"id": ev.ResourceID})
	if err != nil {
		return fmt.Errorf("mention mail: load notification: %w", err)
	}
	var nres struct {
		Notifications []struct {
			ID           string `json:"id"`
			RecipientID  string `json:"recipientId"`
			Title        string `json:"title"`
			Body         string `json:"body"`
			ActionURL    string `json:"actionUrl"`
			ResourceType string `json:"resourceType"`
		} `json:"notifications"`
	}
	if err := json.Unmarshal(raw, &nres); err != nil {
		return fmt.Errorf("mention mail: decode: %w", err)
	}
	if len(nres.Notifications) == 0 || nres.Notifications[0].ResourceType != "ticketcomments" {
		return nil
	}
	n := nres.Notifications[0]

	raw, err = m.client.Execute(ctx,
		`query($id: UUID!) { users(filter: {id: {_eq: $id}}) { id name email kind disabled } }`,
		map[string]any{"id": n.RecipientID})
	if err != nil {
		return fmt.Errorf("mention mail: load recipient: %w", err)
	}
	var ures struct {
		Users []struct {
			Name     string `json:"name"`
			Email    string `json:"email"`
			Kind     string `json:"kind"`
			Disabled bool   `json:"disabled"`
		} `json:"users"`
	}
	if err := json.Unmarshal(raw, &ures); err != nil {
		return fmt.Errorf("mention mail: decode: %w", err)
	}
	if len(ures.Users) == 0 {
		return nil
	}
	u := ures.Users[0]
	if u.Kind != "human" || u.Disabled || strings.TrimSpace(u.Email) == "" {
		return nil
	}

	// Dedup: a row for this notification means it was already mailed (or
	// is mid-send). Only a failed attempt is retried, on its own row.
	raw, err = m.client.Execute(ctx,
		`query($n: UUID!) { commMessages(filter: {notificationId: {_eq: $n}}) { id status } }`,
		map[string]any{"n": n.ID})
	if err != nil {
		return fmt.Errorf("mention mail: dedup: %w", err)
	}
	var dres struct {
		CommMessages []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"commMessages"`
	}
	if err := json.Unmarshal(raw, &dres); err != nil {
		return fmt.Errorf("mention mail: dedup decode: %w", err)
	}
	rowID := ""
	for _, r := range dres.CommMessages {
		if r.Status != "failed" {
			return nil
		}
		rowID = r.ID
	}

	msg := outgoingMail{
		FromName: m.name, FromAddr: m.from, To: []string{strings.TrimSpace(u.Email)},
		Subject: strings.TrimSpace(n.Title), Text: mentionBody(n.Body, m.appURL, n.ActionURL),
		MessageID: newMessageID(m.hostFor()),
	}
	if rowID == "" {
		rowID, err = recordMessage(ctx, m.client, msgRecord{
			MessageID: msg.MessageID, Direction: "out", FromAddress: m.from, Subject: msg.Subject,
			Status: "queued", NotificationID: n.ID,
		})
		if err != nil {
			// Unrecorded means undeduped: better no mail than a repeat.
			return fmt.Errorf("mention mail: record: %w", err)
		}
	}
	sendErr := m.sender.Send(ctx, msg)
	status, errText := "sent", ""
	if sendErr != nil {
		status, errText = "failed", sendErr.Error()
		log.Printf("comms: mention mail for notification %s failed: %v", n.ID, sendErr)
	}
	if rowID != "" {
		in := map[string]any{"status": status, "messageId": msg.MessageID}
		if errText != "" {
			in["error"] = errText
		}
		if _, err := m.client.Execute(ctx,
			`mutation($id: UUID!, $in: CommMessagesUpdateInput!) { updateCommMessages(id: $id, input: $in) { id } }`,
			map[string]any{"id": rowID, "in": in}); err != nil {
			log.Printf("comms: mention mail status write deferred: %v", err)
		}
		if err := recordRecipients(ctx, m.client, rowID, []recipient{{"to", msg.To[0]}}); err != nil && sendErr == nil {
			log.Printf("comms: recipient write deferred: %v", err)
		}
	}
	return sendErr
}

// mentionBody is the notice body plus the app link, when one is known.
func mentionBody(body, appURL, actionURL string) string {
	text := strings.TrimSpace(body)
	link := strings.TrimSpace(actionURL)
	if link == "" {
		return text
	}
	if base := strings.TrimRight(strings.TrimSpace(appURL), "/"); base != "" && !strings.HasPrefix(link, "http") {
		link = base + "/" + strings.TrimLeft(link, "/")
	}
	if text == "" {
		return link
	}
	return text + "\n\n" + link
}
