package main

import (
	"log"
	"strconv"
	"strings"

	"example.com/omni/plugin"
)

// chatVersion is announced at registration and seeds the default
// User-Agent. Bump it with the plugin.
const chatVersion = "0.1.0"

// Defaults for the chat plugin. An explicitly cleared endpoint or model
// registers the plugin as needs-configuration rather than pretending to
// work. The API key is optional: a seat pointed at a local model server
// needs none, and an empty key sends no Authorization header. Everything
// else falls back to the documented dev-install value when the ini file
// leaves it unset.
const (
	defaultEndpoint      = "http://localhost:8080/query"
	defaultChatEndpoint  = "https://opencode.ai/inference/go/openai/v1"
	defaultChatProvider  = "openai"
	defaultChatModel     = "muse-spark-1.3-contributor"
	defaultSessionHeader = "x-opencode-session"
	defaultTurnTimeout   = 600
	minMaxContext        = 16000 // less has no room for a tool's result
	defaultVoiceConc     = 1
)

// chatConfigProd is the RPM-installed file. chatOverlayPaths are the
// per-dev GUI-save targets (gitignored *.local.ini, one spelling per
// plausible CWD): saves in dev land here, never in the checked-in file
// below. chatBasePaths are the shipped read-only sources. Production
// first, then the repo fallback for dev; the third entries cover
// `go run .` from inside plugins/chat.
const chatConfigProd = "/etc/omni/chat-plugin.ini"

// repoAnchor is the omni checkout the dev supervisor built this plugin from,
// parsed from --repo-dir in main (empty in production and in single-project
// dev).
var repoAnchor string

// chatOverlays puts the repo-anchored candidate first (see repoAnchor).
func chatOverlays() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "chat-plugin.local.ini"), chatOverlayPaths...)
}

// chatBases puts the repo-anchored candidate first (see repoAnchor).
func chatBases() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "chat-plugin.ini"), chatBasePaths...)
}

var chatOverlayPaths = []string{
	"configs/chat-plugin.local.ini",
	"../../configs/chat-plugin.local.ini",
}

var chatBasePaths = []string{
	"configs/chat-plugin.ini",
	"../../configs/chat-plugin.ini",
}

// Seat is one model seat: where its turns go and what they cost. The
// default seat serves every turn that names no tier; the strong seat, when
// configured, serves tier "strong".
type Seat struct {
	Endpoint                   string // OpenAI-compatible base URL
	Model                      string
	SessionHeader              string // empty sends none
	InputPricePerMillion       float64
	CachedInputPricePerMillion float64 // zero prices cached tokens at InputPricePerMillion
	OutputPricePerMillion      float64
	APIKey                     string
	ReasoningEffort            string // one of reasoningEfforts; "default" sends no field
}

// reasoningEfforts are the values a seat's reasoning effort may take.
// "default" sends no reasoning_effort field and leaves the choice to the
// model server.
var reasoningEfforts = []string{"default", "none", "low", "medium", "high"}

// reasoningEffort reads one seat's effort key: absent or empty reads as
// "default"; a value outside reasoningEfforts is a fault message.
func reasoningEffort(values map[string]string, key string) (string, string) {
	v := strings.TrimSpace(values[key])
	if v == "" {
		return "default", ""
	}
	for _, ok := range reasoningEfforts {
		if v == ok {
			return v, ""
		}
	}
	return "default", key + " must be one of " + strings.Join(reasoningEfforts, ", ")
}

// Config is the validated runtime configuration.
//
// Separation rule: every field comes from a file (or a hardcoded default)
// — never from the environment. The API keys, when a seat has one, come
// from the plugin's own secrets file (/etc/omni/chat-plugin.secrets, 0600;
// configs/ copy in dev) and never from the ini file. An empty key is not a
// fault.
//
// **invariant:** the strong seat serves turns only when StrongConfigured:
// both CHAT_STRONG_ENDPOINT and CHAT_STRONG_MODEL set. Its other fields are
// read either way, so the plugins page shows what the file holds.
type Config struct {
	Endpoint string

	Provider        string
	Default         Seat
	Strong          Seat
	Models          string // raw csv of id=label pairs offered to clients
	VisionModels    []string
	UserAgent       string
	SystemPrompt    string
	TurnTimeoutSecs int
	// MaxContextTokens is how long a conversation may get before it is summarised;
	// 0 for no limit.
	MaxContextTokens int

	// Voice (the transcribe handler) is optional: none of these is ever a
	// configuration fault. With no model source, or a failed download,
	// chat serves without the model; the controller and chat.models
	// report the reason.
	VoiceModelDir    string
	VoiceDownload    bool
	VoiceConcurrency int
	ORTLibPath       string
}

