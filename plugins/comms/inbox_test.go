package main

import (
	"testing"
)

func TestLoadIMAPConfigDefaults(t *testing.T) {
	values := map[string]string{
		"COMMS_IMAP_HOST": "mail.example.com",
		"COMMS_IMAP_USER": "support@example.com",
	}
	cfg, reason := loadIMAPConfig(values, "secret")
	if reason != "" {
		t.Fatalf("reason = %q", reason)
	}
	if cfg.port != 993 || !cfg.useTLS || cfg.mailbox != "INBOX" {
		t.Fatalf("defaults = %+v, want 993/tls/INBOX", cfg)
	}
	if cfg.handler != "helpdesk.mail.receive" || cfg.address != "support@example.com" {
		t.Fatalf("routing = %+v", cfg)
	}
}

func TestLoadIMAPConfigFaults(t *testing.T) {
	for _, tc := range []struct {
		name     string
		values   map[string]string
		password string
	}{
		{"no user", map[string]string{"COMMS_IMAP_HOST": "h"}, "p"},
		{"no pass", map[string]string{"COMMS_IMAP_HOST": "h", "COMMS_IMAP_USER": "u"}, ""},
		{"bad port", map[string]string{"COMMS_IMAP_HOST": "h", "COMMS_IMAP_USER": "u", "COMMS_IMAP_PORT": "abc"}, "p"},
		{"bad tls", map[string]string{"COMMS_IMAP_HOST": "h", "COMMS_IMAP_USER": "u", "COMMS_IMAP_TLS": "maybe"}, "p"},
		{"fast poll", map[string]string{"COMMS_IMAP_HOST": "h", "COMMS_IMAP_USER": "u", "COMMS_INBOX_POLL_SECS": "5"}, "p"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, reason := loadIMAPConfig(tc.values, tc.password); reason == "" {
				t.Fatalf("%s: want a dormancy reason", tc.name)
			}
		})
	}
}
