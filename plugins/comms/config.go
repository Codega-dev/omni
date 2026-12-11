package main

import (
	"log"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"example.com/omni-plugin-comms/internal/channel"
	"example.com/omni/plugin"
)

// Defaults for the comms plugin. The SMTP relay and From address have no
// usable default: without them the plugin registers as needs-configuration
// rather than pretending to work. Everything else falls back to the
// documented dev-install value when the ini file leaves it unset.
const (
	defaultEndpoint      = "http://localhost:8080/query"
	defaultSMTPPort      = 587
	defaultMaxRecipients = 50

	defaultIMAPPort     = 993
	defaultIMAPMailbox  = "INBOX"
	defaultInboxHandler = "helpdesk.mail.receive"
	defaultInboxPollSec = 60
	defaultClamscanBin  = "clamscan"

	defaultInboxMaxNewPerSenderHour = 20
)

// commsConfigProd is the RPM-installed file. commsOverlayPaths are the
// per-dev GUI-save targets (gitignored *.local.ini, one spelling per
// plausible CWD): saves in dev land here, never in the checked-in file
// below. commsBasePaths are the shipped read-only sources the schema
// derives from. Production first, then the repo fallback for dev; the
// third entries cover `go run .` from inside plugins/comms.
const commsConfigProd = "/etc/omni/comms-plugin.ini"

// repoAnchor is the omni checkout the dev supervisor built this plugin from,
// parsed from --repo-dir in main (empty in production and in single-project
// dev). A `dev --all` project server runs its plugins in the project's own
// directory, where the relative configs/ paths below do not exist; without
// the anchor the shipped ini is never found and the plugin exits on "no
// schema file".
var repoAnchor string

// commsOverlays puts the repo-anchored candidate first (see repoAnchor). Callers use
// this, never commsOverlayPaths directly.
func commsOverlays() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "comms-plugin.local.ini"), commsOverlayPaths...)
}

// commsBases puts the repo-anchored candidate first (see repoAnchor). Callers use
// this, never commsBasePaths directly.
func commsBases() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "comms-plugin.ini"), commsBasePaths...)
}

var commsOverlayPaths = []string{
	"configs/comms-plugin.local.ini",
	"../../configs/comms-plugin.local.ini",
}

var commsBasePaths = []string{
	"configs/comms-plugin.ini",
	"../../configs/comms-plugin.ini",
}

// Config is the validated runtime configuration.
//
// Separation rule: every field comes from a file (or a hardcoded default)
// — never from the environment. The four secrets (SMTPPassword,
// IMAPPassword, TwilioToken, WhatsAppToken) come from the plugin's own
// secrets file (/etc/omni/comms-plugin.secrets, 0600; configs/ copy in
// dev) and never from the ini file.
type Config struct {
	Endpoint string

	SMTPHost      string
	SMTPPort      int
	SMTPUsername  string
	SMTPPassword  string
	FromAddress   string
	FromName      string
	MaxRecipients int
	UseStartTLS   bool

	IMAPHost      string
	IMAPPort      int
	IMAPUser      string
	IMAPPassword  string
	IMAPUseTLS    bool
	IMAPMailbox   string
	InboxAddress  string // raw; "" means poll the IMAP user address
	InboxHandler  string // raw; "" means defaultInboxHandler
	InboxPollSecs int
	ClamscanBin   string // raw; "" means defaultClamscanBin from PATH

	// AuthservID is the authserv-id of the receiving server whose
	// Authentication-Results header is trusted; empty reads every
	// message's verdict as none.
	AuthservID string
	// InboxMaxNewPerSenderHour caps how many messages one sender may
	// file per hour; over the cap is skipped with a log line.
	InboxMaxNewPerSenderHour int
	// AppURL is the app's base URL; mention mail appends a notice's
	// action link to it. Empty sends the bare link.
	AppURL string
	// InboxGroupID and InboxTicketKind are the mailbox's filing target.
	InboxGroupID    string
	InboxTicketKind string

	TwilioSID       string
	TwilioToken     string
	TwilioFrom      string
	WhatsAppPhoneID string
	WhatsAppToken   string
}

