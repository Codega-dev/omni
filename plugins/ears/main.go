// Command ears is omni's speech-to-text plugin: one WAV in, one verbatim
// transcript out. It registers a single reverse-RPC handler and owns no
// tables, no tickets, and no workflow.
//
// That narrowness is deliberate. Transcription is a CAPABILITY, not a domain:
// the caller who asked for it already knows what the words are for. Making the
// plugin a handler rather than an event subscriber keeps it out of the Task
// pipeline entirely — mci's shepherd stays the sole owner of a ticket's
// progress, and adding a second consumer of a voice ticket's "open" state
// would have raced it.
//
// Handlers:
//
//	transcribe  { file_id }        -> { text, seconds, model }
//	transcribe  { wav: <base64> }  -> { text, seconds, model }
//
// Callers send a file_id for anything already stored (the bytes then travel
// blob-store-to-plugin, never through the server) and inline base64 only for
// short clips that were never uploaded. See handler.go.
//
// Audio must be 16 kHz mono signed 16-bit PCM in a WAV container. The plugin
// does not resample: the client that captured the audio converts it, and
// audio.Decode rejects anything else by name. Resampling here would move
// three times the bytes to do work the recorder could do for free, and — worse
// — would let a WAV whose header lies about its rate through as a confident
// wrong transcript.
//
// Configuration comes from /etc/omni/ears-plugin.ini (production) or
// configs/ears-plugin.ini (dev fallback), read directly — never from the
// environment. There are no secrets: the model files are files on disk, not
// env vars, and the ORT library path below is a path, not a credential.
//
//	OMNI_ENDPOINT      omni GraphQL endpoint (default http://localhost:8080/query)
//	EARS_MODEL_DIR     directory holding encoder.onnx, decoder.onnx,
//	                   joiner.onnx and tokens.txt. Required — without it the
//	                   plugin registers as needs-configuration rather than
//	                   pretending to work.
//	ORT_LIB_PATH       ONNX Runtime shared library, when not in a standard place
//	EARS_MAX_FILE_BYTES  cap on a fetched recording (default 128 MiB)
//	EARS_CONCURRENCY   simultaneous inferences (default 1; see handler.go)
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"example.com/omni-plugin-ears/internal/parakeet"
	"example.com/omni/plugin"
)

const (
	defaultEndpoint     = "http://localhost:8080/query"
	defaultMaxFileBytes = int64(128 << 20)
	defaultConcurrency  = 1
)

// earsConfigProd is the RPM-installed file. earsOverlayPaths are the
// per-dev GUI-save targets (gitignored *.local.ini, one spelling per
// plausible CWD): saves in dev land here, never in the checked-in file
// below. earsBasePaths are the shipped read-only sources the schema
// derives from. Production first, then the repo fallback for dev; the
// third entries cover `go run .` from inside plugins/ears.
const earsConfigProd = "/etc/omni/ears-plugin.ini"

// repoAnchor is the omni checkout the dev supervisor built this plugin from,
// parsed from --repo-dir in main (empty in production and in single-project
// dev). A `dev --all` project server runs its plugins in the project's own
// directory, where the relative configs/ paths below do not exist; without
// the anchor the shipped ini is never found and the plugin exits on "no
// schema file".
var repoAnchor string

// earsOverlays puts the repo-anchored candidate first (see repoAnchor). Callers use
// this, never earsOverlayPaths directly.
func earsOverlays() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "ears-plugin.local.ini"), earsOverlayPaths...)
}

// earsDevs puts the repo-anchored candidate first (see repoAnchor). Callers use
// this, never earsDevPaths directly.
func earsDevs() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "ears-plugin.dev.ini"), earsDevPaths...)
}

// earsBases puts the repo-anchored candidate first (see repoAnchor). Callers use
// this, never earsBasePaths directly.
func earsBases() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "ears-plugin.ini"), earsBasePaths...)
}

var earsOverlayPaths = []string{
	"configs/ears-plugin.local.ini",
	"../../configs/ears-plugin.local.ini",
}

