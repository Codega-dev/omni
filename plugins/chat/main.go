// Command chat is omni's chat plugin: transcripts, the model turn, and
// the spend report behind them.
//
// The interactive loop runs in the client; this plugin is what the loop
// calls for a model reply, and it owns the transcript. A completion
// handler returns at once (a plugin call has a 30-second budget) and the
// work continues in the background: the worker fills the assistant's
// turn row in place, and the client refetches the row on each event.
//
// Handlers:
//
//	chat.models      {}                                              -> { default, models: [{id, label}], tiers, vision, vision_tiers, voice, voice_message }
//	chat.conversation.create { title?, model?, group_id? }           -> { ticket_id }
//
// ////	chat.conversations.import { group_id? }                          -> { copied, skipped, failed: [{session_id, messages, copied}] }
//
//	chat.conversations.pending {}                                    -> { people: [{user_id, sessions, copied, pending}] }
//	transcribe       { wav: <base64 16 kHz mono PCM16 WAV> }          -> { text, seconds, model, words[{text,start_ms,end_ms}] }
//
// A completion runs through /v1 (chat.openai.completions) and, when it
// names a conversation, files the person's message and the plugin's
// reply as TicketComments rows with their chat facts in
// TicketCommentTurns, streaming the reply's text into the turn row's
// draft_body. The person's comments and the ticket itself are written
// as the caller; every turn row is the plugin's. See the README for
// the whole picture.
//
// transcribe is registered when the model is loaded at start or a
// download is under way; until the model has loaded it refuses with a
// message that the model is still downloading. Voice is optional and
// never takes chat down: no model source or a failed download is logged
// once and reported by chat.models as voice: false with voice_message,
// never a configuration fault. chat.models reports voice and
// voice_message on every reply.
//
// Two seats serve turns. The default seat takes every completion that
// names no tier: ordinary chat, a small fast model (a local
// OpenAI-compatible model server works). The optional strong seat takes
// tier "strong" and its own model. A deployment that leaves
// CHAT_STRONG_ENDPOINT and CHAT_STRONG_MODEL empty has no strong tier;
// chat.models then reports tiers: [] (otherwise ["strong"]).
//
// Cached tokens: the provider reads usage.prompt_tokens_details.cached_tokens
// into ChatMessages.cached_input_tokens, the part of input_tokens served
// from the provider's cache. A turn costs, at its seat's prices,
// (input - cached) x input + cached x cached-input + output x output; a
// zero cached-input price charges cached tokens at the input price, and
// zero input and output prices record no spend.
//
// A plugin calls omni as itself and bypasses @personal, so every handler
// checks that the conversation belongs to the caller and stamps user_id
// itself on every row it writes.
//
// Configuration comes from /etc/omni/chat-plugin.ini (production) or
// configs/chat-plugin.ini (dev fallback), read directly — never from the
// environment. The model keys live in /etc/omni/chat-plugin.secrets
// (0600; configs/chat-plugin.secrets in dev), read as a file like the
// ini, and never appear in the ini file. Both keys are optional: a seat
// with an empty key sends no Authorization header.
//
//	CHAT_PROVIDER                               model backend; only "openai" today.
//	CHAT_ENDPOINT                               default seat's OpenAI-compatible base URL (default https://opencode.ai/inference/go/openai/v1).
//	CHAT_MODEL                                  default model id, used when a turn names none.
//	CHAT_MODELS                                 comma list of id=label pairs offered to clients.
//	CHAT_USER_AGENT                             User-Agent on model requests, both seats (default omni-chat-plugin/<version>).
//	CHAT_SESSION_HEADER                         default seat's session-id header (default x-opencode-session; empty sends none).
//	CHAT_SYSTEM_PROMPT                          system prompt prepended to every turn, both seats.
//	CHAT_INPUT_PRICE_PER_MILLION                default seat's USD per million prompt tokens.
//	CHAT_CACHED_INPUT_PRICE_PER_MILLION         default seat's USD per million cached prompt tokens; zero uses the input price.
//	CHAT_OUTPUT_PRICE_PER_MILLION               default seat's USD per million completion tokens.
//	CHAT_REASONING_EFFORT                       default seat's reasoning_effort: default (sends none) | none | low | medium | high.
//	CHAT_STRONG_ENDPOINT                        strong seat's base URL; empty with CHAT_STRONG_MODEL means no strong tier.
//	CHAT_STRONG_MODEL                           strong seat's model id; set without CHAT_STRONG_ENDPOINT (or vice versa) is a fault.
//	CHAT_STRONG_SESSION_HEADER                  strong seat's session-id header (default x-opencode-session; empty sends none).
//	CHAT_STRONG_INPUT_PRICE_PER_MILLION         strong seat's USD per million prompt tokens.
//	CHAT_STRONG_CACHED_INPUT_PRICE_PER_MILLION  strong seat's USD per million cached prompt tokens; zero uses the input price.
//	CHAT_STRONG_OUTPUT_PRICE_PER_MILLION        strong seat's USD per million completion tokens.
//	CHAT_STRONG_REASONING_EFFORT                strong seat's reasoning_effort, same values.
//	CHAT_TURN_TIMEOUT_SECS                      how long one turn may run, both seats (default 600).
//	CHAT_API_KEY                                default seat's API key (SECRET: secrets file only; optional).
//	CHAT_STRONG_API_KEY                         strong seat's API key (SECRET: secrets file only; optional).
//	CHAT_VOICE_MODEL_DIR                        Directory of a model you supply yourself; empty lets CHAT_VOICE_DOWNLOAD decide.
//	CHAT_VOICE_DOWNLOAD                       download the pinned model into the state directory when no model directory is set (default false).
//	CHAT_VOICE_CONCURRENCY                      simultaneous transcriptions (default 1).
//	ORT_LIB_PATH                                ONNX Runtime shared library, when not in a standard place.
//
// Run it:
//
//	go run . --endpoint http://localhost:8080/query
//
// The plugin runs on the server's host and gets an ephemeral key from
// plugin.Connect (loopback /plugin/bootstrap in development, the
// peer-checked socket in production) — no stored API key, and nothing is
// read from the environment. --endpoint, --ca-file and --state-dir are the
// only knobs; a one-time enrol token would come from
// /etc/omni/chat-plugin.secrets.
package main

