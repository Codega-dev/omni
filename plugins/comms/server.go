package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"strings"
	"time"
)

// Dial and send timeouts bound one comms.send call. SMTP has no
// cancellable exchange — net/smtp never takes a context — so the
// deadline on the connection is what keeps a wedged relay from holding
// a handler goroutine (and the caller's retry) forever.
const (
	smtpDialTimeout = 10 * time.Second
	smtpSendTimeout = 30 * time.Second
)

// outgoingMail is one message ready for the wire. Bcc rides the
// envelope only — buildMessage never emits a Bcc header.
type outgoingMail struct {
	FromName  string
	FromAddr  string
	To        []string
	Cc        []string
	Bcc       []string
	Subject   string
	Text      string
	HTML      string
	MessageID string
	// InReplyTo and References thread the message under earlier mail;
	// both are message-ids with their angle brackets.
	InReplyTo  string
	References []string
}

// recipients flattens the envelope: everyone the relay must deliver to.
func (m outgoingMail) recipients() []string {
	out := make([]string, 0, len(m.To)+len(m.Cc)+len(m.Bcc))
	out = append(out, m.To...)
	out = append(out, m.Cc...)
	out = append(out, m.Bcc...)
	return out
}

// mailSender delivers one message; *smtpSender satisfies it, tests
// substitute a fake so no relay is needed under `go test` — ever.
type mailSender interface {
	Send(ctx context.Context, msg outgoingMail) error
}

// smtpParams is the dialer built once at startup (see main.go). The
// sender never re-reads its config files, so a config.set cannot
// half-apply mid-process — changed values need the restart the schema
// already advertises.
type smtpParams struct {
	Host          string
	Port          int
	Username      string
	Password      string
	UseStartTLS   bool
	MaxRecipients int
}

type smtpSender struct {
	params smtpParams
}

func newSMTPSender(params smtpParams) *smtpSender {
	return &smtpSender{params: params}
}

// Send delivers msg through the configured relay. Failures are returned
// to the caller as-is: the plugin holds no retry state (that belongs in
// the future relay plugin), so a transient error here is the caller's
// signal to retry the same comms.send body.
func (s *smtpSender) Send(ctx context.Context, msg outgoingMail) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rcpts := msg.recipients()
	if len(rcpts) == 0 {
		return fmt.Errorf("comms.send: no recipients")
	}
	if s.params.MaxRecipients > 0 && len(rcpts) > s.params.MaxRecipients {
		return fmt.Errorf("comms.send: %d recipients exceeds the limit of %d",
			len(rcpts), s.params.MaxRecipients)
	}

	raw, err := buildMessage(msg)
	if err != nil {
		return err
	}

	addr := fmt.Sprintf("%s:%d", s.params.Host, s.params.Port)
	dialer := &net.Dialer{Timeout: smtpDialTimeout}
	var conn net.Conn
	if s.params.UseStartTLS {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	} else {
		// Implicit TLS on connect (port 465 style).
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, &tls.Config{ServerName: s.params.Host})
	}
	if err != nil {
		return fmt.Errorf("comms.send: dial %s: %w", addr, err)
	}
	// Bound the whole exchange; without it a relay that accepts the
	// connection and then goes quiet holds this handler forever.
	_ = conn.SetDeadline(time.Now().Add(smtpSendTimeout))

	c, err := smtp.NewClient(conn, s.params.Host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("comms.send: smtp greeting: %w", err)
	}
	defer c.Close()

	if s.params.UseStartTLS {
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(&tls.Config{ServerName: s.params.Host}); err != nil {
				return fmt.Errorf("comms.send: starttls: %w", err)
			}
		} else if s.params.Username != "" {
			// Credentials must never cross the wire in cleartext.
			return fmt.Errorf("comms.send: relay does not advertise STARTTLS")
		}
	}

	if s.params.Username != "" {
		auth := smtp.PlainAuth("", s.params.Username, s.params.Password, s.params.Host)
		if err := c.Auth(auth); err != nil {
			return fmt.Errorf("comms.send: auth: %w", err)
		}
	}

	if err := c.Mail(msg.FromAddr); err != nil {
		return fmt.Errorf("comms.send: mail from: %w", err)
	}
	for _, rcpt := range rcpts {
		if err := c.Rcpt(rcpt); err != nil {
			return fmt.Errorf("comms.send: rcpt %s: %w", rcpt, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("comms.send: data: %w", err)
	}
	if _, err := w.Write(raw); err != nil {
		_ = w.Close()
		return fmt.Errorf("comms.send: write message: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("comms.send: commit message: %w", err)
	}
	return c.Quit()
}

// newMessageID mints the Message-ID the handler reports back in
// messageId, so the logged id and the header on the wire are the same
// string. Random, not sequential: ids must not leak send volume.
func newMessageID(host string) string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("<%d@%s>", time.Now().UnixNano(), host)
	}
	return fmt.Sprintf("<%s@%s>", hex.EncodeToString(b[:]), host)
}

