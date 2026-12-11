package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/mail"
	"strings"

	"example.com/omni-plugin-comms/internal/channel"
	"example.com/omni/plugin"
)

// sendRequest is one call to the `comms.send` handler. Channel, template,
// and vars are the long-term surface shared with future channels (SMS,
// push): v1 implements the email subset, so channel must be empty or
// "email" and template must stay empty. Body is the long-term alias for
// the message text — either text or body carries the plain body in v1.
type sendRequest struct {
	Channel string   `json:"channel,omitempty"`
	To      []string `json:"to,omitempty"`
	Cc      []string `json:"cc,omitempty"`
	Bcc     []string `json:"bcc,omitempty"`
	Subject string   `json:"subject,omitempty"`
	Text    string   `json:"text,omitempty"`
	Body    string   `json:"body,omitempty"`
	HTML    string   `json:"html,omitempty"`
	// InReplyTo and References thread the mail under earlier messages
	// (email only); ids carry their angle brackets.
	InReplyTo  string         `json:"inReplyTo,omitempty"`
	References []string       `json:"references,omitempty"`
	Template   string         `json:"template,omitempty"`
	Vars       map[string]any `json:"vars,omitempty"`
}

type sendResponse struct {
	MessageID string `json:"messageId"`
	Accepted  int    `json:"accepted"`
}

// server is the `comms.send` handler. It validates, sends once through
// the mailSender seam (*smtpSender in production, a fake under test),
// and returns — no retry, no queue, no stored state. A transient failure
// is the caller's signal to retry, the same contract as transcribe: the
// plugin holds no retry state for the same reason it holds no tickets.
type server struct {
	sender        mailSender
	fromAddr      string
	fromName      string
	maxRecipients int
	// threadLog records outbound ids into CommMessages for reply
	// threading. Nil in tests and when the fragment is unapproved —
	// sending never depends on the log.
	threadLog gql
	// router dispatches non-email channels; nil means email-only.
	router *channel.Router
	// templateOf resolves a stored template by name for rendering.
	// Nil means templates are unavailable (fail closed on use).
	templateOf func(ctx context.Context, name string) (channel.Template, error)
}

func newServer(sender mailSender, fromAddr, fromName string, maxRecipients int) *server {
	if maxRecipients < 1 {
		maxRecipients = defaultMaxRecipients
	}
	return &server{sender: sender, fromAddr: fromAddr, fromName: fromName, maxRecipients: maxRecipients}
}

// send is the reverse-RPC handler: a validated request in, one SMTP
// message out. It logs who asked (the server-vouched identity, for abuse
// tracing) and what happened — counts and the message id, never the
// message body. Delivery history lives in these log lines, not in a table.
func (s *server) send(ctx context.Context, body []byte) ([]byte, error) {
	var req sendRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("comms.send: malformed request: %w", err)
	}
	if err := s.validate(req); err != nil {
		return nil, err
	}

	text := req.Text
	if text == "" {
		text = req.Body
	}
	subject := strings.TrimSpace(req.Subject)
	if req.Template != "" {
		if s.templateOf == nil {
			return nil, fmt.Errorf("comms.send: template %q unavailable: no template store configured", req.Template)
		}
		t, err := s.templateOf(ctx, req.Template)
		if err != nil {
			return nil, err
		}
		renderedSubject, renderedText, err := channel.Render(
			map[string]channel.Template{req.Template: t}, req.Template, req.Vars)
		if err != nil {
			return nil, fmt.Errorf("comms.send: %w", err)
		}
		subject, text = renderedSubject, renderedText
	}
	if channelOf(req) != "email" {
		return s.sendRouted(ctx, req, subject, text)
	}
	msg := outgoingMail{
		FromName:   s.fromName,
		FromAddr:   s.fromAddr,
		To:         trimAddrs(req.To),
		Cc:         trimAddrs(req.Cc),
		Bcc:        trimAddrs(req.Bcc),
		Subject:    subject,
		Text:       text,
		HTML:       req.HTML,
		MessageID:  newMessageID(smtpHostForID(s.sender)),
		InReplyTo:  strings.TrimSpace(req.InReplyTo),
		References: trimAddrs(req.References),
	}

	// Transient relay failures pass straight through: the error tells
	// the caller to retry the same body, and nothing here remembers
	// the attempt either way.
	if err := s.sender.Send(ctx, msg); err != nil {
		log.Printf("comms: send %s failed for %s: %v", msg.MessageID, senderLabel(ctx), err)
		return nil, err
	}

	accepted := len(msg.To) + len(msg.Cc) + len(msg.Bcc)
	log.Printf("comms: send %s accepted for %d recipient(s) requested by %s",
		msg.MessageID, accepted, senderLabel(ctx))
	// Threading ids land best-effort: a lost row costs future threading,
	// never this delivery (which already succeeded).
	if s.threadLog != nil {
		if _, err := recordMessage(ctx, s.threadLog, msgRecord{MessageID: msg.MessageID, Direction: "out", Status: "sent", Subject: msg.Subject, InReplyTo: msg.InReplyTo}); err != nil {
			log.Printf("comms: thread store write deferred: %v", err)
		}
	}
	return json.Marshal(sendResponse{MessageID: msg.MessageID, Accepted: accepted})
}

