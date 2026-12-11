// Package inbound is the comms plugin's inbound-email half: parsing,
// safety, and routing. The poll loop (imap.go) fetches; this file
// decides. Transport and mapping stay split: this package never names
// a ticket kind — it resolves which owner handler a message belongs to
// and hands it over with threading resolved.
//
// **invariant:** every decision function is pure (inputs in, verdict
// out); nothing here touches the network or marks anything seen. The
// loop marks seen only on owner-ok, so a failed handoff retries.
package inbound

import (
	"crypto/sha1"
	"fmt"
	"io"
	"strings"

	"github.com/emersion/go-message/mail"
)

// Message is one parsed inbound email: the fields routing and filing
// need, nothing more. Attachments ride separately in a later phase.
type Message struct {
	// ID is the Message-ID header, or a synthetic content hash when the
	// sender omitted it (mailing lists do). Either way it is the dedup
	// key — stable per content, never empty.
	ID string
	// Synthetic reports whether ID was generated (weaker dedup: a
	// reworded resend reads as new, which beats dropping legit mail).
	Synthetic bool
	From      string
	// FromName is the display name of the From header, "" when absent.
	FromName  string
	Subject   string
	Text      string
	InReplyTo string
	// References lists the ids of the References header, oldest first.
	References []string
	// AuthResults holds every Authentication-Results header value as
	// received; only one stamped by the trusted authserv-id means anything
	// (see AuthVerdict).
	AuthResults []string
	// Raw is the original message as fetched, for storage as a File.
	Raw []byte
	// AutoSubmitted carries the RFC 3834 marker (vacation loops, DSNs).
	AutoSubmitted string
	// Attachments rode along: extracted files with their safety reading.
	Attachments []Attachment
	// Skipped names parts left out (caps, counts) and why: omission is
	// always visible downstream, never silent.
	Skipped []Skipped
}

// Parse reads a raw RFC 5322 message into Message: envelope addresses,
// the first text/plain part (HTML-only falls back to stripped text),
// and the threading headers. A body that is only attachments reads as
// empty text — the owner files a stub the agent triages, never a drop.
// Parse reads a raw RFC 5322 message into Message with DefaultLimits:
// envelope, first text/plain bodies, threading headers, and extracted
// attachments in a single walk. A body that is only attachments reads
// as empty text — the owner files a stub the agent triages, never a
// drop.
func Parse(raw []byte) (Message, error) {
	return ParseWithLimits(raw, DefaultLimits())
}

// ParseWithLimits is Parse with an explicit attachment envelope for
// tests and tightened mailboxes.
func ParseWithLimits(raw []byte, lim Limits) (Message, error) {
	r, err := mail.CreateReader(strings.NewReader(string(raw)))
	if err != nil {
		return Message{}, fmt.Errorf("inbound: parse: %w", err)
	}
	h := r.Header
	var m Message
	if id, err := h.Text("Message-ID"); err == nil {
		m.ID = strings.TrimSpace(id)
	}
	if froms, err := h.AddressList("From"); err == nil && len(froms) > 0 {
		m.From = strings.ToLower(strings.TrimSpace(froms[0].Address))
		m.FromName = strings.TrimSpace(froms[0].Name)
	}
	if subj, err := h.Text("Subject"); err == nil {
		m.Subject = strings.TrimSpace(subj)
	}
	if irt, err := h.Text("In-Reply-To"); err == nil {
		m.InReplyTo = strings.TrimSpace(irt)
	}
	if refs, err := h.Text("References"); err == nil {
		m.References = strings.Fields(refs)
	}
	m.AuthResults = h.Header.Values("Authentication-Results")
	if as, err := h.Text("Auto-Submitted"); err == nil {
		m.AutoSubmitted = strings.ToLower(strings.TrimSpace(as))
	}
	var text strings.Builder
	var total int64
	partCount := 0
	for {
		part, err := r.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return Message{}, fmt.Errorf("inbound: part: %w", err)
		}
		ct := part.Header.Get("Content-Type")
		lower := strings.ToLower(strings.TrimSpace(ct))
		if strings.HasPrefix(lower, "text/plain") {
			// Attachment-dispositioned text (a .txt or .log file) is a
			// file, not body: the disposition decides, not the type.
			if _, ok := part.Header.(*mail.AttachmentHeader); !ok {
				body, err := io.ReadAll(part.Body)
				if err != nil {
					return Message{}, fmt.Errorf("inbound: body: %w", err)
				}
				text.Write(body)
				continue
			}
		} else if strings.HasPrefix(lower, "text/") {
			// HTML and other inline text alternatives are not body and
			// not evidence: drain (capped) and skip without a note.
			if _, ok := part.Header.(*mail.AttachmentHeader); !ok {
				if _, derr := io.Copy(io.Discard, io.LimitReader(part.Body, lim.MaxPartBytes)); derr != nil {
					return Message{}, fmt.Errorf("inbound: body: %w", derr)
				}
				continue
			}
		}
		att, skip, done, err := collectPart(part, lim, &total, &partCount)
		if err != nil {
			return Message{}, err
		}
		if done {
			continue
		}
		if skip != nil {
			m.Skipped = append(m.Skipped, *skip)
			continue
		}
		m.Attachments = append(m.Attachments, *att)
	}
	m.Text = StripSignature(text.String())
	if m.ID == "" {
		m.ID = "generated-" + contentHash(m.From, m.Subject, m.Text)
		m.Synthetic = true
	}
	return m, nil
}