// buildMessage renders the MIME document. Text-only and HTML-only are
// single-part; both together become multipart/alternative with text
// first, so clients that cannot render HTML still show the plain body.
func buildMessage(msg outgoingMail) ([]byte, error) {
	from := (&mail.Address{Name: msg.FromName, Address: msg.FromAddr}).String()

	var buf bytes.Buffer
	writeHeader := func(key, value string) {
		buf.WriteString(key + ": " + value + "\r\n")
	}
	writeHeader("From", from)
	if len(msg.To) > 0 {
		writeHeader("To", strings.Join(msg.To, ", "))
	}
	if len(msg.Cc) > 0 {
		writeHeader("Cc", strings.Join(msg.Cc, ", "))
	}
	// Bcc deliberately absent: envelope-only.
	writeHeader("Subject", encodeSubject(msg.Subject))
	writeHeader("Message-ID", msg.MessageID)
	if msg.InReplyTo != "" {
		writeHeader("In-Reply-To", msg.InReplyTo)
	}
	if len(msg.References) > 0 {
		writeHeader("References", strings.Join(msg.References, " "))
	}
	writeHeader("Date", time.Now().UTC().Format(time.RFC1123Z))
	writeHeader("MIME-Version", "1.0")

	encodePart := func(contentType, body string) {
		buf.WriteString("Content-Type: " + contentType + "; charset=utf-8\r\n")
		buf.WriteString("Content-Transfer-Encoding: quoted-printable\r\n")
		buf.WriteString("\r\n")
		qp := quotedprintable.NewWriter(&buf)
		_, _ = qp.Write([]byte(body))
		_ = qp.Close()
	}

	switch {
	case msg.Text != "" && msg.HTML != "":
		boundary := "omni-" + strings.Trim(msg.MessageID, "<>") + "-alt"
		// The boundary derives from the random Message-ID, so a part
		// body colliding with it is not a realistic concern.
		writeHeader("Content-Type", `multipart/alternative; boundary="`+boundary+`"`)
		buf.WriteString("\r\n")
		buf.WriteString("--" + boundary + "\r\n")
		encodePart("text/plain", msg.Text)
		buf.WriteString("\r\n--" + boundary + "\r\n")
		encodePart("text/html", msg.HTML)
		buf.WriteString("\r\n--" + boundary + "--\r\n")
	case msg.HTML != "":
		encodePart("text/html", msg.HTML)
	default:
		encodePart("text/plain", msg.Text)
	}
	return buf.Bytes(), nil
}

// encodeSubject RFC 2047-encodes a non-ASCII subject; pure-ASCII
// subjects travel verbatim so headers stay readable in logs and traces.
func encodeSubject(subject string) string {
	for i := 0; i < len(subject); i++ {
		if subject[i] >= 0x80 {
			return mime.QEncoding.Encode("utf-8", subject)
		}
	}
	return subject
}