// channelOf normalizes the call's channel: empty means email.
func channelOf(req sendRequest) string {
	if strings.TrimSpace(req.Channel) == "" {
		return "email"
	}
	return strings.TrimSpace(req.Channel)
}

// sendRouted delivers one non-email message through the channel router:
// the provider id becomes the Message-ID equivalent for threading and
// the audit log. A nil router reads as unconfigured, never as email.
func (s *server) sendRouted(ctx context.Context, req sendRequest, subject, text string) ([]byte, error) {
	if s.router == nil {
		return nil, fmt.Errorf("comms.send: channel %q is not configured", channelOf(req))
	}
	render := func(o channel.Outgoing) (string, string, error) {
		if s.templateOf == nil {
			return "", "", fmt.Errorf("template %q unavailable: no template store configured", o.Template)
		}
		t, err := s.templateOf(ctx, o.Template)
		if err != nil {
			return "", "", err
		}
		return channel.Render(map[string]channel.Template{o.Template: t}, o.Template, o.Vars)
	}
	id, err := s.router.Send(ctx, channelOf(req), channel.Outgoing{
		To: trimAddrs(req.To), Subject: subject, Text: text,
		Template: req.Template, Vars: req.Vars,
	}, render)
	if err != nil {
		log.Printf("comms: routed send failed for %s: %v", senderLabel(ctx), err)
		return nil, err
	}
	accepted := len(trimAddrs(req.To))
	log.Printf("comms: routed send %s accepted for %d recipient(s) requested by %s",
		id, accepted, senderLabel(ctx))
	if s.threadLog != nil {
		if _, err := recordMessage(ctx, s.threadLog, msgRecord{MessageID: id, Direction: "out", Status: "sent"}); err != nil {
			log.Printf("comms: thread store write deferred: %v", err)
		}
	}
	raw, err := json.Marshal(sendResponse{MessageID: id, Accepted: accepted})
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// validate enforces the send contract before anything touches a
// provider: a known channel, at least one well-formed recipient inside
// the cap, and a non-empty subject and body — unless a template renders
// them, in which case the template owns the content.
func (s *server) validate(req sendRequest) error {
	switch channelOf(req) {
	case "email", "sms", "whatsapp":
		// Known channels; sms/whatsapp additionally require a
		// configured backend at send time.
	default:
		return fmt.Errorf("comms.send: unsupported channel %q", req.Channel)
	}

	addrs := append(append(append([]string{}, req.To...), req.Cc...), req.Bcc...)
	addrs = trimAddrs(addrs)
	if len(addrs) == 0 {
		return fmt.Errorf("comms.send: at least one recipient in to, cc, or bcc is required")
	}
	if len(addrs) > s.maxRecipients {
		return fmt.Errorf("comms.send: %d recipients exceeds the limit of %d",
			len(addrs), s.maxRecipients)
	}
	for _, a := range addrs {
		if !validRecipient(channelOf(req), a) {
			return fmt.Errorf("comms.send: invalid address %q", a)
		}
	}
	if req.Template == "" {
		if strings.TrimSpace(req.Subject) == "" {
			return fmt.Errorf("comms.send: subject is required")
		}
		if strings.TrimSpace(req.Text) == "" && strings.TrimSpace(req.Body) == "" && strings.TrimSpace(req.HTML) == "" {
			return fmt.Errorf("comms.send: a body (text or html) is required")
		}
	}
	return nil
}

// templateLookup resolves stored templates by name through the public
// API. Unknown names and lookup failures fail closed — the alternative
// is sending unrendered or half-rendered content, and on WhatsApp an
// unapproved shape.
func templateLookup(client *plugin.Client) func(ctx context.Context, name string) (channel.Template, error) {
	return func(ctx context.Context, name string) (channel.Template, error) {
		if client == nil {
			return channel.Template{}, fmt.Errorf("template %q unavailable: no template store configured", name)
		}
		raw, err := client.Execute(ctx,
			`query($n: String!) { commTemplates(filter: {name: {_eq: $n}}) { subject text } }`,
			map[string]any{"n": name})
		if err != nil {
			return channel.Template{}, fmt.Errorf("template %q: %w", name, err)
		}
		var res struct {
			CommTemplates []struct {
				Subject string `json:"subject"`
				Text    string `json:"text"`
			} `json:"commTemplates"`
		}
		if err := json.Unmarshal([]byte(raw), &res); err != nil {
			return channel.Template{}, fmt.Errorf("template %q: decode: %w", name, err)
		}
		if len(res.CommTemplates) == 0 {
			return channel.Template{}, fmt.Errorf("unknown template %q", name)
		}
		return channel.Template{Subject: res.CommTemplates[0].Subject, Text: res.CommTemplates[0].Text}, nil
	}
}

// validRecipient checks one address against its channel: RFC addresses
// for email, E.164 (+digits, 7-15) for phone channels.
func validRecipient(channel, addr string) bool {
	if channel == "sms" || channel == "whatsapp" {
		if len(addr) < 8 || len(addr) > 16 || !strings.HasPrefix(addr, "+") {
			return false
		}
		for _, c := range addr[1:] {
			if c < '0' || c > '9' {
				return false
			}
		}
		return true
	}
	_, err := mail.ParseAddress(addr)
	return err == nil
}

// trimAddrs drops blank entries so a caller padding its lists with empty
// strings gets a recipient-count error (or a clean send), never an
// "invalid address" complaint about nothing.
func trimAddrs(addrs []string) []string {
	var out []string
	for _, a := range addrs {
		if t := strings.TrimSpace(a); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// senderLabel names who asked, from the server-vouched identity — never
// from the request body. It lands in every send log line so abuse (a
// compromised key spraying mail) traces back to a principal.
func senderLabel(ctx context.Context) string {
	id, ok := plugin.IdentityFromContext(ctx)
	if !ok {
		return "unknown"
	}
	switch {
	case id.Email != "":
		return id.Email + " (" + id.Kind + ")"
	case id.UserID != "":
		return id.UserID + " (" + id.Kind + ")"
	default:
		return "unknown (" + id.Kind + ")"
	}
}

// smtpHostForID recovers the relay host for the Message-ID domain when
// the sender is the production one; anything else (tests) uses a stable
// placeholder so fakes never need network-shaped config.
func smtpHostForID(sender mailSender) string {
	if s, ok := sender.(*smtpSender); ok && s.params.Host != "" {
		return s.params.Host
	}
	return "localhost"
}
