# Core plugins roadmap: shared infrastructure as official plugins

Derived from the SaaS feature corpus (`saas-corpus/`, 270 features across
32 app types): every capability below is demanded by features in ≥3
unrelated verticals, measured by mining the corpus for infrastructure
verbs (email, schedule, charge, render, audit, …). Numbers cited are
feature counts, approximate — keyword overlap, not exact classification.

## Decision rule (when shared infrastructure becomes a core plugin)

1. Demanded across ≥3 unrelated verticals (evidence below).
2. Carries operational burden no product team should repeat: secrets,
   deliverability/reputation, money movement, or security boundaries.
3. Fits one deploy unit: one credential set, one failure domain, one
   systemd service (see [Plugins](plugins.md#design-rules), "split along risk").

Anything failing (2) stays a library or a product plugin, no matter how
widely demanded. Anything failing (1) is a product plugin until a third
vertical integrates it.

## What omni already owns (do not duplicate)

- Identity: Users, ApiKeys, OAuthIdentities, Groups, RolePermissions
  (core-auth.dsl). SCIM push provisioning lives in the auth plugin. Gap:
  enterprise SAML — extend auth, not a plugin.
- Files: Folders/Files/FileAcls over B2 + Cloudinary backends. Extend
  (renditions, virus scan) rather than duplicate.
- Events: ephemeral pub/sub (internal/eventbus). Durable delivery is the
  gap — see `relay` below.
- Search: the search plugin itself (hybrid keyword + vector).
- AI metering: AiCalls table. AI capabilities (chat turns, transcription in
  the chat plugin) stay product-level; no AI core.
- Rate limiting: internal/ratelimit middleware. Product-level policies
  stay with callers.

## Proposed core plugins (in build order)

### 1. `comms` — outbound comms (email now, SMS/push later)

- Demand: ~26 features reference email (notifications, dunning ladders,
  reminders, receipts, billing-portal, sms-marketing, …); SMS/voice/push
  add a dozen more.
- Handlers: `comms.send {channel, to, template, vars}`, plus
  `comms.templates.*` when volume justifies it.
- Config (declares schema like every configured plugin): provider key,
  from-address, per-channel rate limits. No provider key →
  `needs-configuration` (the standard pattern), never a crash-loop.
- Vocabulary: contacts, a message log with recipients and auth
  verdicts, and mailboxes that file into a group (see the
  [comms page](plugins/comms/comms.md)).
- Why core: deliverability (SPF/DKIM, reputation, bounces) is ops work,
  provider keys are secrets, and every vertical needs it on day one.

### 2. `relay` — durable background work: schedules + queue + webhooks

One postponement-and-retry engine with three triggers, because all three
are the same durability primitive (persisted work items, at-least-once,
surviving restarts):

- `jobs.enqueue {handler, payload, run_at, retries}` — durable queue.
  Today's eventbus is explicitly ephemeral; anything that must survive a
  restart (dunning retries, bulk sends, converged syncs) needs this.
- `jobs.schedule {cron, handler, payload}` — durable timers. Every
  plugin hand-rolls its own loop today (git pull, search sweeps, mci
  scheduler); one supervised implementation kills a bug class.
- `webhooks.deliver {url, payload, secret}` — signed deliveries with
  retry, backoff, and a delivery log. This is what the api-webhooks
  feature needs and no product should hand-roll (replay attacks live
  here).
- Demand: ~69 schedule refs, ~35 queue refs, 8 webhook refs, plus the
  automation/dunning features that assume retries exist.
- Vocabulary: own jobs/schedules/endpoints tables (plugin-owned .dsl,
  proposed not applied — same pattern as every plugin's schema).
- Split point (per "split along risk"): if webhook volume ever threatens
  timer accuracy, deliveries move to a second process. Not on day one.

### 3. `billing` — metering, rating, dunning, entitlements

- Demand: ~37 payment refs; money movement with provider secrets.
- Handlers: `billing.meter {…}`, `billing.rate`, `billing.dunning.*`,
  `billing.entitlements.check`. Complements the existing Plans table;
  provider adapter (Stripe first) behind the handlers.
- Config: provider keys, webhook endpoint secret, dunning policy knobs.
- Why core, not product: money + secrets + every SaaS needs it, and the
  dunning/entitlement logic is identical across verticals. The verticals
  keep their own price books; the engine is shared.

### 4. `render` — documents to PDF

- Demand: ~18 direct refs (receipts, invoices, certificates, statements,
  transcripts, reports) plus every vertical's paperwork.
- Handlers: `render.document {template, data}` → bytes + content hash.
  Templates live with the calling product; the renderer owns the
  headless-browser ops and the template-injection boundary.
- Why core: template injection is a security boundary and browser
  maintenance is toil. One sandboxed renderer beats six product-local ones.

### 5. Audit trail — engine table, NOT a plugin

- Demand: explicit in 8 features, implicit wherever HIPAA/FERPA/SOC 2
  appear (ehr, sis, legal, finance). It is also the sales unlock for
  regulated verticals.
- Must be server-owned (same pattern as Plugins): plugins
  must not write their own audit, since they could rewrite history.
  Append-only table, standard GraphQL surface, server is the only writer.
- Do this before courting regulated verticals; after it, their
  compliance stories compose instead of each being custom.

## Explicitly deferred (with tripwires)

- Voice/telephony: product plugin per vertical need. A thin shared PSTN
  sender paralleling `comms` only if a second voice consumer appears.
- E-signature: product plugin first (leases, quotes); promote to core on
  the third vertical integration.
- Calendar/geo/translation: library helpers or product-level. Geo is the
  weakest case (fleet-grade GPS is product territory); i18n has ZERO
  corpus demand — do not build until a vertical asks.
- Enterprise SSO/SCIM: extend core-auth, not a plugin (identity must
  stay in the trust root).

## Sequencing

`comms` → `relay` → `billing` → `render` → audit table. Each ships the
standard four things (binary, vocabulary-if-any, identity, packaging +
roster drop-in) and each declares its config schema so the plugins page
renders it with zero garnish changes.
