// Command wiki is the GLFM wiki plugin for the omni server. It reads markdown
// files from the omni server's Files store or the git plugin (over HTTP),
// derives the sidebar hierarchy from YAML front matter and directory
// structure, and serves page content to garnish's wiki viewer.
//
// Pages are kept in memory: fully built on startup, then reloaded incrementally
// on backend change events (and on wiki.refresh), re-downloading only the files
// that actually changed. The plugin owns four tables (wiki.dsl): WikiSignatures and
// WikiTranslations, which it only ever adds rows to, WikiSchedules, the drafts to publish
// at a set time, and WikiSearchFeedback. Until an operator applies them signing, scheduling
// and feedback are unavailable, what translations were made from is forgotten with a
// restart, and everything else works.
//
// Handlers:
//
//	wiki.tree           { draft?, include_hidden?, lang?, files? } -> { nodes: [PageNode], root?: PageNode, lang?, languages?: [{code, name, folder}] };
//	                                                  hidden pages are left out unless include_hidden or draft; lang picks a language,
//	                                                  the default without it; files: the folders as they are, every language
//	wiki.languages      { slug | path, draft? }       -> { path, lang, languages: [{code, path, older?}] }: the languages a page is in
//	wiki.translations   { draft?, changed? }          -> { draft, languages, pages: [{path, translations: {code: {path, state, error?}}}], extra, model } (editors)
//	wiki.translation.confirm  { draft?, paths }       -> { confirmed } (editors): these translations say what their pages say
//	wiki.translation.guidance { lang, draft? }        -> { draft, path, created } (editors): a form for a language's guidance
//	wiki.translate      { draft?, pages? | folder? | changed?, languages?, only? } -> a job (editors); it saves to the draft as it goes
//	wiki.translate.status { job? | draft? }           -> { jobs: [job] } (editors)
//	wiki.translate.cancel { job }                     -> the job (editors)
//	wiki.page           { slug | path | link, from?, draft?, version? } -> { title, body, path, source, front_matter, version, head, owner, doc_version, hidden } | { moved }
//	wiki.meta_schema    {}                            -> { fields: [MetaField], groups_in_use: [group] }
//	wiki.refresh        {}                            -> { ok: true }
//	wiki.reindex        {}                            -> { ok: true, pages } (publishers): every published page to the search index again
//	wiki.save           { slug | path, body | source, remove_front_matter?, base_version?, draft?, message? } -> { draft, version, commit }
//	                                                  (a save that adds new errors, a stale base or a moved draft is a NOT_ALLOWED error)
//	wiki.save_many      { draft?, draft_name?, message, expect_head?, files: [{path | slug, body | source, remove_front_matter?, base_version?, review?, review_version?, moved_from?}], deletes: [{path | slug, base_version?}] }
//	                                                  -> { status: saved | invalid | stale | moved, draft, ... }; invalid: the change
//	                                                     adds new errors (a delete's inbound links count) and nothing was written;
//	                                                     saved has reviews: {path: {version, review, people?}} for the pages that sent one,
//	                                                     or review_error when the pages are saved and the reviews are not
//	wiki.page_path      { folder?, title, folder_page?, deck?, draft? } -> { path, slug }
//	                                                  deck asks for a deck of slides, a .ss file, whose slug keeps its extension
//	wiki.validate       { draft?, files?: [{path, source}], removed?: [path], scope? } -> { head, trunk, files: [{path, findings}], counts }
//	                                                  (link, image and front-matter findings)
//	wiki.inbound        { draft?, paths: [path] }  -> { links: [{from, to, target, occurrence, line, text}] }
//	wiki.problems       { draft?, severity? }      -> { head, files: [{path, findings}], counts }: the whole wiki's (editors)
//	wiki.data.read      { path | link, from?, draft? } -> { path, name, file_id, url, expires_at } | { path, missing: true }
//	                                                  (a data file: .json .yaml .yml .csv .txt; wiki.page, wiki.save_many
//	                                                  and wiki.history take its path too, and wiki.tree lists them with data: true)
//	wiki.image.read     { slug, ref, draft? }          -> { path, file_id, url, expires_at } | { path, missing: true }
//	wiki.image.upload   { name, type, size }           -> { upload, url, method, headers: [{name, value}], expires_at } (editors)
//	wiki.image.save     { slug, ref, upload | file_id, draft? } -> { draft, path, ref, written }
//	wiki.image.import   { slug, ref, url, draft? }     -> as wiki.image.save; fetches the picture at url, ref has no extension
//	wiki.pdf            { group_id?, path | folder | guide, draft?, exclude?, lang?, archived? }
//	                                                     -> { file_id, url, expires_at, name, pages, bytes, partial, left_out }
//	                                                     url reads it for 5 minutes, with no grant on Files; the PDF is in the .wiki-pdf
//	                                                     folder of the group, by default the caller's; exclude needs partial: true on the document's page
//	wiki.pdf.outline    { path | folder | guide, draft?, lang?, exclude? } -> { title, partial_allowed, entries: [{level, title, path}], stranded }
//	wiki.guides         { draft?, lang? }             -> { folder, guides: [{path, title, page?, problems}] }
//	wiki.guide.create   { draft, title }              -> { draft, path } (editors): an empty guide, and its own page
//	wiki.guide          { path, draft?, lang?, source? } -> { path, title, page, page_exists, source?, version?, head?, lines, problems }
//	wiki.drafts.list    { mine? }                     -> { drafts: [{id, name, creator, creator_name, assignee, assignee_name, created, updated, head, pages, errors, pushed, signatures, review, schedule?, error?}] }
//	                                                     creator_name, assignee_name: the display name, else what creator, assignee hold;
//	                                                     signatures: {needed, waiting, people, any_of?}; review: {comments_open, suggestions, unreadable?}; errors is the publish gate's count of new errors, cached per (head, trunk);
//	                                                     a draft that fails to check still lists, with error; mine keeps the
//	                                                     caller's own and assigned drafts
//	wiki.draft.details  { draft }                     -> the row, plus { comments, comments_text, changes: [{path, status, version, old_version}], review_pages, diagnostics }
//	wiki.draft.assign   { draft, assignee }           -> { ok: true }; "" unassigns; retries once if the details moved
//	wiki.draft.rename   { draft, name }               -> { ok: true, name }; the id, and so every link to the draft, stays
//	wiki.people         { query? }                    -> { people: [{ id, name, email }] }: who a draft can be assigned to, or a comment mention
//	wiki.draft.create   { name }                      -> { id, name }; the caller is recorded as the draft's creator
//	wiki.draft.publish  { draft, message?, statuses?, minor_correction? } -> { ok: true, status: "published", commit, unrecorded?, message? }
//	                                                     (publishers only); validated and its signatures checked at the
//	                                                     draft's head against trunk, then git.publish pinned to both;
//	                                                     with statuses: true refusals are
//	                                                     { status: unresolved | invalid | change_log | unsigned | moved | trunk_moved | conflict, ... },
//	                                                     otherwise errors; the draft is kept on every refusal
//	wiki.draft.publish_check { draft }                -> { head, trunk, behind, new_errors, suggestions, comments_open, unsigned, minor_correction, stale_translations, change_logs?, schedule?, can_schedule }:
//	                                                     what a publish would refuse now, and what else to know; writes nothing
//	wiki.draft.schedule { draft, publish_at, head?, message?, minor_correction? } -> { status: scheduled | invalid | unresolved | moved, ... } (publishers only)
//	wiki.draft.unschedule { draft }                   -> { ok: true, cancelled } (editors)
//	wiki.draft.sync     { draft, head?, trunk?, choices? } -> { status: synced | up_to_date | conflict | unresolved | moved, ... } (editors)
//	wiki.draft.revert   { draft, paths, head? }       -> { status: reverted | moved, head, versions } (editors): paths as they were published
//	wiki.draft.discard  { draft }                     -> { ok: true }; only the draft's creator (else NOT_ALLOWED)
//	wiki.draft.discard_any { draft }                  -> { ok: true } (publishers only): anyone's draft
//	wiki.can_publish    {}                            -> { publisher: true } (publishers only; a refusal means "not a publisher")
//	wiki.improve        { text }                      -> { text }: a model's better version of a piece of markdown, through the chat
//	                                                     plugin as the caller (editors); nothing is written
//	wiki.autolink       { text, path, draft? }        -> { text, links }: the text with links on the pages it names by title (editors);
//	                                                     no model is asked and nothing is written
//	wiki.access         {}                            -> { read, edit, publish, improve }: the caller's own grants and the store's
//	                                                     capabilities; advice for a client, no handler decides on it
//	wiki.draft.pages    { draft }                     -> { pages: [slug] }
//	wiki.draft.comments { draft }                     -> { comments: [{at, author, author_name, text, datetime, comment}] }; on the draft's details
//	                                                     branch (never trunk); a legacy comments file in the draft is merged in
//	wiki.draft.comment  { draft, comment }            -> { ok: true }; appended to the details branch
//	wiki.review.read    { draft, path }               -> { version, review, people? }: a page's comments and pending suggestions (glimmer's
//	                                                     editors.Review), on the details branch, never in the page or on trunk;
//	                                                     people: {user id: display name} of who is in it (names.go)
//	wiki.review.comment { draft, path, review, review_version? } -> { version, review, people? }; merges the comments of review; suggestions may not change
//	wiki.review.write   { draft, path, review, review_version?, moved_from? } -> { version, review, people? } (editors): suggestions too
//	wiki.signatures.state { draft }                   -> { available, head, requested, satisfied, can_sign, cannot_sign?, last_title, minor_correction,
//	                                                     pages: [{path, change, requirement, signers, any_of?, fingerprint, signed, missing,
//	                                                     missing_any_of?, stale, ...}] }; one of any_of has to sign when a draft
//	                                                     drops a published page's signers or deletes it
//	wiki.signatures.request { draft }                 -> { requested: true, requested_by, requested_at, missing, any_of?, emails: [{email, status, error?}] }
//	wiki.signatures.unrequest { draft }               -> { requested: false }; signatures already given stay
//	wiki.signatures.history { path }                  -> { available, rows, truncated }; everything recorded about a page
//	wiki.sign           { draft, title, pages: [{path, fingerprint}] } -> { status: signed | changed | not_required | not_requested |
//	                                                     undetermined, head, pages }; needs a fresh sign-in; all pages or none
//	wiki.sign.withdraw  { draft, page, reason? }      -> { status: "withdrawn" }; the caller's own signature only
//	wiki.history        { slug | path, draft?, limit? }      -> { history: [{sha, date, message, author, authors, version, before, diff, doc_version, pdf}], more,
//	                                                     archived: [{name, date, version, source}] }; each publish is one version
//	wiki.history.restore { slug | path, version, draft? }    -> wiki.save_many's answer, or { status: "unchanged", draft } (editors)
//	wiki.find_pages     { query, k? }                        -> text listing of matching pages (title then slug), /<slug> links
//	wiki.get_page       { slug | path }                      -> text page: # title, Page link, body
//	                    { slug | path, source: true | draft } -> { path, link, draft?, front_matter, source }: the file, to edit it
//	wiki.search         { query, k?, mode? }                 -> text hits over the wiki repo, run as the caller, ending with the search plugin's ## Sources
//	wiki.search.query   { query, mode: smart | word | title, lang?, guides?, unlisted?, exclude?, k? }
//	                                                     -> { hits: [{path, slug, title, marks?, sections?: [{title, trail?, anchor?, excerpt, marks?}]}], total, cut? };
//	                                                     for a screen (search.go); smart runs as the caller, word and title need no search plugin
//	wiki.search.answer  { question, split?, style?, instructions?, lang?, guides?, unlisted?, exclude? }
//	                                                     -> { confidence: high | partial | none, text?, parts?: [{question, answered, text?, sources?}],
//	                                                     sources: [{path, slug, title, sections, cited, parts}] }; the search plugin's search.answer, as the caller
//	wiki.search.options {}                            -> { smart, answers, default_style?, rules?, max_*_bytes? }: what the caller can use
//	wiki.search.feedback { query, path?, comment?, kind?: reported | unanswered } -> { ok: true }; a row of WikiSearchFeedback
//	                      with rows, query, answer and options answer the page search.glimmer.go: see search_rows.go
//	wiki.search.reports { offset?, limit?, zone? }           -> { rows, total }: those rows for a page's list, read as the caller
//	wiki.sheet.rows     { lang?, offset, limit }             -> { may, progress, style, rules, in, rows, … }: the caller's list of questions, for
//	                                                     the page answer_sheet.glimmer.go (sheet.go)
//	wiki.sheet.load     { file: {name, data} }               -> {}; data is a CSV file in base64. Then add {row?}, edit {row, question?, instructions?,
//	                                                     answer?, source?, use?}, remove {row | all}, ask {row | others}, stop {}, how {style?, in?}
//	wiki.sheet.file     {}                                   -> { name, text }: the list as a CSV file
//	wiki.grep           { query, folder?, k? }               -> { hits: [{path, title, link, line, text}], truncated? }
//	wiki.get_history    { path, draft?, limit? }             -> { path, link, draft?, history: [{sha, date, author, message, diff}], truncated? }
//	wiki.save_page      { path, content, message, draft?, draft_name? } -> { status: saved, draft, path, link, validation_errors, validation_unavailable?, warnings };
//	                                                     saves with errors too (tools_drafts.go)
//	wiki.list_drafts    { mine? }                            -> { drafts: [{draft, name, pages, creator?, assignee?, updated?, validation_errors, open_suggestions, open_comments, ...}], truncated? }
//	wiki.get_draft      { draft }                            -> the draft, plus { changes, validation_errors: [finding], suggestions?, comments, waiting_for? }
//	wiki.plan_addition  { text, path?, ... }                 -> the page and line a fact goes to, and what the wiki says like it; writes nothing (addition.go)
//	wiki.apply_addition { path, operation?, anchor_text, insertion | replacement, ... } -> { draft, draft_name, path, link, status: suggested | edited }
//	wiki.extract_additions { text }                          -> { claims: [{id, text, kind, source_quote}] }
//	wiki.apply_additions { additions: [...], draft_name? }   -> { draft, draft_name, pages, merged?, rejected? }
//	wiki.check_coverage { question, answer, exclude_prefixes?, k?, recheck? } -> { verdict, missing_facts, contradictions, evidence, skipped_facts, rationale, claims, recheck?, passages }
//	wiki.check_text     { text }                             -> { compliant, summary, violations, rules }; with WIKI_RULES_PAGE only
//
// It publishes the ephemeral event wiki.changed {draft, head?, paths?} when
// what it answers has changed (events.go).
//
// Card and page views (drafts, history, problems, signatures) are <kind>.glimmer.go files
// (pages/) — real glimmer files garnish designs and parses — loaded directly by
// garnish's folder loader and served over wiki.views.describe elsewhere. They are
// built into the binary, which is all the package installs.
//
// What a handler can do is what the store declares (backend.Capability,
// logged at startup). Saves and drafts need the git backend's; on the server
// backend, a Reader only, they answer an error naming the capability. A save
// with no draft forks one off the default branch
// and answers its id — the caller rides it for subsequent saves.
//
// Configuration comes from /etc/omni/wiki-plugin.ini (production) or
// configs/wiki-plugin.ini (dev fallback), read directly — never from the
// environment.
//
// Required:
//
//	OMNI_ENDPOINT   — omni server HTTP endpoint, e.g. http://localhost:8080/query
//
// There is no API key to manage: the plugin runs on the server's host and
// gets an ephemeral key from the loopback-only /plugin/bootstrap endpoint
// at startup.
//
// Backend selection (WIKI_BACKEND, default "git"):
//
//	git (default):
//	  WIKI_GIT_WORKTREE   — git plugin worktree name; "" = default branch.
//	  WIKI_CONTENT_DIR    — the folder of the repository that is the wiki's
//	                        root; "" = the repository's own root.
//	  Reloads when the git plugin publishes "git.changed" (on a pull that
//	  advances the branch, or a publish that lands). A publish reloads
//	  itself too, so it reloads twice; harmless, as reload is an
//	  incremental, atomic swap.
//	server:
//	  reads .md and .ss files from the omni server's Files store (same files as the
//	  garnish file editor); no extra config required. Reloads on the Files
//	  table's filesEvents.
//
// Both backends are event-driven — the plugin never polls.
//
// Optional:
//
//	WIKI_RULES_PAGE      — file path of the page whose rules wiki.check_text
//	                       holds a text against; "" = there is no such tool
//	WIKI_SEARCH_REPO_ID  — repo_id for search plugin indexing (default: "-",
//	                       which disables search indexing)
//	WIKI_IMPROVE_PROMPT  — what the model is told for wiki.improve; "" = the
//	                       built-in words, "-" switches it off
package main