// loadCommsConfig reads the config file, applies dev defaults, and
// overlays the four secrets from the plugin's secrets file. A non-empty
// return reason names the SMTP configuration fault the operator must fix;
// the caller reports it via RunUnconfigured instead of exiting. The
// returned map is the ini pairs actually read, threaded to the inbox
// starter so the dormant-half validation reuses the same source without
// re-reading. The secrets map is returned too, for the enrol token.
func loadCommsConfig() (Config, map[string]string, map[string]string, string) {
	files := plugin.ResolveIniFiles(commsConfigProd, commsOverlays(), nil, commsBases())
	return loadCommsConfigAt(files.Read, plugin.SecretsPaths("comms-plugin", ""))
}

// loadCommsConfigAt is loadCommsConfig over explicit file lists: iniPaths
// merge (earlier wins), secretPaths contribute their first existing file.
func loadCommsConfigAt(iniPaths, secretPaths []string) (Config, map[string]string, map[string]string, string) {
	values := plugin.ReadConfigMerged(iniPaths...)
	secrets := plugin.ReadSecrets(secretPaths...)
	cfg, reason := loadCommsConfigFrom(values, secrets)
	return cfg, values, secrets, reason
}

// loadCommsConfigFrom is the pure core of loadCommsConfig: values holds
// the ini pairs, secrets the pairs of the secrets file. A secret present
// in values is ignored — secrets never come from the ini file. Exported
// only for tests.
func loadCommsConfigFrom(values map[string]string, secrets map[string]string) (Config, string) {
	get := func(key string) string {
		return strings.TrimSpace(values[key])
	}

	endpoint := get("OMNI_ENDPOINT")
	if endpoint == "" {
		endpoint = defaultEndpoint
	}

	imapPort := mapInt(values, "COMMS_IMAP_PORT", defaultIMAPPort)

	cfg := Config{
		Endpoint: endpoint,

		SMTPHost:      get("COMMS_SMTP_HOST"),
		SMTPPort:      mapInt(values, "COMMS_SMTP_PORT", defaultSMTPPort),
		SMTPUsername:  get("COMMS_SMTP_USERNAME"),
		SMTPPassword:  strings.TrimSpace(secrets["COMMS_SMTP_PASSWORD"]),
		FromAddress:   get("COMMS_FROM_ADDRESS"),
		FromName:      get("COMMS_FROM_NAME"),
		MaxRecipients: mapInt(values, "COMMS_MAX_RECIPIENTS", defaultMaxRecipients),
		UseStartTLS:   mapBool(values, "COMMS_USE_STARTTLS", true),

		IMAPHost:      get("COMMS_IMAP_HOST"),
		IMAPPort:      imapPort,
		IMAPUser:      get("COMMS_IMAP_USER"),
		IMAPPassword:  strings.TrimSpace(secrets["COMMS_IMAP_PASSWORD"]),
		IMAPUseTLS:    mapBool(values, "COMMS_IMAP_TLS", imapPort == defaultIMAPPort),
		IMAPMailbox:   orDefault(get("COMMS_IMAP_MAILBOX"), defaultIMAPMailbox),
		InboxAddress:  get("COMMS_INBOX_ADDRESS"),
		InboxHandler:  get("COMMS_INBOX_HANDLER"),
		InboxPollSecs: mapInt(values, "COMMS_INBOX_POLL_SECS", defaultInboxPollSec),
		ClamscanBin:   get("COMMS_CLAMSCAN_BIN"),

		AuthservID:               get("COMMS_AUTHSERV_ID"),
		InboxMaxNewPerSenderHour: mapInt(values, "COMMS_INBOX_MAX_NEW_PER_SENDER_HOUR", defaultInboxMaxNewPerSenderHour),
		AppURL:                   get("COMMS_APP_URL"),
		InboxGroupID:             get("COMMS_INBOX_GROUP_ID"),
		InboxTicketKind:          get("COMMS_INBOX_TICKET_KIND"),

		TwilioSID:       get("COMMS_TWILIO_SID"),
		TwilioToken:     strings.TrimSpace(secrets["COMMS_TWILIO_TOKEN"]),
		TwilioFrom:      get("COMMS_TWILIO_FROM"),
		WhatsAppPhoneID: get("COMMS_WHATSAPP_PHONE_ID"),
		WhatsAppToken:   strings.TrimSpace(secrets["COMMS_WHATSAPP_TOKEN"]),
	}

	// Strict SMTP validation against the same ini map; the inbox half
	// stays dormant on faults (see startInboxIfConfigured) and never
	// fails startup.
	if _, reason := loadSMTPConfig(values, cfg.SMTPPassword); reason != "" {
		return cfg, reason
	}
	return cfg, ""
}

