// Command comms is omni's communications plugin: outbound delivery
// (comms.send, email live) plus inbound mailbox polling that routes mail
// to owner handlers (helpdesk.mail.receive). Sending is a CAPABILITY,
// not a domain: the caller already knows what the message is for.
// Anything that must survive a restart beyond the thread store —
// schedules, retries, digests — belongs in relay, not here.
//
// Handlers:
//
//	comms.send  { channel?, to[], cc?, bcc?, subject, text?, body?, html? } -> { messageId, accepted }
//
// Inbound is configured, not handled: one converged CommMailboxes row
// maps the polled address to its owner route; arrivals call that route
// through the server proxy and advance Seen only on owner-ok.
//
// Handlers:
//
//	comms.send  { channel?, to[], cc?, bcc?, subject, text?, body?, html? } -> { messageId, accepted }
//
// The channel/template/vars fields are the long-term comms.send surface
// shared with future channels (SMS, push). v1 implements the email subset:
// channel must be empty or "email", and template is rejected — stored
// templates are a later phase with a .dsl proposal of their own.
//
// Configuration comes from /etc/omni/comms-plugin.ini (production) or
// configs/comms-plugin.ini (dev fallback), read directly — never from the
// environment. The four secrets live in /etc/omni/comms-plugin.secrets
// (0600; configs/comms-plugin.secrets in dev), read as a file like the ini,
// and never appear in the ini file:
//
//	COMMS_SMTP_PASSWORD   SMTP relay auth password.
//	COMMS_IMAP_PASSWORD   inbox account password.
//	COMMS_TWILIO_TOKEN    Twilio auth token for the sms channel.
//	COMMS_WHATSAPP_TOKEN  Meta access token for the whatsapp channel.
//
//	COMMS_SMTP_HOST       SMTP relay hostname. Required — without it (or
//	                       COMMS_FROM_ADDRESS) the plugin registers as
//	                       needs-configuration rather than pretending to work.
//	COMMS_SMTP_PORT       relay port (default 587).
//	COMMS_SMTP_USERNAME   auth username; empty means no auth.
//	COMMS_FROM_ADDRESS    envelope + header From. Required.
//	COMMS_FROM_NAME       display name for the From header.
//	COMMS_MAX_RECIPIENTS  per-call recipient cap (default 50).
//	COMMS_USE_STARTTLS    true (default): plain dial + STARTTLS upgrade
//	                       (ports 587/25). false: implicit TLS on connect
//	                       (port 465 style).
package main

import (
	"context"
	_ "embed"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"example.com/omni-plugin-comms/internal/inbound"
	"example.com/omni-plugin-comms/internal/scan"
	"example.com/omni-plugin-comms/internal/upload"
	"example.com/omni/plugin"
)

//go:embed comms.dsl
var vocabulary string

func main() {
	repoAnchor = plugin.RepoDirFromArgs(os.Args[1:])
	// Non-secret config first: ini file or hardcoded dev defaults.
	// The four secrets come from the plugin's secrets file; the
	// environment is ignored.
	cfg, values, secrets, cfgReason := loadCommsConfig()

	creds, err := plugin.Connect("comms-plugin", plugin.ConnectConfigFrom(cfg.Endpoint, secrets, os.Args[1:]))
	if err != nil {
		log.Fatalf("comms plugin: credentials: %v", err)
	}

	p, err := plugin.New(creds)
	if err != nil {
		log.Fatalf("comms plugin: %v", err)
	}
	p.Name = "comms"
	// Declared manifest (permissions.txt beside the binary or module root):
	// what this plugin needs beyond its own fragment tables. Announced at
	// registration and recorded on the Plugins row; an operator approves
	// it through an AccessRequests ticket.
	if grants, err := plugin.PermissionsFromDir(""); err != nil {
		log.Printf("comms plugin: permissions: %v", err)
	} else {
		p.Permissions = grants
	}
	// Role templates (roles.txt beside the binary or module root): the
	// tenant roles instantiated per group when the operator enables the
	// module for it. Announced at registration and recorded as
	// declared_roles; never instantiated at root.
	if roles, err := plugin.RolesFromDir(""); err != nil {
		log.Printf("comms plugin: roles: %v", err)
	} else {
		p.SetRoles(roles)
	}
	p.Version = "0.2.0"
	p.Schema = vocabulary
	// Exclusive: the inbox poll owns the Seen cursor, so a second
	// registrant would double-deliver. At channel volumes the send path
	// needs no load balancing.
	p.HandlerMode = plugin.ModeExclusive
	declareConfig(p, cfg)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if cfgReason != "" {
		// A missing or uninterpretable value never fixes itself, so
		// report it on the registration row where an operator can see
		// it, rather than crash-looping under systemd where nothing
		// surfaces.
		runUnconfigured(ctx, p, "%s", cfgReason)
		return
	}

	srv := newServer(
		newSMTPSender(smtpParams{
			Host:          cfg.SMTPHost,
			Port:          cfg.SMTPPort,
			Username:      cfg.SMTPUsername,
			Password:      cfg.SMTPPassword,
			UseStartTLS:   cfg.UseStartTLS,
			MaxRecipients: cfg.MaxRecipients,
		}),
		cfg.FromAddress,
		cfg.FromName,
		cfg.MaxRecipients,
	)
	p.Handle("comms.send", srv.send)
	srv.threadLog = p.Client
	p.Handle("comms.comment.send", srv.commentSend)
	p.Handle("comms.conversation.parties", srv.parties)
	p.Handle("comms.message.raw", srv.messageRaw)
	subscribeMentions(p, newMentionMailer(srv, p.Client, cfg.AppURL))
	srv.router = buildRouter(cfg)
	srv.templateOf = templateLookup(p.Client)

	// Inbound is dormant without an IMAP host: sends still register and
	// work, and the operator sees exactly which half is missing. A bad
	// inbox config logs and stays dormant — it never takes sending down
	// with it.
	startInboxIfConfigured(ctx, p, srv, cfg, values)

	log.Printf("comms plugin: connecting to %s (relay %s:%d)", creds.Endpoint, cfg.SMTPHost, cfg.SMTPPort)
	if err := p.Run(ctx); err != nil && err != context.Canceled {
		log.Fatalf("comms plugin: %v", err)
	}
}

