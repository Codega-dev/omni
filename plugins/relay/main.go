// Command relay is omni's durable postponement-and-retry engine: one queue
// with three triggers (delayed jobs, cron schedules, v1 engine-table-event
// subscriptions), because all three are the same durability primitive
// (persisted work items, at-least-once, surviving restarts).
//
// Tickets are the human interface; relay rows are the machine interface. A
// durable process gets a ticket holding status, progress, ownership, and
// history; relay holds attempts, backoff, and next-fire-time, linked by
// ticket_id. The domain plugin that created the ticket owns its semantics —
// relay never defines workflow, only links and reports. There is
// deliberately no DAG engine: tickets are the graph, and chaining happens
// by handlers publishing events / updating ticket state, which relay
// subscribes to.
//
// Handlers (v1):
//
//	relay.jobs.enqueue      {handler, body?, run_at?, key?, retries?, ticket_id?, quiet?} -> {job_id}
//	relay.jobs.cancel       {job_id?, key?}                                               -> {ok}
//	relay.jobs.list         {status?, handler?, limit?}                                   -> {jobs: [...]} (read-only)
//	relay.schedules.create  {name, handler, body?, cron, enabled?}                        -> {schedule}
//	relay.schedules.update  {name, handler?, body?, cron?, enabled?}                      -> {schedule}
//	relay.schedules.delete  {name}                                                        -> {ok}
//	relay.schedules.list    {}                                                            -> {schedules: [...]}
//
// v2 (not built): relay.webhooks.*, relay.subscriptions.* (outbound
// webhooks + subscription management).
//
// Execution semantics (non-negotiable):
//
//   - Claim-then-run; a crash between claim and completion re-fires on the
//     next sweep (at-least-once, always).
//   - Idempotency keys on every invocation, passed in the body; targets use
//     the SDK Deduper exactly as event handlers do. Non-idempotent targets
//     are caller error.
//   - Backoff that can't wedge: exponential, capped, with failing jobs
//     parked out of the drain path while backing off.
//   - Dedup by natural key: re-enqueueing an already-queued key is a no-op
//     update, per the converge convention.
//   - Long jobs: handlers must complete or checkpoint within the target's
//     shim budget (30s default unless the handler has a named server
//     Timeouts entry). Split long work into chained idempotent steps that
//     read ticket state rather than relay-passed cursors.
//   - Ticket reporting defaults on with a quiet flag: every linked job posts
//     a one-line terminal-state comment unless enqueued with quiet: true.
//   - Status reads never mutate. Re-enqueue by key never duplicates.
//
// Configuration comes from /etc/omni/relay-plugin.ini (production) or
// configs/relay-plugin.ini (dev fallback), read directly — never from the
// environment. The single exception is the RELAY_DATABASE_URL secret, which
// arrives via the secret manager (systemd EnvironmentFile / drop-in) when
// it carries a password; the ini's peer-auth default carries none.
//
//	RELAY_DATABASE_URL  Postgres URL for relay's own tables (jobs,
//	                    schedules). Required — without it the plugin
//	                    registers as needs-configuration. A passworded URL
//	                    travels via the secrets env file, never the ini. The
//	                    dev fallback database is per project under
//	                    `omni dev --all` (omni_<project>_relay, from the
//	                    supervisor's --project); a URL set here is used as written.
//	RELAY_WORKERS       concurrent dispatches (default 4; I/O-bound HTTP waits)
//	RELAY_POLL_INTERVAL sweep cadence (default 15s; documents granularity)
//	RELAY_RETENTION_DAYS completed-history pruning horizon (default 30)
//	RELAY_MAX_ATTEMPTS  default per-job retry budget (default 5)
//	RELAY_SCHEDULES     optional JSON array of file-declared schedules,
//	                    [{name, handler, cron, body?, enabled?}]. Authoritative
//	                    for the names it declares: converge creates/updates
//	                    origin=config rows and drops config rows whose entry
//	                    disappeared. API-created (origin=api) rows are never
//	                    touched, so they survive restarts.
package main

import (
	"context"
	_ "embed"
	"log"
	"os"
	"os/signal"
	"syscall"

	"example.com/omni/plugin"
)

//go:embed relay.dsl
var relayVocabulary string