// TakesImages reports whether model takes images: whether it is listed in
// CHAT_VISION_MODELS.
func (c Config) TakesImages(model string) bool {
	model = strings.TrimSpace(model)
	for _, m := range c.VisionModels {
		if m == model {
			return true
		}
	}
	return false
}

// StrongConfigured reports whether the deployment has a strong tier.
func (c Config) StrongConfigured() bool {
	return c.Strong.Endpoint != "" && c.Strong.Model != ""
}

// loadChatConfig reads the config file, applies dev defaults, and overlays
// the API keys from the plugin's secrets file. A non-empty return reason
// names the configuration fault the operator must fix; the caller reports
// it via RunUnconfigured instead of exiting. The secrets map is returned
// too, for the enrol token.
func loadChatConfig() (Config, map[string]string, string) {
	files := plugin.ResolveIniFiles(chatConfigProd, chatOverlays(), nil, chatBases())
	return loadChatConfigAt(files.Read, plugin.SecretsPaths("chat-plugin", ""))
}

// loadChatConfigAt is loadChatConfig over explicit file lists.
func loadChatConfigAt(iniPaths, secretPaths []string) (Config, map[string]string, string) {
	values := plugin.ReadConfigMerged(iniPaths...)
	secrets := plugin.ReadSecrets(secretPaths...)
	cfg, reason := loadChatConfigFrom(values, secrets)
	return cfg, secrets, reason
}

// loadChatConfigFrom is the pure core of loadChatConfig: values holds the
// ini pairs, secrets the pairs of the secrets file. A secret present in
// values is ignored — secrets never come from the ini file. Exported only
// for tests.
func loadChatConfigFrom(values map[string]string, secrets map[string]string) (Config, string) {
	get := func(key string) string {
		return strings.TrimSpace(values[key])
	}

	endpoint := get("OMNI_ENDPOINT")
	if endpoint == "" {
		endpoint = defaultEndpoint
	}

	chatEndpoint, endpointSet := lookup(values, "CHAT_ENDPOINT")
	if !endpointSet {
		chatEndpoint = defaultChatEndpoint
	}
	model, modelSet := lookup(values, "CHAT_MODEL")
	if !modelSet {
		model = defaultChatModel
	}

	ua := get("CHAT_USER_AGENT")
	if ua == "" {
		ua = "omni-chat-plugin/" + chatVersion
	}
	header, headerSet := lookup(values, "CHAT_SESSION_HEADER")
	if !headerSet {
		header = defaultSessionHeader
	}
	strongHeader, strongHeaderSet := lookup(values, "CHAT_STRONG_SESSION_HEADER")
	if !strongHeaderSet {
		strongHeader = defaultSessionHeader
	}

	// The strong seat has no defaults for endpoint or model: a deployment
	// that sets neither has no strong tier.
	strongEndpoint := get("CHAT_STRONG_ENDPOINT")
	strongModel := get("CHAT_STRONG_MODEL")

	defaultEffort, defaultEffortFault := reasoningEffort(values, "CHAT_REASONING_EFFORT")
	strongEffort, strongEffortFault := reasoningEffort(values, "CHAT_STRONG_REASONING_EFFORT")

	var vision []string
	for _, part := range strings.Split(get("CHAT_VISION_MODELS"), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		vision = append(vision, part)
	}

	cfg := Config{
		Endpoint: endpoint,
		Provider: orDefault(get("CHAT_PROVIDER"), defaultChatProvider),
		Default: Seat{
			Endpoint:                   chatEndpoint,
			Model:                      model,
			SessionHeader:              header,
			InputPricePerMillion:       mapFloat(values, "CHAT_INPUT_PRICE_PER_MILLION", 0),
			CachedInputPricePerMillion: mapFloat(values, "CHAT_CACHED_INPUT_PRICE_PER_MILLION", 0),
			OutputPricePerMillion:      mapFloat(values, "CHAT_OUTPUT_PRICE_PER_MILLION", 0),
			APIKey:                     strings.TrimSpace(secrets["CHAT_API_KEY"]),
			ReasoningEffort:            defaultEffort,
		},
		Models:          get("CHAT_MODELS"),
		VisionModels:    vision,
		UserAgent:       ua,
		SystemPrompt:    get("CHAT_SYSTEM_PROMPT"),
		TurnTimeoutSecs: mapInt(values, "CHAT_TURN_TIMEOUT_SECS", defaultTurnTimeout),

		MaxContextTokens: mapInt(values, "CHAT_MAX_CONTEXT_TOKENS", 0),

		VoiceModelDir:    get("CHAT_VOICE_MODEL_DIR"),
		VoiceDownload:    mapBool(values, "CHAT_VOICE_DOWNLOAD", false),
		VoiceConcurrency: mapInt(values, "CHAT_VOICE_CONCURRENCY", defaultVoiceConc),
		ORTLibPath:       get("ORT_LIB_PATH"),
	}
	if cfg.VoiceConcurrency < 1 {
		cfg.VoiceConcurrency = defaultVoiceConc
	}
	cfg.Strong = Seat{
		Endpoint:                   strongEndpoint,
		Model:                      strongModel,
		SessionHeader:              strongHeader,
		InputPricePerMillion:       mapFloat(values, "CHAT_STRONG_INPUT_PRICE_PER_MILLION", 0),
		CachedInputPricePerMillion: mapFloat(values, "CHAT_STRONG_CACHED_INPUT_PRICE_PER_MILLION", 0),
		OutputPricePerMillion:      mapFloat(values, "CHAT_STRONG_OUTPUT_PRICE_PER_MILLION", 0),
		APIKey:                     strings.TrimSpace(secrets["CHAT_STRONG_API_KEY"]),
		ReasoningEffort:            strongEffort,
	}

	if chatEndpoint == "" {
		return cfg, "CHAT_ENDPOINT is not set; point it at an OpenAI-compatible chat-completions base URL"
	}
	if model == "" {
		return cfg, "CHAT_MODEL is not set; name the default model id"
	}
	if cfg.Provider != defaultChatProvider {
		return cfg, "CHAT_PROVIDER is not a known backend; want openai"
	}
	// The strong seat is all or nothing: both empty means the deployment
	// has no strong tier; one without the other is a half-made seat.
	if strongEndpoint != "" && strongModel == "" {
		return cfg, "CHAT_STRONG_MODEL is not set but CHAT_STRONG_ENDPOINT is; set both for a strong tier, or clear both for none"
	}
	if strongModel != "" && strongEndpoint == "" {
		return cfg, "CHAT_STRONG_ENDPOINT is not set but CHAT_STRONG_MODEL is; set both for a strong tier, or clear both for none"
	}
	if defaultEffortFault != "" {
		return cfg, defaultEffortFault
	}
	if strongEffortFault != "" {
		return cfg, strongEffortFault
	}
	if cfg.TurnTimeoutSecs <= 0 {
		return cfg, "CHAT_TURN_TIMEOUT_SECS must be a positive integer of seconds"
	}
	if cfg.MaxContextTokens != 0 && cfg.MaxContextTokens < minMaxContext {
		return cfg, "CHAT_MAX_CONTEXT_TOKENS must be 0 for no limit, or at least " + strconv.Itoa(minMaxContext)
	}
	return cfg, ""
}

