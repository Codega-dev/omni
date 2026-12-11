// Command accounting is omni's money loop: double-entry ledger postings,
// customer invoices with UBL documents, and rule-based bank reconciliation.
// It is a core plugin in the roster sense — every instance that touches
// money enables it, instances that don't leave it off — but architecturally
// it is an ordinary plugin: domain semantics live here, the server stores
// rows and enforces permissions by shape, and the engine audit trail (never
// this plugin) is where money movements are accounted for.
//
// Handlers (v1):
//
//	ledger.post { memo?, period, lines[{account, debit, credit}], key?,
//	              ticket_id? } -> { entry_id }
//	ar.invoices.create { number, issuer, issue_date, due_date?, currency,
//	                     lines[{description, quantity, unit_price}],
//	                     total, ubl?, ticket_id? } -> { invoice_id }
//	ar.invoices.get { invoice_id } -> { invoice }
//	reconcile.run { account, statement_lines[{date, amount, memo}],
//	                confidence? } -> { matched, exceptions[] }
//
// Every money write is idempotent on a natural key (ledger callers pass
// key, invoices key on number+issuer) because relay drives closes and
// dunning through here and at-least-once delivery is the assumed
// transport. Handler identity comes from the server-vouched envelope,
// never the request body.
//
// Configuration comes from /etc/omni/accounting-plugin.ini (production)
// or configs/accounting-plugin.ini (dev fallback), read directly — never
// from the environment. There is no API key to manage: the plugin runs on
// the server's host and gets an ephemeral key from the loopback-only
// /plugin/bootstrap endpoint at startup. There are no provider secrets in
// v1; bank-feed and tax-table keys (e.g. ACCOUNTING_BANK_FEED_KEY) will
// arrive with those integrations via the plugin's secrets file
// (/etc/omni/accounting-plugin.secrets), never the ini — see the ini header.
//
//	OMNI_ENDPOINT                  omni GraphQL endpoint (default http://localhost:8080/query)
//	ACCOUNTING_BASE_CURRENCY       ISO 4217 code the books keep. Required —
//	                               without it the plugin registers as
//	                               needs-configuration rather than running a
//	                               half-open ledger.
//	ACCOUNTING_FISCAL_START        fiscal year start, MM-DD (default 01-01).
//	ACCOUNTING_APPROVAL_THRESHOLD  postings at or above this amount need a
//	                               second look downstream (default 1000).
//	ACCOUNTING_AUTO_MATCH_CONFIDENCE  reconcile auto-applies at or above
//	                               this confidence, 0-1 (default 0.95).
package main

import (
	"context"
	_ "embed"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"example.com/omni/plugin"
)

//go:embed accounting.dsl
var vocabulary string

const (
	defaultEndpoint            = "http://localhost:8080/query"
	defaultFiscalStart         = "01-01"
	defaultApprovalThreshold   = 1000.0
	defaultAutoMatchConfidence = 0.95
)

// accountingConfigProd is the RPM-installed file. accountingOverlayPaths
// are the per-dev GUI-save targets (gitignored *.local.ini, one spelling
// per plausible CWD): saves in dev land here, never in the checked-in
// file below. accountingBasePaths are the shipped read-only sources the
// schema derives from — already dev-clean (localhost endpoint,
// code-matching defaults), so accounting needs no committed dev file.
// Production first, then the repo fallback for dev; the third entry
// covers `go run .` from inside plugins/accounting.
const accountingConfigProd = "/etc/omni/accounting-plugin.ini"

// repoAnchor is the omni checkout the dev supervisor built this plugin from,
// parsed from --repo-dir in main (empty in production and in single-project
// dev). A `dev --all` project server runs its plugins in the project's own
// directory, where the relative configs/ paths below do not exist; without
// the anchor the shipped ini is never found and the plugin exits on "no
// schema file".
var repoAnchor string

// accountingOverlays puts the repo-anchored candidate first (see repoAnchor). Callers use
// this, never accountingOverlayPaths directly.
func accountingOverlays() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "accounting-plugin.local.ini"), accountingOverlayPaths...)
}

// accountingBases puts the repo-anchored candidate first (see repoAnchor). Callers use
// this, never accountingBasePaths directly.
func accountingBases() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "accounting-plugin.ini"), accountingBasePaths...)
}

var accountingOverlayPaths = []string{
	"configs/accounting-plugin.local.ini",
	"../../configs/accounting-plugin.local.ini",
}

var accountingBasePaths = []string{
	"configs/accounting-plugin.ini",
	"../../configs/accounting-plugin.ini",
}

// Config is the validated runtime configuration.
//
// Separation rule: every field comes from the config file (or a hardcoded
// default) — never from the environment. There are no secrets in v1;
// future bank-feed / tax-table keys stay env-only via a systemd drop-in
// (secret manager), never the ini.
type Config struct {
	Endpoint            string
	BaseCurrency        string
	FiscalStart         string
	ApprovalThreshold   float64
	AutoMatchConfidence float64
}