// StripSignature cuts the sender's signature block: the RFC 3676
// "-- " delimiter line and, failing that, common client footers. What
// remains is what the owner files — signatures triage as noise.
func StripSignature(text string) string {
	lines := strings.Split(text, "\n")
	cut := len(lines)
	for i, l := range lines {
		if strings.TrimRight(l, "\r") == "-- " {
			cut = i
			break
		}
	}
	out := strings.TrimSpace(strings.Join(lines[:cut], "\n"))
	return strings.Trim(out, "\r\n ")
}

func contentHash(parts ...string) string {
	h := sha1.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return fmt.Sprintf("%x", h.Sum(nil))[:16]
}

// SkipReason reports why a message must not be processed, or "" to
// proceed. Order matters: protocol loops first (they can generate
// mail), identity second, policy last.
func SkipReason(m Message, ownAddrs []string, allowlist []string) string {
	if m.AutoSubmitted != "" && m.AutoSubmitted != "no" {
		return "auto-submitted loop protection"
	}
	for _, own := range ownAddrs {
		if own != "" && strings.EqualFold(m.From, own) {
			return "own address loop protection"
		}
	}
	if len(allowlist) > 0 {
		for _, a := range allowlist {
			if strings.EqualFold(m.From, strings.TrimSpace(a)) {
				return ""
			}
		}
		return "sender not allowlisted"
	}
	return ""
}

// Decision is the routing verdict for one message.
type Decision int

const (
	// DecisionNew files a fresh ticket from subject + body.
	DecisionNew Decision = iota
	// DecisionReply threads onto the ticket that owns InReplyTo.
	DecisionReply
)

// Route resolves new vs. reply: InReplyTo, or failing that any
// References id, naming a known message with a ticket threads; anything
// else files. knownIDs maps the comm log's message-ids (both
// directions) to ticket ids — the loop feeds it per batch. The nearest
// ancestor wins: InReplyTo first, then References newest to oldest.
func Route(m Message, knownIDs map[string]string) (Decision, string) {
	if id, ticket := ThreadParent(m, knownIDs); id != "" {
		return DecisionReply, ticket
	}
	return DecisionNew, ""
}

// ThreadParent names the known message m answers and its ticket, or
// "" when none of its threading ids is known.
func ThreadParent(m Message, knownIDs map[string]string) (id, ticket string) {
	cands := []string{strings.TrimSpace(m.InReplyTo)}
	for i := len(m.References) - 1; i >= 0; i-- {
		cands = append(cands, m.References[i])
	}
	for _, c := range cands {
		if c == "" {
			continue
		}
		if t, ok := knownIDs[c]; ok {
			return c, t
		}
	}
	return "", ""
}