// earsDevPaths is the committed dev layer: blank where the code default
// rules (model dir has none — blank reports needs-configuration with a
// clean reason instead of a dead prod path).
var earsDevPaths = []string{
	"configs/ears-plugin.dev.ini",
	"../../configs/ears-plugin.dev.ini",
}

var earsBasePaths = []string{
	"configs/ears-plugin.ini",
	"../../configs/ears-plugin.ini",
}

// Config is the runtime configuration.
//
// Separation rule: every field comes from the config file (or a hardcoded
// default) — never from the environment. There are no secrets in this
// plugin: model files are files, not env vars.
type Config struct {
	Endpoint     string
	ModelDir     string
	ORTLibPath   string
	MaxFileBytes int64
	Concurrency  int
}

// loadEarsConfig reads the config file, applying dev defaults. A missing
// file is not an error: the plugin still starts far enough to report
// needs-configuration for the model directory. In prod the installed file
// is authoritative; in dev the per-dev overlay wins per key over the repo
// fallback, so one developer's GUI saves never move another's.
func loadEarsConfig() Config {
	files := plugin.ResolveIniFiles(earsConfigProd, earsOverlays(), earsDevs(), earsBases())
	return loadEarsConfigFrom(plugin.ReadConfigMerged(files.Read...))
}

// loadEarsConfigFrom is the pure core of loadEarsConfig: values holds the
// ini pairs. Exported only for tests.
func loadEarsConfigFrom(values map[string]string) Config {
	get := func(key string) string {
		return strings.TrimSpace(values[key])
	}
	endpoint := get("OMNI_ENDPOINT")
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	cfg := Config{
		Endpoint:     endpoint,
		ModelDir:     get("EARS_MODEL_DIR"),
		ORTLibPath:   get("ORT_LIB_PATH"),
		MaxFileBytes: defaultMaxFileBytes,
		Concurrency:  defaultConcurrency,
	}
	if raw := get("EARS_MAX_FILE_BYTES"); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			cfg.MaxFileBytes = n
		}
	}
	if raw := get("EARS_CONCURRENCY"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			cfg.Concurrency = n
		}
	}
	return cfg
}

func main() {
	repoAnchor = plugin.RepoDirFromArgs(os.Args[1:])
	// Non-secret config first: ini file or hardcoded dev defaults. The
	// environment is ignored — setting EARS_* in the environment changes
	// nothing.
	cfg := loadEarsConfig()

	creds, err := plugin.Connect("ears-plugin", plugin.ConnectConfigFrom(cfg.Endpoint, plugin.ReadSecrets(plugin.SecretsPaths("ears-plugin", repoAnchor)...), os.Args[1:]))
	if err != nil {
		log.Fatalf("ears plugin: credentials: %v", err)
	}

	p, err := plugin.New(creds)
	if err != nil {
		log.Fatalf("ears plugin: %v", err)
	}
	p.Name = "ears"
	// Declared manifest (permissions.txt beside the binary or module root):
	// what this plugin needs beyond its own fragment tables. Announced at
	// registration and recorded on the Plugins row; an operator approves
	// it through an AccessRequests ticket.
	if grants, err := plugin.PermissionsFromDir(""); err != nil {
		log.Printf("ears plugin: permissions: %v", err)
	} else {
		p.Permissions = grants
	}
	// Role templates (roles.txt beside the binary or module root): the
	// tenant roles instantiated per group when the operator enables the
	// module for it. Announced at registration and recorded as
	// declared_roles; never instantiated at root.
	if roles, err := plugin.RolesFromDir(""); err != nil {
		log.Printf("ears plugin: roles: %v", err)
	} else {
		p.SetRoles(roles)
	}
	// Transcription is stateless, so replicas are interchangeable and the
	// server may spread calls across them.
	p.HandlerMode = plugin.ModeLoadBalance

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if derr := declareConfig(p, cfg); derr != nil {
		// Missing schema ini (wrong working directory, undeployed
		// file) never fixes itself — register dark with the reason.
		runUnconfigured(ctx, p, "config schema: %v", derr)
		return
	}

	if cfg.ModelDir == "" {
		// A missing configuration value never fixes itself, so report it on the
		// registration row where an operator can see it, rather than
		// crash-looping under systemd where nothing surfaces.
		runUnconfigured(ctx, p, "EARS_MODEL_DIR is not set; download the model from %s", parakeet.ModelDownloadURL)
		return
	}
	model, err := parakeet.New(cfg.ModelDir, cfg.ORTLibPath)
	if err != nil {
		runUnconfigured(ctx, p, "EARS_MODEL_DIR=%s: %v", cfg.ModelDir, err)
		return
	}
	defer model.Close()
	log.Printf("ears plugin: loaded %s", model.Describe())

	srv := newServer(
		model,
		newFileFetcher(p.Client, cfg.MaxFileBytes),
		cfg.Concurrency,
	)
	p.Handle("transcribe", srv.transcribe)

	log.Printf("ears plugin: connecting to %s", creds.Endpoint)
	if err := p.Run(ctx); err != nil && err != context.Canceled {
		log.Fatalf("ears plugin: %v", err)
	}
}