// smtpConfig is the dialer built once at startup from the ini file.
// Every field needs a restart to take effect (see declareConfig), so the
// running sender never observes a half-applied config.
type smtpConfig struct {
	host          string
	port          int
	username      string
	password      string
	fromAddr      string
	fromName      string
	maxRecipients int
	useStartTLS   bool
}

// loadSMTPConfig validates the send half against the ini pairs;
// password arrives separately from the secrets file. A non-empty return
// reason names the configuration fault the operator must fix.
func loadSMTPConfig(values map[string]string, smtpPassword string) (smtpConfig, string) {
	get := func(key string) string {
		return strings.TrimSpace(values[key])
	}
	host := get("COMMS_SMTP_HOST")
	if host == "" {
		return smtpConfig{}, "COMMS_SMTP_HOST is not set; point it at an SMTP relay"
	}
	from := get("COMMS_FROM_ADDRESS")
	if from == "" {
		return smtpConfig{}, "COMMS_FROM_ADDRESS is not set; set the address mail is sent from"
	}
	if _, err := mail.ParseAddress(from); err != nil {
		return smtpConfig{}, "COMMS_FROM_ADDRESS is not a valid address: " + err.Error()
	}
	port := defaultSMTPPort
	if raw := get("COMMS_SMTP_PORT"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 65535 {
			return smtpConfig{}, "COMMS_SMTP_PORT is not a valid port; want 1-65535"
		}
		port = n
	}
	maxRcpts := defaultMaxRecipients
	if raw := get("COMMS_MAX_RECIPIENTS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return smtpConfig{}, "COMMS_MAX_RECIPIENTS must be a positive integer"
		}
		maxRcpts = n
	}
	useTLS, ok := parseBoolStrict(get("COMMS_USE_STARTTLS"), true)
	if !ok {
		return smtpConfig{}, "COMMS_USE_STARTTLS is not a bool; want true or false"
	}
	return smtpConfig{
		host:          host,
		port:          port,
		username:      get("COMMS_SMTP_USERNAME"),
		password:      smtpPassword,
		fromAddr:      from,
		fromName:      get("COMMS_FROM_NAME"),
		maxRecipients: maxRcpts,
		useStartTLS:   useTLS,
	}, ""
}

// imapConfig is one polled inbox: connection plus routing.
type imapConfig struct {
	host     string
	port     int
	username string
	password string
	useTLS   bool
	mailbox  string
	address  string
	handler  string
	interval time.Duration
}

// loadIMAPConfig validates the inbox half against the ini pairs;
// password arrives separately from the secrets file. A non-empty return
// reason keeps the poll loop dormant; sends are unaffected.
func loadIMAPConfig(values map[string]string, imapPassword string) (imapConfig, string) {
	get := func(key string) string {
		return strings.TrimSpace(values[key])
	}
	host := get("COMMS_IMAP_HOST")
	username := get("COMMS_IMAP_USER")
	if username == "" || imapPassword == "" {
		return imapConfig{}, "COMMS_IMAP_USER and COMMS_IMAP_PASSWORD are required with COMMS_IMAP_HOST"
	}
	port := defaultIMAPPort
	if raw := get("COMMS_IMAP_PORT"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 65535 {
			return imapConfig{}, "COMMS_IMAP_PORT is not a valid port; want 1-65535"
		}
		port = n
	}
	useTLS, ok := parseBoolStrict(get("COMMS_IMAP_TLS"), port == defaultIMAPPort)
	if !ok {
		return imapConfig{}, "COMMS_IMAP_TLS is not a bool; want true or false"
	}
	mailbox := get("COMMS_IMAP_MAILBOX")
	if mailbox == "" {
		mailbox = defaultIMAPMailbox
	}
	address := get("COMMS_INBOX_ADDRESS")
	if address == "" {
		address = username
	}
	if _, err := mail.ParseAddress(address); err != nil {
		return imapConfig{}, "COMMS_INBOX_ADDRESS is not a valid address: " + err.Error()
	}
	handler := get("COMMS_INBOX_HANDLER")
	if handler == "" {
		handler = defaultInboxHandler
	}
	interval := time.Duration(defaultInboxPollSec) * time.Second
	if raw := get("COMMS_INBOX_POLL_SECS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 10 {
			return imapConfig{}, "COMMS_INBOX_POLL_SECS must be an integer >= 10"
		}
		interval = time.Duration(n) * time.Second
	}
	return imapConfig{
		host: host, port: port, username: username, password: imapPassword,
		useTLS: useTLS, mailbox: mailbox, address: address,
		handler: handler, interval: interval,
	}, ""
}

