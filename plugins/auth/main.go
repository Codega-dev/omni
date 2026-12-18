// Command auth is omni's issuance plugin: every way a bearer comes into
// existence except the operator token. The server keeps validating
// (Issuer secret, Authenticator, permission_version staleness); this
// plugin resolves verified external identities to core Users rows and the
// server mints. The plugin never signs anything.
//
// Handlers (v1):
//
//	auth.describe        {}                                    -> {connections: [...]}
//	auth.resolve         {provider, subject, email, verified}  -> {user_id, kind}
//	auth.email.start     {email}                               -> {ok}
//	auth.email.complete  {email, code}                         -> {user_id, kind}
//	auth.email.sign.*    a signing code for the signed-in account (handlers.go)
//	auth.{ad,local,totp,webauthn,saml}.*  (stubs)              -> error: not implemented
//
// Implemented drivers: oidc (generic: Google, Entra, Keycloak via
// AUTH_OIDC_PROVIDERS), email (OTP via comms). Stub families (ad, local,
// totp, webauthn, saml) register honest refusals until a customer asks.
//
// Configuration comes from /etc/omni/auth-plugin.ini (production) or
// configs/auth-plugin.ini (dev fallback), read directly — never from the
// environment. The exceptions are secrets (OIDC client secrets,
// AD bind password), which arrive via the secret manager when they carry
// passwords; the ini carries no secrets.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"example.com/omni/plugin"
)

//go:embed auth.dsl
var authVocabulary string

func main() {
	repoAnchor = plugin.RepoDirFromArgs(os.Args[1:])
	// Non-secret config first: ini file or hardcoded dev defaults.
	// Secrets come from the plugin's secrets file; the environment is
	// ignored.
	cfg, secrets, cfgReason := loadAuthConfig()
	if cfgReason != "" {
		log.Printf("auth plugin: %s", cfgReason)
	}

	creds, err := plugin.Connect("auth-plugin", plugin.ConnectConfigFrom(cfg.Endpoint, secrets, os.Args[1:]))
	if err != nil {
		log.Fatalf("auth plugin: credentials: %v", err)
	}

	p, err := plugin.New(creds)
	if err != nil {
		log.Fatalf("auth plugin: %v", err)
	}
	p.Name = "auth"
	// Declared manifest (permissions.txt beside the binary or module root):
	// what this plugin needs beyond its own fragment tables. Announced at
	// registration and recorded on the Plugins row; an operator materialises
	// it by approving the AccessRequests ticket the server files for the
	// plugin (see docs/kb/plugins.md "Permissions").
	if grants, err := plugin.PermissionsFromDir(""); err != nil {
		log.Printf("auth plugin: permissions: %v", err)
	} else {
		p.Permissions = grants
	}
	// Single owner of identity resolution. Same-identity takeover covers
	// restarts: a displaced session exits outright so two resolvers can
	// never race findOrLink into duplicate users.
	p.HandlerMode = plugin.ModeExclusive
	// The fragment rides the registration frame as a proposal; the server
	// records it and an operator approves via POST /schema/apply. Until
	// then the server reports needs-schema — its finding, not ours.
	p.Schema = authVocabulary

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := declareConfig(p, cfg); err != nil {
		// Missing schema ini (wrong working directory, undeployed
		// file) never fixes itself — register dark with the reason.
		log.Printf("auth plugin: config schema: %v — registering as unconfigured", err)
		if rerr := p.RunUnconfigured(ctx, "config schema: %v", err); rerr != nil && rerr != context.Canceled {
			log.Fatalf("auth plugin: %v", rerr)
		}
		return
	}

	if cfgReason != "" {
		// Configuration faults never fix themselves: report on the
		// registration row, don't crash-loop.
		log.Printf("auth plugin: %s — registering as unconfigured", cfgReason)
		if rerr := p.RunUnconfigured(ctx, "%s", cfgReason); rerr != nil && rerr != context.Canceled {
			log.Fatalf("auth plugin: %v", rerr)
		}
		return
	}

	if _, err := parseOIDCProviders(cfg.OIDCProvidersRaw); err != nil {
		log.Printf("auth plugin: %s — registering as unconfigured", err)
		if rerr := p.RunUnconfigured(ctx, "%s", err); rerr != nil && rerr != context.Canceled {
			log.Fatalf("auth plugin: %v", rerr)
		}
		return
	}

	eng, reason := buildEngine(ctx, p, cfg, creds.Endpoint, creds.APIKey)
	if reason != "" {
		log.Printf("auth plugin: %s — registering as unconfigured", reason)
		if rerr := p.RunUnconfigured(ctx, "%s", reason); rerr != nil && rerr != context.Canceled {
			log.Fatalf("auth plugin: %v", rerr)
		}
		return
	}
	eng.registerHandlers(p)

	// SCIM mapping sweep: reconcile every mapped connection once at
	// startup and every 10 minutes after (see scimreconcile.go). Group
	// writes trigger their connection's apply inline; the sweep covers
	// mapping edits, missed pushes, and restarts.
	go eng.runSCIMSweepLoop(ctx)

	enabled := eng.registry.List()
	log.Printf("auth plugin: connecting to %s (%d connections)", creds.Endpoint, len(enabled))
	for _, c := range enabled {
		log.Printf("auth plugin: connection %s (%s) enabled=%v %s", c.Name, c.Type, c.Enabled, c.Detail)
	}
	if err := p.Run(ctx); err != nil && err != context.Canceled {
		log.Fatalf("auth plugin: %v", err)
	}
}