// startInboxIfConfigured converges the mailbox row and starts the poll
// loop when COMMS_IMAP_HOST is set. Every fault path logs and returns:
// inbound is additive, never load-bearing for sends. values is the ini
// map loadCommsConfig already read, so the strict validation below sees
// the same source without re-reading the file.
func startInboxIfConfigured(ctx context.Context, p *plugin.Plugin, srv *server, cfg Config, values map[string]string) {
	if cfg.IMAPHost == "" {
		log.Print("comms plugin: inbox dormant (COMMS_IMAP_HOST unset)")
		return
	}
	icfg, reason := loadIMAPConfig(values, cfg.IMAPPassword)
	if reason != "" {
		log.Printf("comms plugin: inbox dormant: %s", reason)
		return
	}
	box, err := convergeMailbox(ctx, p.Client, icfg.address, icfg.handler, cfg.InboxGroupID, cfg.InboxTicketKind)
	if err != nil {
		log.Printf("comms plugin: inbox dormant: %v", err)
		return
	}
	src, err := inbound.NewIMAPSource(inbound.IMAPConfig{
		Host: icfg.host, Port: icfg.port, Username: icfg.username,
		Password: icfg.password, UseTLS: icfg.useTLS, Mailbox: icfg.mailbox,
	})
	if err != nil {
		log.Printf("comms plugin: inbox dormant: %v", err)
		return
	}
	call, err := newPluginCaller(cfg.Endpoint, p.Client.APIKey())
	if err != nil {
		log.Printf("comms plugin: inbox dormant: %v", err)
		return
	}
	own := []string{icfg.address, cfg.FromAddress}
	log.Printf("comms plugin: polling %s -> %s every %s", icfg.address, box.handler, icfg.interval)
	scanner := scan.NewForkScanner(scan.Config{Bin: clamscanBin(cfg)})
	uploader := upload.Client{GraphQL: gqlDo{c: p.Client}, HTTP: &http.Client{Timeout: 60 * time.Second}}
	in := &inbox{
		client: p.Client, call: call, box: box, scanner: scanner, up: uploader,
		set:   inboxSettings{authservID: cfg.AuthservID, maxPerSenderHour: cfg.InboxMaxNewPerSenderHour},
		now:   time.Now,
		flood: newFloodGate(),
	}
	go pollLoop(ctx, src, in, own, icfg.interval)
}

// runUnconfigured registers with no handlers and the reason on the plugin's
// row, so the operator GUI can say why sending is unavailable. Routing
// never reaches a plugin in this state, so it cannot take a call it would
// only fail.
func runUnconfigured(ctx context.Context, p *plugin.Plugin, format string, args ...any) {
	log.Printf("comms plugin: "+format+" — registering as unconfigured", args...)
	if err := p.RunUnconfigured(ctx, format, args...); err != nil && err != context.Canceled {
		log.Fatalf("comms plugin: %v", err)
	}
}