// lookup returns the trimmed value and whether the key is present at all,
// so an explicitly cleared key is a fault while an absent one takes the
// default.
func lookup(values map[string]string, key string) (string, bool) {
	raw, ok := values[key]
	if !ok {
		return "", false
	}
	return strings.TrimSpace(raw), true
}

func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// mapInt reads an integer ini value, falling back on unset, empty, or
// unparsable input. Strict validation lives in loadChatConfigFrom; this is
// only the lenient read for the running Config.
func mapInt(values map[string]string, key string, fallback int) int {
	if raw := strings.TrimSpace(values[key]); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			return n
		}
	}
	return fallback
}

// mapFloat is the lenient float read for the running Config.
// mapBool reads a bool ini value, falling back on unset or unparsable
// input. Strict validation of the value lives in the ini schema and the
// loadChatConfigFrom strict parse below.
func mapBool(values map[string]string, key string, fallback bool) bool {
	raw := strings.TrimSpace(values[key])
	if raw == "" {
		return fallback
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return b
}

func mapFloat(values map[string]string, key string, fallback float64) float64 {
	if raw := strings.TrimSpace(values[key]); raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil {
			return f
		}
	}
	return fallback
}

// declareConfig announces the values this plugin owns so the plugins
// page renders them as a form. The non-secret schema derives from the
// shipped ini file (plugin.ParseIniSchema) — names, hints, types, and
// defaults live in configs/chat-plugin.ini, so the form can never drift
// from the RPM; the API keys join it in code (secrets file only, never
// the ini). The plugin stays the authority: the schema and the redacted
// current values ride every registration frame, and the server only
// caches them. Values come from the loaded Config — never from os.Getenv
// — so the card shows what the plugin runs with. Accepted sets persist
// to the ini file (prod) or the dev overlay and need a restart, so the
// UI offers Kill after saving.
func declareConfig(p *plugin.Plugin, cfg Config) {
	files := plugin.ResolveIniFiles(chatConfigProd, chatOverlays(), nil, chatBases())
	fields, err := configSchema()
	if err != nil {
		log.Fatalf("chat plugin: config schema: %v", err)
	}
	p.DeclareConfig(
		fields,
		declareValues(cfg),
		files.Write,
		nil,
	)
}