// buildEngine wires drivers per config. OIDC discovery failures are
// per-driver (reported in describe), never fatal. With zero usable
// drivers it returns a reason for RunUnconfigured — an issuance plugin
// with nothing to issue must say so on its row.
func buildEngine(ctx context.Context, p *plugin.Plugin, cfg Config, omniEndpoint, apiKey string) (*engine, string) {
	reg := NewRegistry()
	resolver := NewResolver(p)
	eng := &engine{registry: reg, resolver: resolver}
	enabled := cfg.enabledDrivers()

	if enabled["email"] {
		send, serr := commsSender(omniEndpoint, apiKey)
		if serr != nil {
			log.Printf("auth plugin: email sender unavailable: %v", serr)
		}
		eng.email = newEmailDriver(cfg, send)
		reg.Add("email", eng.email)
	}

	if enabled["oidc"] {
		specs, _ := parseOIDCProviders(cfg.OIDCProvidersRaw)
		if len(specs) == 0 {
			log.Printf("auth plugin: oidc driver enabled but AUTH_OIDC_PROVIDERS is empty")
		}
		for _, spec := range specs {
			// The redirect URL arrives per flow from the server's thin
			// /auth router (it owns OAUTH_REDIRECT_BASE); the plugin
			// never derives it.
			d := newOIDCDriver(ctx, spec, cfg.oidcClientSecret(spec.Name))
			reg.Add(spec.Name, d)
		}
	}

	// Stub families: always registered (names taken, refusals explicit),
	// never enabled. See stubs.go for per-family promotion rules.
	reg.Add("ad", newADStub(cfg))
	reg.Add("local", newLocalStub())
	reg.Add("totp", newTOTPStub())
	reg.Add("webauthn", newWebAuthnStub())
	reg.Add("backup-codes", newBackupStub())
	reg.Add("saml", newSAMLStub())

	usable := 0
	for _, c := range reg.List() {
		if c.Enabled {
			usable++
		}
	}
	if usable == 0 {
		return nil, "no usable connections: enable oidc (AUTH_OIDC_PROVIDERS) or email, or configure a stub's phase"
	}
	return eng, ""
}

// commsSender returns a sender that delivers OTP codes through the comms
// plugin's comms.send handler — the same shape as relay's newPluginCaller
// reaching git.readdir. No direct plugin-to-plugin addressing: every hop
// goes through the server, which authenticates us with our own API key and
// vouches our plugin-kind identity to comms. A 503 (comms not registered)
// surfaces as a send failure the caller reports, never a silent drop.
func commsSender(omniEndpoint, apiKey string) (sender, error) {
	u, err := url.Parse(strings.TrimSpace(omniEndpoint))
	if err != nil {
		return nil, fmt.Errorf("parse endpoint: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("endpoint %q needs a scheme and host", omniEndpoint)
	}
	base := u.Scheme + "://" + u.Host
	client := &http.Client{Timeout: 35 * time.Second}
	return func(ctx context.Context, to, subject, text string) error {
		raw, _ := json.Marshal(map[string]any{
			"to":      []string{to},
			"subject": subject,
			"text":    text,
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			base+"/plugin/comms.send", bytes.NewReader(raw))
		if err != nil {
			return fmt.Errorf("build request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("comms.send: %w", err)
		}
		defer resp.Body.Close()
		payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("comms.send: server %d: %s", resp.StatusCode, strings.TrimSpace(string(payload)))
		}
		return nil
	}, nil
}
