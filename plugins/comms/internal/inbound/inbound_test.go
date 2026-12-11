package inbound

import (
	"strings"
	"testing"
)

const rawBasic = "From: Ada <ada@example.com>\r\n" +
	"To: support@example.com\r\n" +
	"Subject: VPN is down\r\n" +
	"Message-ID: <m-1@example.com>\r\n" +
	"Content-Type: text/plain; charset=utf-8\r\n" +
	"\r\n" +
	"cannot connect since 9am\r\n" +
	"-- \r\n" +
	"Ada Lovelace, IT\r\n"

func TestParseEnvelopeAndStripsSignature(t *testing.T) {
	m, err := Parse([]byte(rawBasic))
	if err != nil {
		t.Fatal(err)
	}
	if m.From != "ada@example.com" || m.Subject != "VPN is down" || m.ID != "<m-1@example.com>" {
		t.Fatalf("envelope = %+v", m)
	}
	if strings.Contains(m.Text, "Lovelace") {
		t.Fatalf("signature survived: %q", m.Text)
	}
	if !strings.Contains(m.Text, "9am") {
		t.Fatalf("body lost: %q", m.Text)
	}
}

func TestParseSynthesizesMissingID(t *testing.T) {
	raw := "From: x@example.com\r\nSubject: hi\r\nContent-Type: text/plain\r\n\r\nbody\r\n"
	m, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if m.ID == "" || !m.Synthetic {
		t.Fatalf("id = %q synthetic = %v, want a generated key", m.ID, m.Synthetic)
	}
	a, _ := Parse([]byte(raw))
	if a.ID != m.ID {
		t.Fatal("same content must hash to the same key")
	}
}

func TestSkipReasonOrder(t *testing.T) {
	loop := Message{From: "mailer@example.com", AutoSubmitted: "auto-replied", ID: "x"}
	if got := SkipReason(loop, nil, nil); got == "" {
		t.Fatal("auto-submitted must skip")
	}
	own := Message{From: "support@example.com", ID: "x"}
	if got := SkipReason(own, []string{"support@example.com"}, nil); got == "" {
		t.Fatal("own address must skip")
	}
	stranger := Message{From: "s@example.com", ID: "x"}
	if got := SkipReason(stranger, nil, []string{"friend@example.com"}); got == "" {
		t.Fatal("non-allowlisted must skip when a list exists")
	}
	if got := SkipReason(stranger, nil, nil); got != "" {
		t.Fatalf("open mailbox must proceed, got %q", got)
	}
}

func TestRouteThreadsOnKnownReply(t *testing.T) {
	known := map[string]string{"<out-1@example.com>": "ticket-9"}
	m := Message{InReplyTo: "<out-1@example.com>", ID: "x"}
	if d, ticket := Route(m, known); d != DecisionReply || ticket != "ticket-9" {
		t.Fatalf("got %v %q, want reply ticket-9", d, ticket)
	}
	m2 := Message{InReplyTo: "<unknown@example.com>", ID: "y"}
	if d, _ := Route(m2, known); d != DecisionNew {
		t.Fatalf("unknown reply-to must file new, got %v", d)
	}
}