// loadInboxConfig is an alias for loadIMAPConfig: "inbox" is the
// operator-facing half (address/handler/poll), "IMAP" the wire half.
func loadInboxConfig(values map[string]string, imapPassword string) (imapConfig, string) {
	return loadIMAPConfig(values, imapPassword)
}

// clamscanBin resolves the scanner binary: the ini value overrides the
// PATH default (tests and nonstandard layouts).
func clamscanBin(cfg Config) string {
	if bin := strings.TrimSpace(cfg.ClamscanBin); bin != "" {
		return bin
	}
	return defaultClamscanBin
}

// buildRouter assembles the channel backends from the loaded config:
// absent creds leave the channel unconfigured (calls fail naming the
// channel), never half-built. Email always routes — it is the SMTP
// dialer the send path owns directly, not a router entry.
func buildRouter(cfg Config) *channel.Router {
	return channel.NewRouter(
		channel.NewSMSBackend(channel.TwilioConfig{
			AccountSID: cfg.TwilioSID,
			AuthToken:  cfg.TwilioToken,
			From:       cfg.TwilioFrom,
		}),
		channel.NewWhatsAppBackend(channel.WhatsAppConfig{
			PhoneID: cfg.WhatsAppPhoneID,
			Token:   cfg.WhatsAppToken,
		}),
	)
}

// declareConfig announces the values this plugin owns so the plugins
// page renders them as a form. The non-secret schema derives from the
// shipped ini file (plugin.ParseIniSchema) — names, hints, types, and
// defaults live in configs/comms-plugin.ini, so the form can never drift
// from the RPM; the four secrets join it in code (secrets file only,
// never the ini). The plugin stays the authority: the schema and the redacted
// current values ride every registration frame, and the server only
// caches them. Values come from the loaded Config — never from os.Getenv
// for tunables — so the card shows what the plugin runs with. Accepted
// sets persist to the ini file (prod) or the dev overlay and need a
// restart (the dialer builds once at startup), so the UI offers Kill
// after saving.
func declareConfig(p *plugin.Plugin, cfg Config) {
	files := plugin.ResolveIniFiles(commsConfigProd, commsOverlays(), nil, commsBases())
	fields, err := configSchema()
	if err != nil {
		log.Fatalf("comms plugin: config schema: %v", err)
	}
	p.DeclareConfig(
		fields,
		declareValues(cfg),
		files.Write,
		nil,
	)
}

// configSchema derives the non-secret schema from the shipped ini plus the
// four code-declared secrets. Split from declareConfig so tests pin the
// schema and the values map against each other: a Config field without an
// ini entry (or vice versa) fails TestDeclareValues_MatchIniSchema instead
// of silently ignoring saves.
func configSchema() ([]plugin.ConfigField, error) {
	files := plugin.ResolveIniFiles(commsConfigProd, commsOverlays(), nil, commsBases())
	return plugin.ParseIniSchema(files.Schema,
		plugin.WithRestartDefault(true),
		plugin.WithSecret(plugin.IniSecret{Name: "COMMS_SMTP_PASSWORD", Label: "SMTP password",
			Doc:             "Auth password. Never leaves the plugin process; set it in the secrets file, not the ini.",
			RestartRequired: true, After: "COMMS_SMTP_USERNAME"}),
		plugin.WithSecret(plugin.IniSecret{Name: "COMMS_IMAP_PASSWORD", Label: "IMAP password",
			Doc:             "Inbox account password. Never echoed; secrets file only.",
			RestartRequired: true, After: "COMMS_IMAP_USER"}),
		plugin.WithSecret(plugin.IniSecret{Name: "COMMS_TWILIO_TOKEN", Label: "Twilio token",
			Doc:             "Twilio auth token. Never echoed; secrets file only.",
			RestartRequired: true, After: "COMMS_TWILIO_SID"}),
		plugin.WithSecret(plugin.IniSecret{Name: "COMMS_WHATSAPP_TOKEN", Label: "WhatsApp token",
			Doc:             "Meta access token. Never echoed; secrets file only.",
			RestartRequired: true, After: "COMMS_WHATSAPP_PHONE_ID"}),
	)
}

