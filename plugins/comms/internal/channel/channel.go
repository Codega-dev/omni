// Package channel routes comms.send across transports: email (SMTP,
// live), sms (Twilio), and whatsapp (Meta Cloud API). Each transport
// implements Backend; the router enforces per-channel contracts
// (single recipient for phone channels, template rules) before anything
// touches a provider. Unconfigured backends are absent, not failing —
// the router reports "channel not configured" so the operator sees
// exactly which credential is missing.
//
// Cost note: SMS and WhatsApp bill per message, unlike SMTP. Every send
// logs the server-vouched caller identity (the existing comms audit),
// and phone channels accept exactly one recipient per call, so a
// compromised key sprays one paid message per call, never a broadcast.
//
// **invariant:** backends are pure HTTP with injected transports — no
// globals, no ambient credentials; tests run fully offline.
package channel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"text/template"
	"time"
)

// Outgoing is one routed message: the validated caller request.
type Outgoing struct {
	To       []string
	Subject  string
	Text     string
	Template string
	Vars     map[string]any
}

// Backend sends through one provider and returns its message id.
type Backend interface {
	Name() string
	Send(ctx context.Context, msg Outgoing) (string, error)
}

// Router holds the configured backends by channel name.
type Router struct {
	backends map[string]Backend
}

// NewRouter builds the router over backends (nil entries skipped).
func NewRouter(backends ...Backend) *Router {
	r := &Router{backends: map[string]Backend{}}
	for _, b := range backends {
		if b != nil {
			r.backends[b.Name()] = b
		}
	}
	return r
}

// Channels lists the configured channel names, sorted for stable logs.
func (r *Router) Channels() []string {
	out := make([]string, 0, len(r.backends))
	for name := range r.backends {
		out = append(out, name)
	}
	sortStrings(out)
	return out
}

// Has reports whether channel is configured.
func (r *Router) Has(channel string) bool {
	_, ok := r.backends[channel]
	return ok
}

// Send validates the channel contract and dispatches: phone channels
// take exactly one recipient (provider APIs are single-target), and a
// template must render before anything sends.
func (r *Router) Send(ctx context.Context, channel string, msg Outgoing, render func(Outgoing) (subject, text string, err error)) (string, error) {
	b, ok := r.backends[channel]
	if !ok {
		return "", fmt.Errorf("channel %q is not configured", channel)
	}
	if channel == "sms" || channel == "whatsapp" {
		if len(msg.To) != 1 {
			return "", fmt.Errorf("channel %q takes exactly one recipient, got %d", channel, len(msg.To))
		}
	}
	if msg.Template != "" {
		if render == nil {
			return "", fmt.Errorf("channel %q: no template store configured", channel)
		}
		subject, text, err := render(msg)
		if err != nil {
			return "", err
		}
		msg.Subject, msg.Text = subject, text
	}
	return b.Send(ctx, msg)
}

// Template is one stored template: subject and body with
// {{.var}} holes filled from the call's vars.
type Template struct {
	Subject string
	Text    string
}

// Render fills name from store with vars. Missing templates and missing
// vars fail closed (Option missingkey=error): a typo must never send a
// half-rendered message, and on WhatsApp an unapproved shape bills for
// nothing because nothing goes out.
func Render(store map[string]Template, name string, vars map[string]any) (subject, text string, err error) {
	t, ok := store[name]
	if !ok {
		return "", "", fmt.Errorf("unknown template %q", name)
	}
	if vars == nil {
		vars = map[string]any{}
	}
	subject, err = renderText("subject", t.Subject, vars)
	if err != nil {
		return "", "", err
	}
	text, err = renderText("body", t.Text, vars)
	if err != nil {
		return "", "", err
	}
	return subject, text, nil
}

func renderText(name, body string, vars map[string]any) (string, error) {
	t, err := template.New(name).Option("missingkey=error").Parse(body)
	if err != nil {
		return "", fmt.Errorf("template %s: %w", name, err)
	}
	var sb strings.Builder
	if err := t.Execute(&sb, vars); err != nil {
		return "", fmt.Errorf("template %s: %w", name, err)
	}
	return sb.String(), nil
}