import (
	"context"
	_ "embed"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // plugin.Window.Time, on a host without zones

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni/plugin"
	"example.com/omni/plugin/ask"
)

//go:embed wiki.dsl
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
	// A render child draws one document and reads no configuration.
	if len(os.Args) == 2 && os.Args[1] == pdf.ChildCommand {
		if err := pdf.Child(os.Stdin, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}

	repoAnchor = plugin.RepoDirFromArgs(os.Args[1:])

	// Non-secret config first: ini file or hardcoded dev defaults.
	// The environment is ignored for configured keys.
	cfg, cfgReason := loadWikiConfig()

	creds, err := plugin.Connect("wiki-plugin", plugin.ConnectConfigFrom(cfg.Endpoint, plugin.ReadSecrets(plugin.SecretsPaths("wiki-plugin", repoAnchor)...), os.Args[1:]))
	if err != nil {
		log.Fatalf("wiki plugin: credentials: %v", err)
	}

	p, err := plugin.New(creds)
	if err != nil {
		log.Fatalf("wiki plugin: %v", err)
	}
	p.Name = "wiki"
	// Announced at registration and recorded on the Plugins row: permissions.txt
	// is what this plugin needs beyond its own fragment tables, granted when an
	// operator approves the AccessRequests ticket the server files for it.
	// roles.txt holds the tenant roles, instantiated per group when the operator
	// enables the module for it; never at root.
	if err := p.AnnounceManifest(permissionsTxt, rolesTxt); err != nil {
		log.Fatalf("wiki plugin: %v", err)
	}
	p.HandlerMode = plugin.ModeExclusive
	p.Schema = vocabulary

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if derr := declareConfig(p, cfg); derr != nil {
		// Missing schema ini (wrong working directory, undeployed
		// file) never fixes itself — register dark with the reason.
		log.Printf("wiki plugin: config schema: %v — registering as unconfigured", derr)
		if err := p.RunUnconfigured(ctx, "config schema: %v", derr); err != nil && err != context.Canceled {
			log.Fatalf("wiki plugin: %v", err)
		}
		return
	}

	// An unrecognised backend name is a typo in the config, not a
	// transient fault — restarting will never resolve it, so register
	// and say so rather than crash-looping where nobody can see it.
	if cfgReason != "" {
		log.Printf("wiki plugin: %s — registering as unconfigured", cfgReason)
		if err := p.RunUnconfigured(ctx, "%s", cfgReason); err != nil && err != context.Canceled {
			log.Fatalf("wiki plugin: %v", err)
		}
		return
	}

	all := append([]Config{cfg}, cfg.Repositories...)
	repos := newRepositories(p.Client.CallerMayInvoke)
	for _, c := range all {
		repos.add(c, newServer(p, c, all))
	}
	repos.register(p)

	// Refresh strategy by backend — both event-driven, neither polls. Reload
	// is incremental, so an event only downloads the file that changed.
	switch cfg.Backend {
	case "git":
		// The git plugin publishes gitChangedEvent when a pull advances the
		// default branch.
		p.OnEventTypes([]string{gitChangedEvent}, func(ctx context.Context, e plugin.Event) error {
			repos.reloadFor(gitRepoOf(e))
			return nil
		})
	default:
		// The server backend's content lives in the omni Files table, which
		// emits filesEvents on every create/update/delete. A bulk upload fires
		// one event per file; debounce so the burst coalesces into a single
		// reload instead of one full List (and re-download of changed files)
		// per file touched.
		reloadDebounced := newDebouncer(750*time.Millisecond, func() {
			if err := repos.list[0].srv.reload(); err != nil {
				log.Printf("wiki plugin: reload on filesEvents: %v", err)
			}
		})
		p.OnEvent("filesEvents", nil, func(ctx context.Context, _ plugin.Event) error {
			reloadDebounced.trigger()
			return nil
		})
	}

	// An event is told once, to who listens. What was published between the load above
	// and the first subscription, or while omni was away, is read when a subscription
	// stands. The one hook runs on the one subscription's goroutine.
	stopCatchUp := func() {}
	p.OnSubscribe(func(ctx context.Context, _ string) {
		stopCatchUp()
		ctx, stopCatchUp = context.WithCancel(ctx)
		for _, r := range repos.list {
			go r.srv.catchUp(ctx)
		}
	})

	// The backend may not be registered yet at startup (start order) or
	// may be down: retry the initial load in the background with a capped
	// backoff until the first success, then stop. Event-driven reloads
	// count as the first success too, so the loop exits if one lands first.
	for _, r := range repos.list {
		if !r.srv.isLoaded() {
			go r.srv.retryInitialLoad(ctx)
		}
	}

	// Sweep expired staging uploads: one sweep at startup, then every hour
	// until the plugin's context ends. Runs in its own goroutine so startup
	// is never blocked on Files storage.
	go func() {
		for {
			n, err := sweepStaging(ctx, pluginFileStore{p: p}, time.Now())
			if err != nil {
				log.Printf("wiki plugin: staging sweep: %v", err)
			}
			if n > 0 {
				log.Printf("wiki plugin: staging sweep deleted %d row(s)", n)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	}()

	for _, r := range repos.list {
		if r.srv.schedules != nil {
			go r.srv.runSchedules(ctx)
		}
	}

	log.Printf("wiki plugin: connecting to %s", creds.Endpoint)
	if err := p.Run(ctx); err != nil && err != context.Canceled {
		log.Fatalf("wiki plugin: %v", err)
	}
}

// newServer is the server of the repository cfg describes, one of all, with its
// pages loaded, or waiting for retryInitialLoad when they could not be.
func newServer(p *plugin.Plugin, cfg Config, all []Config) *server {
	// Build the store, and what opens it at a draft.
	src, at, err := buildSource(p.Client, cfg)
	if err != nil {
		log.Fatalf("wiki plugin: %v", err)
	}
	log.Printf("wiki plugin: store capabilities: %v", src.Capabilities())

	// Optional search indexing; "-" disables it.
	var sc *searchClient
	searchRepoID := cfg.SearchRepoID
	if searchRepoID != "-" {
		sc = newSearchClient(p.Client, searchRepoID)
		sc.of(cfg)
	}

	srv := &server{src: src, searchClient: sc, files: pluginFileStore{p: p}, pdfs: pluginFileStore{p: p}, drawPDF: pdf.Render, brand: cfg.Brand, scope: cfg.SignScope, rulesPage: cfg.RulesPage, repo: cfg.Name, group: cfg.GroupID, guideChangeLog: cfg.GuideChangeLog}
	// wiki.search runs as the caller: hand-built search requests carry the
	// token Bearer chooses for their context, the caller's delegated token
	// under plugin.AsCaller.
	srv.callerBearer = p.Client.Bearer
	// wiki.access asks the server what the caller may do, as the caller.
	srv.graph = p.Client
	// Whatever needs a language model asks the chat plugin's, as the caller.
	model, err := ask.New(p.Client)
	if err != nil {
		log.Fatalf("wiki plugin: %v", err)
	}
	srv.model = model
	srv.improver = newImprover(model, cfg.ImprovePrompt)
	// wiki.changed tells clients to read again; see events.go.
	srv.publish = publishFor(p, cfg)
	srv.keepFeedback = feedbackIn(p.Client)
	srv.readFeedback = feedbackFrom(p.Client)
	srv.notices.configure(cfg)
	if _, ok := backend.As[backend.Drafter](src, backend.CapDrafts); ok {
		srv.gitAt = at
		srv.val = validate.NewEngine(gitValidateSource{at: at}, validate.WithSchema(validateSchema()), validate.WithLanguages(languagesOf(cfg.SignScope)), validate.WithPolicy(cfg.Content.policy()), validate.WithFiles(guideKind))
		mail, err := newCommsMailer(p.Client)
		if err != nil {
			log.Fatalf("wiki plugin: %v", err)
		}
		records := gqlSigns{client: p.Client}
		srv.signs.store, srv.signs.people, srv.signs.mail = records, records, mail
		if len(all) > 1 {
			srv.signs.store = repoSigns{records, signedElsewhere(cfg, all)}
		}
		srv.signs.scope = cfg.SignScope
		srv.signs.repo = signRepo(cfg)
		srv.schedules = gqlSchedules{client: p.Client, repo: cfg.Name}
		srv.translations.model, srv.translations.store = model, gqlTranslations{client: p.Client}
	}

	log.Printf("wiki plugin: loading pages ...")
	if err := srv.reload(); err != nil {
		log.Printf("wiki plugin: initial load: %v — serving waiting state until backend is ready", err)
	} else {
		log.Printf("wiki plugin: loaded %d pages", len(srv.pages))
	}
	return srv
}

// namedHandler is one handler the plugin registers.
type namedHandler struct {
	name string
	fn   plugin.HandleFunc
}

// handlers is every handler the plugin registers. roles.txt names them, and
// roles_test.go checks every one is granted to a role and publisherHandlers
// only to publishers (and, for now, editors).
func (s *server) handlers() []namedHandler {
	return append(s.withNotices(s.plainHandlers()), s.sheetHandlers()...)
}

// plainHandlers is every handler, without the mail that follows some.
func (s *server) plainHandlers() []namedHandler {
	return []namedHandler{
		{"wiki.tree", s.tree},
		{"wiki.page", s.page},
		{"wiki.languages", s.languages},
		{"wiki.translations", s.translationsHandler},
		{"wiki.translation.confirm", s.translationConfirm},
		{"wiki.translation.guidance", s.guidanceStart},
		{"wiki.translate", s.translateHandler},
		{"wiki.translate.status", s.translateStatus},
		{"wiki.translate.cancel", s.translateCancel},
		{"wiki.refresh", s.refresh},
		{"wiki.reindex", s.reindex},
		{"wiki.meta_schema", s.metaSchema},
		{"wiki.save", s.save},
		{"wiki.save_many", s.saveMany},
		{"wiki.page_path", s.pagePath},
		{"wiki.validate", s.validate},
		{"wiki.inbound", s.inbound},
		{"wiki.problems", s.problems},
		{"wiki.data.read", s.dataRead},
		{"wiki.image.read", s.imageRead},
		{"wiki.image.upload", s.imageUpload},
		{"wiki.image.save", s.imageSave},
		{"wiki.image.import", s.imageImport},
		{"wiki.pdf", s.pdf},
		{"wiki.pdf.outline", s.pdfOutline},
		{"wiki.guides", s.guideList},
		{"wiki.guide", s.guide},
		{"wiki.guide.create", s.guideCreate},
		{"wiki.drafts.list", s.draftsList},
		{"wiki.draft.details", s.draftDetails},
		{"wiki.draft.assign", s.draftAssign},
		{"wiki.draft.rename", s.draftRename},
		{"wiki.people", s.people},
		{"wiki.draft.create", s.draftCreate},
		{"wiki.draft.publish", s.draftPublish},
		{"wiki.draft.publish_check", s.draftPublishCheck},
		{"wiki.draft.schedule", s.draftSchedule},
		{"wiki.draft.unschedule", s.draftUnschedule},
		{"wiki.draft.sync", s.draftSync},
		{"wiki.draft.revert", s.draftRevert},
		{"wiki.draft.discard", s.draftDiscard},
		{"wiki.draft.discard_any", s.draftDiscardAny},
		{"wiki.can_publish", s.canPublish},
		{"wiki.access", s.access},
		{"wiki.improve", s.improve},
		{"wiki.autolink", s.autolink},
		{"wiki.draft.pages", s.draftPages},
		{"wiki.draft.comments", s.draftComments},
		{"wiki.draft.comment", s.draftComment},
		{"wiki.review.read", s.reviewRead},
		{"wiki.review.comment", s.reviewComment},
		{"wiki.review.write", s.reviewWrite},
		{"wiki.signatures.state", s.signaturesState},
		{"wiki.signatures.request", s.signaturesRequest},
		{"wiki.signatures.unrequest", s.signaturesUnrequest},
		{"wiki.signatures.history", s.signaturesHistory},
		{"wiki.sign", s.signPages},
		{"wiki.sign.withdraw", s.signWithdraw},
		{"wiki.history", s.history},
		{"wiki.history.restore", s.historyRestore},
		{"wiki.search.query", s.searchQuery},
		{"wiki.search.answer", s.searchAnswer},
		{"wiki.search.options", s.searchOptions},
		{"wiki.search.feedback", s.searchFeedback},
		{"wiki.search.reports", s.searchReports},
		{"wiki.views.describe", viewsDescribe},
	}
}

// gitChangedEvent is the ephemeral event the git plugin publishes when a pull
// advances the default branch. Cross-plugin wire contract — keep in sync with
// the git plugin's publisher.
const gitChangedEvent = "git.changed"

// buildSource builds the configured store, the one place a concrete store is
// made. at opens the same backend bound to a draft's worktree, and is nil for a
// backend without drafts.
func buildSource(omni *plugin.Client, cfg Config) (src backend.Store, at func(worktree string) (backend.Store, error), err error) {
	switch cfg.Backend {
	case "server":
		return backend.NewServerContentSource(omni), nil, nil
	case "git":
		at = gitOpener(omni, cfg.GitRepo, cfg.ContentDir)
		src, err = at(cfg.GitWorktree)
		return src, at, err
	default:
		// main rejects an unknown backend before it gets here, and
		// reports it as a configuration fault rather than exiting.
		return nil, nil, fmt.Errorf("unknown WIKI_BACKEND %q (server or git)", cfg.Backend)
	}
}

// gitOpener opens the git backend of the git plugin's repository repo ("" = its
// first) bound to a worktree ("" = trunk), with
// contentDir of the repository as its root.
//
// **invariant:** every store the plugin uses is opened here, so every path a
// handler sees or sends is the wiki's own: only backend.InFolder knows the
// content folder.
func gitOpener(omni *plugin.Client, repo, contentDir string) func(worktree string) (backend.Store, error) {
	return func(worktree string) (backend.Store, error) {
		src, err := backend.NewGitContentSource(omni, worktree)
		if err != nil {
			return nil, err // never a typed nil
		}
		src.Repo = repo
		return backend.InFolder(src, contentDir), nil
	}
}