// declareValues maps the running Config onto the schema's value wire form.
// Every key must name a schema field (sets validate against it); every
// non-secret schema field needs an entry here or the form shows the schema
// default instead of what the plugin runs with.
func declareValues(cfg Config) map[string]any {
	return map[string]any{
		"OMNI_ENDPOINT":                       cfg.Endpoint,
		"COMMS_SMTP_HOST":                     cfg.SMTPHost,
		"COMMS_SMTP_PORT":                     cfg.SMTPPort,
		"COMMS_SMTP_USERNAME":                 cfg.SMTPUsername,
		"COMMS_SMTP_PASSWORD":                 cfg.SMTPPassword,
		"COMMS_FROM_ADDRESS":                  cfg.FromAddress,
		"COMMS_FROM_NAME":                     cfg.FromName,
		"COMMS_MAX_RECIPIENTS":                cfg.MaxRecipients,
		"COMMS_USE_STARTTLS":                  cfg.UseStartTLS,
		"COMMS_IMAP_HOST":                     cfg.IMAPHost,
		"COMMS_IMAP_PORT":                     cfg.IMAPPort,
		"COMMS_IMAP_USER":                     cfg.IMAPUser,
		"COMMS_IMAP_PASSWORD":                 cfg.IMAPPassword,
		"COMMS_IMAP_TLS":                      cfg.IMAPUseTLS,
		"COMMS_IMAP_MAILBOX":                  cfg.IMAPMailbox,
		"COMMS_INBOX_ADDRESS":                 cfg.InboxAddress,
		"COMMS_INBOX_HANDLER":                 cfg.InboxHandler,
		"COMMS_INBOX_POLL_SECS":               cfg.InboxPollSecs,
		"COMMS_CLAMSCAN_BIN":                  cfg.ClamscanBin,
		"COMMS_AUTHSERV_ID":                   cfg.AuthservID,
		"COMMS_INBOX_MAX_NEW_PER_SENDER_HOUR": cfg.InboxMaxNewPerSenderHour,
		"COMMS_APP_URL":                       cfg.AppURL,
		"COMMS_INBOX_GROUP_ID":                cfg.InboxGroupID,
		"COMMS_INBOX_TICKET_KIND":             cfg.InboxTicketKind,
		"COMMS_TWILIO_SID":                    cfg.TwilioSID,
		"COMMS_TWILIO_TOKEN":                  cfg.TwilioToken,
		"COMMS_TWILIO_FROM":                   cfg.TwilioFrom,
		"COMMS_WHATSAPP_PHONE_ID":             cfg.WhatsAppPhoneID,
		"COMMS_WHATSAPP_TOKEN":                cfg.WhatsAppToken,
	}
}

// mapInt reads an integer ini value, falling back on unset, empty, or
// unparsable input. Strict validation lives in the load*Config helpers;
// this is only the lenient read for the running Config.
func mapInt(values map[string]string, key string, fallback int) int {
	if raw := strings.TrimSpace(values[key]); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			return n
		}
	}
	return fallback
}

// parseBoolStrict parses a bool ini value, reporting whether the value
// (or the absent-value default) was usable. An explicitly set but
// unparsable value is a configuration fault the operator must fix, not
// a default to silently apply.
func parseBoolStrict(raw string, fallback bool) (bool, bool) {
	if strings.TrimSpace(raw) == "" {
		return fallback, true
	}
	b, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return false, false
	}
	return b, true
}

// mapBool is the lenient read for the running Config: the strict
// validation in loadSMTPConfig / loadIMAPConfig already rejects an
// unparsable value, so this just needs today's effective value.
func mapBool(values map[string]string, key string, fallback bool) bool {
	b, _ := parseBoolStrict(values[key], fallback)
	return b
}

func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}