// loadAccountingConfig reads the config file, applying dev defaults. A
// missing file is not an error: the plugin still starts far enough to
// report needs-configuration for the base currency.
func loadAccountingConfig() Config {
	files := plugin.ResolveIniFiles(accountingConfigProd, accountingOverlays(), nil, accountingBases())
	return loadAccountingConfigFrom(plugin.ReadConfigMerged(files.Read...))
}

// loadAccountingConfigFrom is the pure core of loadAccountingConfig:
// values holds the ini pairs. Out-of-range numerics are kept (not
// clamped) so converge can report them on the registration row instead
// of silently running with a default the operator did not ask for.
// Exported only for tests.
func loadAccountingConfigFrom(values map[string]string) Config {
	get := func(key string) string {
		return strings.TrimSpace(values[key])
	}
	endpoint := get("OMNI_ENDPOINT")
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	fiscal := get("ACCOUNTING_FISCAL_START")
	if fiscal == "" {
		fiscal = defaultFiscalStart
	}
	approval := defaultApprovalThreshold
	if raw := get("ACCOUNTING_APPROVAL_THRESHOLD"); raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil {
			approval = f
		}
	}
	confidence := defaultAutoMatchConfidence
	if raw := get("ACCOUNTING_AUTO_MATCH_CONFIDENCE"); raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil {
			confidence = f
		}
	}
	return Config{
		Endpoint:            endpoint,
		BaseCurrency:        get("ACCOUNTING_BASE_CURRENCY"),
		FiscalStart:         fiscal,
		ApprovalThreshold:   approval,
		AutoMatchConfidence: confidence,
	}
}

func main() {
	repoAnchor = plugin.RepoDirFromArgs(os.Args[1:])
	// Non-secret config first: ini file or hardcoded dev defaults. The
	// environment is ignored for these keys — setting ACCOUNTING_* in
	// the environment changes nothing. (Future BANK_FEED secrets will be
	// the exception: env-only via drop-in, never the ini.)
	cfg := loadAccountingConfig()

	creds, err := plugin.Connect("accounting-plugin", plugin.ConnectConfigFrom(cfg.Endpoint, plugin.ReadSecrets(plugin.SecretsPaths("accounting-plugin", "")...), os.Args[1:]))
	if err != nil {
		log.Fatalf("accounting plugin: credentials: %v", err)
	}

	p, err := plugin.New(creds)
	if err != nil {
		log.Fatalf("accounting plugin: %v", err)
	}
	p.Name = "accounting"
	// Declared manifest (permissions.txt beside the binary or module root):
	// what this plugin needs beyond its own fragment tables. Announced at
	// registration and recorded on the Plugins row; an operator approves
	// it through an AccessRequests ticket.
	if grants, err := plugin.PermissionsFromDir(""); err != nil {
		log.Printf("accounting plugin: permissions: %v", err)
	} else {
		p.Permissions = grants
	}
	// Role templates (roles.txt beside the binary or module root): the
	// tenant roles instantiated per group when the operator enables the
	// module for it. Announced at registration and recorded as
	// declared_roles; never instantiated at root.
	if roles, err := plugin.RolesFromDir(""); err != nil {
		log.Printf("accounting plugin: roles: %v", err)
	} else {
		p.SetRoles(roles)
	}
	// Stateful: this plugin owns the ledger, so it must be the sole
	// registrant for its handlers. A second registrant is either this same
	// identity taking over on restart (fine) or a different identity being
	// rejected and audit-logged (the takeover rule).
	p.HandlerMode = plugin.ModeExclusive
	p.Schema = vocabulary
	declareConfig(p, cfg)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// A half-open ledger is worse than a closed one: without a base
	// currency, report rather than run. Missing config never fixes
	// itself, so it belongs on the registration row where an operator can
	// see it, not in a silent systemd crash-loop.
	if strings.TrimSpace(cfg.BaseCurrency) == "" {
		log.Print("accounting plugin: ACCOUNTING_BASE_CURRENCY is required — registering as unconfigured")
		if err := p.RunUnconfigured(ctx, "ACCOUNTING_BASE_CURRENCY is required (ISO 4217 code)"); err != nil && err != context.Canceled {
			log.Fatalf("accounting plugin: %v", err)
		}
		return
	}

	store := newGraphQLStore(p.Client)
	srv := &server{store: store, defaultConfidence: cfg.AutoMatchConfidence}

	p.Handle("ledger.post", srv.post)
	p.Handle("ledger.trialBalance", srv.trialBalance)
	p.Handle("ar.invoices.create", srv.createInvoice)
	p.Handle("ar.invoices.get", srv.getInvoice)
	p.Handle("reconcile.run", srv.reconcile)
	p.Handle("ap.bills.create", srv.createBill)
	p.Handle("ap.bills.approve", srv.approveBill)
	p.Handle("fx.revalue", srv.revalue)
	p.Handle("expenses.submit", srv.submitExpense)
	p.Handle("expenses.approve", srv.approveExpense)
	p.Handle("expenses.reject", srv.rejectExpense)

	if err := converge(ctx, cfg); err != nil {
		log.Printf("accounting plugin: %v — registering as unconfigured", err)
		if rerr := p.RunUnconfigured(ctx, "%v", err); rerr != nil && rerr != context.Canceled {
			log.Fatalf("accounting plugin: %v", err)
		}
		return
	}

	log.Printf("accounting plugin: connecting to %s", creds.Endpoint)
	if err := p.Run(ctx); err != nil && err != context.Canceled {
		log.Fatalf("accounting plugin: %v", err)
	}
}