func main() {
	repoAnchor = plugin.RepoDirFromArgs(os.Args[1:])
	// Non-secret config first: ini file or hardcoded dev defaults.
	// Only the database secret may come from the environment.
	cfg, cfgReason := loadRelayConfig(plugin.ProjectFromArgs(os.Args[1:]))

	creds, err := plugin.Connect("relay-plugin", plugin.ConnectConfigFrom(cfg.Endpoint, plugin.ReadSecrets(plugin.SecretsPaths("relay-plugin", "")...), os.Args[1:]))
	if err != nil {
		log.Fatalf("relay plugin: credentials: %v", err)
	}

	p, err := plugin.New(creds)
	if err != nil {
		log.Fatalf("relay plugin: %v", err)
	}
	p.Name = "relay"
	// Declared manifest (permissions.txt beside the binary or module root):
	// what this plugin needs beyond its own fragment tables. Announced at
	// registration and recorded on the Plugins row; an operator approves
	// it through an AccessRequests ticket.
	if grants, err := plugin.PermissionsFromDir(""); err != nil {
		log.Printf("relay plugin: permissions: %v", err)
	} else {
		p.Permissions = grants
	}
	// Role templates (roles.txt beside the binary or module root): the
	// tenant roles instantiated per group when the operator enables the
	// module for it. Announced at registration and recorded as
	// declared_roles; never instantiated at root.
	if roles, err := plugin.RolesFromDir(""); err != nil {
		log.Printf("relay plugin: roles: %v", err)
	} else {
		p.SetRoles(roles)
	}
	// Exactly one owner of timers. Same-identity takeover covers restarts:
	// a displaced session exits outright so a zombie can't double-fire.
	p.HandlerMode = plugin.ModeExclusive
	// First real user of the proposal mechanism: the fragment rides the
	// registration frame, the server records it as a proposal, and an
	// operator approves it via POST /schema/apply. Until then the server
	// reports needs-schema — its finding, not ours.
	p.Schema = relayVocabulary
	declareConfig(p, cfg)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if cfgReason != "" {
		// A missing value never fixes itself: report it on the
		// registration row where an operator can see it, rather than
		// crash-looping under systemd where nothing surfaces.
		log.Printf("relay plugin: %s — registering as unconfigured", cfgReason)
		if rerr := p.RunUnconfigured(ctx, "%s", cfgReason); rerr != nil && rerr != context.Canceled {
			log.Fatalf("relay plugin: %v", rerr)
		}
		return
	}

	// Relay's tables live beside RELAY_DATABASE_URL (search pattern): own
	// database, forward-only migrations, nothing in the engine to change.
	store, err := openPGStore(ctx, cfg.DatabaseURL)
	if err != nil {
		// Operational fault (database not up yet): exit non-zero and let
		// systemd retry — this CAN fix itself.
		log.Fatalf("relay plugin: database: %v", err)
	}
	defer store.Close()
	log.Printf("relay plugin: database ready")

	// File-declared schedules converge before serving: a deleted entry
	// drops that config-origin schedule, exactly like SEARCH_SOURCES.
	// A malformed value is fatal — starting while silently ignoring the
	// operator's declaration would fire a timer nobody asked for.
	if err := convergeFileSchedules(ctx, store, cfg.SchedulesRaw); err != nil {
		log.Fatalf("relay plugin: RELAY_SCHEDULES: %v", err)
	}

	// Invoking work goes through the /plugin/<handler> HTTP shim with
	// relay's own API key, exactly like search's newPluginCaller reaches
	// git.readdir. No direct plugin-to-plugin addressing; the server
	// authenticates relay and vouches its plugin-kind identity.
	call, err := newPluginCaller(creds.Endpoint, creds.APIKey)
	if err != nil {
		log.Fatalf("relay plugin: %v", err)
	}

	eng := newEngine(store, call, &graphQLCommentWriter{p: p}, cfg)
	eng.registerHandlers(p)
	eng.subscribeEvents(p, cfg.EventRulesRaw)

	// The sweep starts before the websocket connects: due work must not
	// wait for a registration round-trip, and a restart reconciles rather
	// than trusting whatever the last process left claimed.
	go eng.run(ctx)

	log.Printf("relay plugin: connecting to %s (%s)", creds.Endpoint, configDescribe(cfg))
	if err := p.Run(ctx); err != nil && err != context.Canceled {
		log.Fatalf("relay plugin: %v", err)
	}
}