// declareConfig announces the values this plugin owns so the plugins
// page renders them as a form. The schema derives from the shipped ini
// file (plugin.ParseIniSchema) — names, hints, types, and defaults live
// in configs/ears-plugin.ini, so the form can never drift from the RPM.
// The plugin stays the authority: the schema and the redacted current
// values ride every registration frame, and the server only caches them.
// Values come from the loaded Config — never from os.Getenv — so the
// card shows what the plugin runs with. Accepted sets persist to the ini
// file (prod) or the dev overlay and need a restart (the model loads once
// at startup), so the UI offers Kill after saving.
func declareConfig(p *plugin.Plugin, cfg Config) error {
	files := plugin.ResolveIniFiles(earsConfigProd, earsOverlays(), earsDevs(), earsBases())
	fields, err := configSchema()
	if err != nil {
		return err
	}
	p.DeclareConfig(
		fields,
		declareValues(cfg),
		files.Write,
		nil,
	)
	return nil
}

// configSchema derives the schema from the shipped ini file. Split from
// declareConfig so tests pin the schema and the values map against each
// other: a Config field without an ini entry (or vice versa) fails
// TestDeclareValues_MatchIniSchema instead of silently ignoring saves.
func configSchema() ([]plugin.ConfigField, error) {
	files := plugin.ResolveIniFiles(earsConfigProd, earsOverlays(), earsDevs(), earsBases())
	return plugin.ParseIniSchema(files.Schema, plugin.WithRestartDefault(true))
}

// declareValues maps the running Config onto the schema's value wire form.
// Every key must name a schema field (sets validate against it); every
// schema field needs an entry here or the form shows the schema default
// instead of what the plugin runs with.
func declareValues(cfg Config) map[string]any {
	return map[string]any{
		"OMNI_ENDPOINT":       cfg.Endpoint,
		"EARS_MODEL_DIR":      cfg.ModelDir,
		"EARS_MAX_FILE_BYTES": cfg.MaxFileBytes,
		"EARS_CONCURRENCY":    cfg.Concurrency,
		"ORT_LIB_PATH":        cfg.ORTLibPath,
	}
}

// runUnconfigured registers with no handlers and the reason on the plugin's
// row, so the operator GUI can say why transcription is unavailable. Routing
// never reaches a plugin in this state, so it cannot take a call it would only
// fail.
func runUnconfigured(ctx context.Context, p *plugin.Plugin, format string, args ...any) {
	log.Printf("ears plugin: "+format+" — registering as unconfigured", args...)
	if err := p.RunUnconfigured(ctx, format, args...); err != nil && err != context.Canceled {
		log.Fatalf("ears plugin: %v", err)
	}
}