import (
	"context"
	_ "embed"
	"log"
	"os"
	"os/signal"
	"syscall"

	"example.com/omni-plugin-chat/internal/provider"
	"example.com/omni/platform"
	"example.com/omni/plugin"
)

//go:embed chat.dsl
var vocabulary string

// The plugin's manifest, built in because its package installs the program alone:
// what it asks to be granted, and the roles a tenant gets.
var (
	//go:embed permissions.txt
	permissionsTxt []byte
	//go:embed roles.txt
	rolesTxt []byte
)

func main() {
	repoAnchor = plugin.RepoDirFromArgs(os.Args[1:])
	// Non-secret config first: ini file or hardcoded dev defaults.
	// The model keys come from the plugin's secrets file; the
	// environment is ignored.
	cfg, secrets, cfgReason := loadChatConfig()

	creds, err := plugin.Connect("chat-plugin", connectConfig(cfg, secrets))
	if err != nil {
		log.Fatalf("chat plugin: credentials: %v", err)
	}
	p, err := plugin.New(creds)
	if err != nil {
		log.Fatalf("chat plugin: %v", err)
	}
	p.Name = "chat"
	p.Version = chatVersion
	// The fragment's approval grants the plugin its own tables; see
	// permissions.txt for what it needs beyond them.
	p.Schema = vocabulary
	// Announced at registration and recorded on the Plugins row: permissions.txt
	// is what this plugin needs beyond its own fragment tables, granted when an
	// operator approves the AccessRequests ticket the server files for it.
	// roles.txt holds the tenant roles, instantiated per group when the operator
	// enables the module for it; never at root.
	if err := p.AnnounceManifest(permissionsTxt, rolesTxt); err != nil {
		log.Fatalf("chat plugin: %v", err)
	}
	// Stateful: in-flight turns live in this process (the stop map), so
	// it must be the sole registrant for its handlers. A second
	// registrant is either this same identity taking over on restart
	// (fine) or a different identity being rejected (the takeover rule).
	p.HandlerMode = plugin.ModeExclusive
	declareConfig(p, cfg)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if cfgReason != "" {
		// A missing endpoint or model, or a half-set strong seat, never
		// fixes itself, so
		// report it on the registration row where an operator can see
		// it, rather than crash-looping under systemd where nothing
		// surfaces.
		log.Printf("chat plugin: %s — registering as unconfigured", cfgReason)
		if err := p.RunUnconfigured(ctx, "%s", cfgReason); err != nil && err != context.Canceled {
			log.Fatalf("chat plugin: %v", err)
		}
		return
	}

	ticketStore := newGraphQLTicketStore(p.Mutate)
	srv := &server{
		store:    newGraphQLStore(p.Mutate),
		tickets:  ticketStore,
		imports:  ticketStore,
		provider: seatProvider(cfg, cfg.Default),
		images:   newOmniImages(p.Client),
		cfg:      cfg,
		rootCtx:  ctx,
	}
	if cfg.StrongConfigured() {
		srv.strong = seatProvider(cfg, cfg.Strong)
	}

	// Turns orphaned by the previous process never complete on their
	// own: mark every row still streaming as error before serving.
	srv.interruptTicketTurns(ctx)

	// Voice is optional: a model that is not configured or does not load
	// leaves chat serving without transcribe, never unconfigured.
	// The controller decides where the model comes from: a supplied
	// model directory, the download setting, or off.
	cc := connectConfig(cfg, secrets)
	stateDir := cc.StateDir
	if stateDir == "" {
		stateDir = platform.StateDirectory()
	}
	voice := newVoiceController(cfg, stateDir)
	defer voice.Close()
	voice.start(ctx)
	if voice.IsLoaded() {
		log.Printf("chat plugin: voice: loaded %s", voice.ModelDescribe())
	} else {
		log.Printf("chat plugin: voice: %s", voice.Reason())
	}
	srv.voice = voice

	registerHandlers(p, srv, voice)

	log.Printf("chat plugin: connecting to %s", creds.Endpoint)
	if err := p.Run(ctx); err != nil && err != context.Canceled {
		log.Fatalf("chat plugin: %v", err)
	}
}