// configSchema derives the non-secret schema from the shipped ini plus the
// code-declared secret. Split from declareConfig so tests pin the schema
// and the values map against each other: a Config field without an ini
// entry (or vice versa) fails instead of silently ignoring saves.
func configSchema() ([]plugin.ConfigField, error) {
	files := plugin.ResolveIniFiles(chatConfigProd, chatOverlays(), nil, chatBases())
	return plugin.ParseIniSchema(files.Schema,
		plugin.WithRestartDefault(true),
		plugin.WithSecret(plugin.IniSecret{Name: "CHAT_API_KEY", Label: "Chat API key",
			Doc:             "Default seat's model API key. Optional: empty sends no Authorization header, as a local model server wants. Never leaves the plugin process; set it in the secrets file, not the ini.",
			RestartRequired: true, After: "CHAT_MODEL"}),
		plugin.WithSecret(plugin.IniSecret{Name: "CHAT_STRONG_API_KEY", Label: "Strong API key",
			Doc:             "Strong seat's model API key. Optional: empty sends no Authorization header, as a local model server wants. Never leaves the plugin process; set it in the secrets file, not the ini.",
			RestartRequired: true, After: "CHAT_STRONG_MODEL"}),
	)
}

// declareValues maps the running Config onto the schema's value wire form.
// Every key must name a schema field (sets validate against it); every
// schema field needs an entry here or the form shows the schema default
// instead of what the plugin runs with.
func declareValues(cfg Config) map[string]any {
	return map[string]any{
		"OMNI_ENDPOINT":                              cfg.Endpoint,
		"CHAT_PROVIDER":                              cfg.Provider,
		"CHAT_ENDPOINT":                              cfg.Default.Endpoint,
		"CHAT_MODEL":                                 cfg.Default.Model,
		"CHAT_MODELS":                                cfg.Models,
		"CHAT_VISION_MODELS":                         strings.Join(cfg.VisionModels, ","),
		"CHAT_USER_AGENT":                            cfg.UserAgent,
		"CHAT_SESSION_HEADER":                        cfg.Default.SessionHeader,
		"CHAT_SYSTEM_PROMPT":                         cfg.SystemPrompt,
		"CHAT_INPUT_PRICE_PER_MILLION":               cfg.Default.InputPricePerMillion,
		"CHAT_OUTPUT_PRICE_PER_MILLION":              cfg.Default.OutputPricePerMillion,
		"CHAT_TURN_TIMEOUT_SECS":                     cfg.TurnTimeoutSecs,
		"CHAT_MAX_CONTEXT_TOKENS":                    cfg.MaxContextTokens,
		"CHAT_API_KEY":                               cfg.Default.APIKey,
		"CHAT_CACHED_INPUT_PRICE_PER_MILLION":        cfg.Default.CachedInputPricePerMillion,
		"CHAT_STRONG_ENDPOINT":                       cfg.Strong.Endpoint,
		"CHAT_STRONG_MODEL":                          cfg.Strong.Model,
		"CHAT_STRONG_SESSION_HEADER":                 cfg.Strong.SessionHeader,
		"CHAT_STRONG_INPUT_PRICE_PER_MILLION":        cfg.Strong.InputPricePerMillion,
		"CHAT_STRONG_CACHED_INPUT_PRICE_PER_MILLION": cfg.Strong.CachedInputPricePerMillion,
		"CHAT_STRONG_OUTPUT_PRICE_PER_MILLION":       cfg.Strong.OutputPricePerMillion,
		"CHAT_STRONG_API_KEY":                        cfg.Strong.APIKey,
		"CHAT_REASONING_EFFORT":                      cfg.Default.ReasoningEffort,
		"CHAT_STRONG_REASONING_EFFORT":               cfg.Strong.ReasoningEffort,
		"CHAT_VOICE_MODEL_DIR":                       cfg.VoiceModelDir,
		"CHAT_VOICE_DOWNLOAD":                        cfg.VoiceDownload,
		"CHAT_VOICE_CONCURRENCY":                     cfg.VoiceConcurrency,
		"ORT_LIB_PATH":                               cfg.ORTLibPath,
	}
}