// httpDo posts a JSON document with bearer auth and decodes the reply.
func httpDo(ctx context.Context, transport *http.Client, url, token string, body any, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("build: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := transport.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(payload)))
	}
	if out != nil {
		if err := json.Unmarshal(payload, out); err != nil {
			return fmt.Errorf("decode: %w", err)
		}
	}
	return nil
}

// TwilioConfig addresses one Twilio sender number.
type TwilioConfig struct {
	AccountSID string
	AuthToken  string
	From       string
	// BaseURL overrides the API root in tests (httptest server).
	BaseURL string
	HTTP    *http.Client
}

// smsBackend sends via Twilio's Messages API (form-encoded, basic auth).
type smsBackend struct {
	cfg  TwilioConfig
	http *http.Client
}

// NewSMSBackend builds the sms channel; nil config (no SID) means the
// channel stays unconfigured.
func NewSMSBackend(cfg TwilioConfig) Backend {
	if cfg.AccountSID == "" || cfg.AuthToken == "" || cfg.From == "" {
		return nil
	}
	httpc := cfg.HTTP
	if httpc == nil {
		httpc = &http.Client{Timeout: 30 * time.Second}
	}
	return &smsBackend{cfg: cfg, http: httpc}
}

func (b *smsBackend) Name() string { return "sms" }

func (b *smsBackend) Send(ctx context.Context, msg Outgoing) (string, error) {
	base := b.cfg.BaseURL
	if base == "" {
		base = "https://api.twilio.com"
	}
	endpoint := strings.TrimSuffix(base, "/") + "/2010-04-01/Accounts/" + b.cfg.AccountSID + "/Messages.json"
	form := url.Values{"To": {msg.To[0]}, "From": {b.cfg.From}, "Body": {msg.Text}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(b.cfg.AccountSID, b.cfg.AuthToken)
	resp, err := b.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("sms: read: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("sms: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(payload)))
	}
	var out struct {
		SID string `json:"sid"`
	}
	if err := json.Unmarshal(payload, &out); err != nil || out.SID == "" {
		return "", fmt.Errorf("sms: no sid in reply")
	}
	return out.SID, nil
}

// WhatsAppConfig addresses one Meta Cloud API phone number.
type WhatsAppConfig struct {
	PhoneID string
	Token   string
	// BaseURL overrides the graph root in tests.
	BaseURL string
	HTTP    *http.Client
}

// whatsappBackend sends via the Cloud API: template messages when the
// caller named one (rendered text rides the template's body slot is the
// caller's contract to keep approved), plain text otherwise. Plain text
// outside Meta's 24h service window is rejected provider-side — the
// error surfaces verbatim so the caller learns the window rule.
type whatsappBackend struct {
	cfg  WhatsAppConfig
	http *http.Client
}

// NewWhatsAppBackend builds the whatsapp channel; nil config (no token)
// leaves the channel unconfigured.
func NewWhatsAppBackend(cfg WhatsAppConfig) Backend {
	if cfg.PhoneID == "" || cfg.Token == "" {
		return nil
	}
	httpc := cfg.HTTP
	if httpc == nil {
		httpc = &http.Client{Timeout: 30 * time.Second}
	}
	return &whatsappBackend{cfg: cfg, http: httpc}
}

func (b *whatsappBackend) Name() string { return "whatsapp" }

func (b *whatsappBackend) Send(ctx context.Context, msg Outgoing) (string, error) {
	base := b.cfg.BaseURL
	if base == "" {
		base = "https://graph.facebook.com/v21.0"
	}
	endpoint := strings.TrimSuffix(base, "/") + "/" + b.cfg.PhoneID + "/messages"
	body := map[string]any{"messaging_product": "whatsapp", "to": msg.To[0]}
	if msg.Template != "" {
		body["type"] = "template"
		body["template"] = map[string]any{
			"name": msg.Template, "language": map[string]any{"code": "en_US"},
		}
	} else {
		body["type"] = "text"
		body["text"] = map[string]any{"body": msg.Text}
	}
	var out struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := httpDo(ctx, b.http, endpoint, b.cfg.Token, body, &out); err != nil {
		return "", fmt.Errorf("whatsapp: %w", err)
	}
	if len(out.Messages) == 0 || out.Messages[0].ID == "" {
		return "", fmt.Errorf("whatsapp: no message id in reply")
	}
	return out.Messages[0].ID, nil
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