// converge is the coherence gate: the declared configuration must be
// well-formed, not just present. Malformed values never fix themselves
// either, so like missing ones they belong on the registration row, not
// in a crash loop. It also seeds the idempotent rows a money system
// needs — matched by natural keys and safe to re-run; the server never
// executes plugin seeds. Never seed demo invoices, customers, or
// balances; sample data in a money system is a liability posing as
// convenience.
func converge(ctx context.Context, cfg Config) error {
	_ = ctx
	cur := strings.TrimSpace(cfg.BaseCurrency)
	if len(cur) != 3 {
		return fmt.Errorf("ACCOUNTING_BASE_CURRENCY %q is not an ISO 4217 code", cfg.BaseCurrency)
	}
	for _, c := range cur {
		if c < 'A' || c > 'Z' {
			return fmt.Errorf("ACCOUNTING_BASE_CURRENCY %q is not an ISO 4217 code", cfg.BaseCurrency)
		}
	}
	start := strings.TrimSpace(cfg.FiscalStart)
	if len(start) != 5 || start[2] != '-' {
		return fmt.Errorf("ACCOUNTING_FISCAL_START %q is not MM-DD", cfg.FiscalStart)
	}
	month, err1 := strconv.Atoi(start[:2])
	day, err2 := strconv.Atoi(start[3:])
	if err1 != nil || err2 != nil || month < 1 || month > 12 || day < 1 || day > 31 {
		return fmt.Errorf("ACCOUNTING_FISCAL_START %q is not a calendar date", cfg.FiscalStart)
	}
	if cfg.ApprovalThreshold < 0 {
		return fmt.Errorf("ACCOUNTING_APPROVAL_THRESHOLD %v must not be negative", cfg.ApprovalThreshold)
	}
	if cfg.AutoMatchConfidence <= 0 || cfg.AutoMatchConfidence > 1 {
		return fmt.Errorf("ACCOUNTING_AUTO_MATCH_CONFIDENCE %v is not in (0,1]", cfg.AutoMatchConfidence)
	}
	return nil
}

// declareConfig announces the values this plugin owns so the plugins
// page renders them as a form. The schema derives from the shipped ini
// file (plugin.ParseIniSchema) — names, hints, types, and defaults live
// in configs/accounting-plugin.ini, so the form can never drift from the
// RPM. The plugin stays the authority: the schema and the redacted
// current values ride every registration frame, and the server only
// caches them. Values come from the loaded Config — never from os.Getenv
// — so the card shows what the plugin runs with. Accepted sets persist
// to the ini file (prod) or the dev overlay and need a restart, so the
// UI offers Kill after saving.
func declareConfig(p *plugin.Plugin, cfg Config) {
	files := plugin.ResolveIniFiles(accountingConfigProd, accountingOverlays(), nil, accountingBases())
	fields, err := configSchema()
	if err != nil {
		log.Fatalf("accounting plugin: config schema: %v", err)
	}
	p.DeclareConfig(
		fields,
		declareValues(cfg),
		files.Write,
		nil,
	)
}

// configSchema derives the schema from the shipped ini file. Split from
// declareConfig so tests pin the schema and the values map against each
// other: a Config field without an ini entry (or vice versa) fails
// TestDeclareValues_MatchIniSchema instead of silently ignoring saves.
func configSchema() ([]plugin.ConfigField, error) {
	files := plugin.ResolveIniFiles(accountingConfigProd, accountingOverlays(), nil, accountingBases())
	return plugin.ParseIniSchema(files.Schema, plugin.WithRestartDefault(true))
}

// declareValues maps the running Config onto the schema's value wire form.
// Every key must name a schema field (sets validate against it); every
// schema field needs an entry here or the form shows the schema default
// instead of what the plugin runs with.
func declareValues(cfg Config) map[string]any {
	return map[string]any{
		"OMNI_ENDPOINT":                    cfg.Endpoint,
		"ACCOUNTING_BASE_CURRENCY":         cfg.BaseCurrency,
		"ACCOUNTING_FISCAL_START":          cfg.FiscalStart,
		"ACCOUNTING_APPROVAL_THRESHOLD":    cfg.ApprovalThreshold,
		"ACCOUNTING_AUTO_MATCH_CONFIDENCE": cfg.AutoMatchConfidence,
	}
}