// connectConfig builds the ConnectConfig for this plugin: the endpoint
// from the config, the flags from the process arguments.
func connectConfig(cfg Config, secrets map[string]string) plugin.ConnectConfig {
	return plugin.ConnectConfigFrom(cfg.Endpoint, secrets, os.Args[1:])
}

// seatProvider builds the provider for one seat from its own endpoint, key
// and session header; the user agent is shared by both seats.
func seatProvider(cfg Config, seat Seat) provider.Provider {
	return provider.New(provider.Config{
		Endpoint:        seat.Endpoint,
		APIKey:          seat.APIKey,
		UserAgent:       cfg.UserAgent,
		SessionHeader:   seat.SessionHeader,
		ReasoningEffort: seat.ReasoningEffort,
	})
}

// registerHandlers registers every handler the plugin serves. transcribe
// is registered only when voice is loaded or downloading.
func registerHandlers(p *plugin.Plugin, srv *server, voice *voiceController) {
	registerHandlersWith(p.Handle, srv, voice)
}

func registerHandlersWith(handle func(string, plugin.HandleFunc), srv *server, voice *voiceController) {
	handle("chat.models", srv.models)
	handle("chat.conversation.create", srv.conversationCreate)
	handle("chat.conversations.import", srv.conversationsImport)
	handle("chat.conversations.pending", srv.conversationsPending)
	handle("chat.openai.models", srv.openAIModels)
	handle("chat.openai.completions", srv.openAICompletions)
	handle("chat.openai.completions.next", srv.openAICompletionsNext)
	handle("chat.openai.completions.cancel", srv.openAICompletionsCancel)
	handle("chat.conversation.stop", srv.conversationStop)
	if voice != nil && voice.TranscribePending() {
		handle("transcribe", voice.TranscribeHandler)
	}
}
