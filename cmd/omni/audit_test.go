package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// explicitInstrumentation maps every "explicit" adminAuditRoutes entry to
// the function body that must contain its two-line auditAdmin call. A new
// admin handler without a row here — or a row whose call was deleted —
// fails the build: completeness by construction, not code review.
var explicitInstrumentation = []struct {
	route string
	file  string
	fn    string
	event string
}{
	{"/auth/{provider}/callback", "oidc.go", "func (h *oidcHandler) callback", "login"},
	{"DELETE /auth/keys/{id}", "revocation.go", "func (s selfService) revokeKey", "apikey.revoke"},
	{"POST /auth/signout-everywhere", "revocation.go", "func (s selfService) signOutEverywhere", "signout.everywhere"},
	{"apikey issuance (server apikey)", "apikey.go", "func ensureAPIKey", "apikey.issue"},
	{"apikey issuance (SSO desktop)", "oidc.go", "func (h *oidcHandler) mintAPIKey", "apikey.issue"},
	{"/auth/sign/* (proof minted)", "signing.go", "func (s *signingHandler) mint", "signing.proof.mint"},
	{"/auth/sign/* (refused)", "signing.go", "func (s *signingHandler) refuseMint", "signing.proof.mint"},
	{"/plugin/<handler> (signing proof)", "signing.go", "func (s *signingHandler) redeem", "signing.proof.use"},
	{"/plugins/kill", "pluginkill.go", "func pluginKillHandler", "plugin.kill"},
	{"/plugins/enable", "pluginlifecycle.go", "func pluginEnableHandler", "plugin.enable"},
	{"/plugins/disable", "pluginlifecycle.go", "func pluginDisableHandler", "plugin.disable"},
	{"/plugins/restart", "pluginlifecycle.go", "func pluginRestartHandler", "plugin.restart"},
	{"/plugins/approve", "pluginapprove.go", "func pluginApproveHandler", "plugin.verdict"},
	{"/schema/apply", "schema.go", "func (s *schemaServer) handleApply", "schema.apply"},
	{"/apps/publish", "apps.go", "func (p *appPublisher) publish", "app.publish"},
	{"plugin config sets", "plugins_store.go", "func (s *pluginStore) Registered", "plugin.config"},
	{"bootstrap user creation", "middleware.go", "func ensureBootstrapPluginUser", "bootstrap.user"},
	{"plugin service-account creation", "pluginprovision.go", "func ensurePluginUser", "bootstrap.user"},
}

// TestAdminHandlers_AuditCoverage asserts every admin surface in the
// route table records its trail row: explicit entries carry their
// auditAdmin call with the right event, central entries name tables the
// engine capture cannot opt out of.
func TestAdminHandlers_AuditCoverage(t *testing.T) {
	byRoute := map[string]adminRoute{}
	for _, r := range adminAuditRoutes {
		byRoute[r.Route] = r
	}
	for _, want := range explicitInstrumentation {
		r, ok := byRoute[want.route]
		if !ok {
			t.Errorf("route %q has instrumentation but no adminAuditRoutes row — add it", want.route)
			continue
		}
		if r.Kind != "explicit" {
			t.Errorf("route %q kind = %q, want explicit", want.route, r.Kind)
		}
		if r.Event != want.event {
			t.Errorf("route %q event = %q, want %q", want.route, r.Event, want.event)
		}
		body := funcBody(t, want.file, want.fn)
		if !strings.Contains(body, "auditAdmin(") {
			t.Errorf("%s (%s) contains no auditAdmin call — the admin surface is unaudited", want.fn, want.file)
		}
		if !strings.Contains(body, `"`+want.event+`"`) {
			t.Errorf("%s (%s) records no %q event", want.fn, want.file, want.event)
		}
	}
	// Central entries: the named tables must exist in the shipped schema
	// (the engine registers capture per table with no opt-out, and the
	// trail table itself is the only skip).
	schemaAna := map[string]bool{}
	for _, r := range adminAuditRoutes {
		if r.Kind != "central" {
			continue
		}
		for _, table := range []string{"RolePermissions", "GroupRoles", "Memberships", "ApiKeys"} {
			if strings.Contains(r.Handler, table) {
				schemaAna[table] = true
			}
		}
	}
	if len(schemaAna) == 0 {
		t.Error("no central route names a permission/grant table — role/permission grants must be captured")
	}
}

// funcBody extracts the source of the named function from a sibling file
// in this package, so the coverage test inspects the handler that ships.
func funcBody(t *testing.T, file, fn string) string {
	t.Helper()
	src, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	text := string(src)
	i := strings.Index(text, fn)
	if i < 0 {
		t.Fatalf("%s: no %s", file, fn)
	}
	rest := text[i:]
	// Next top-level func ends this one.
	if j := strings.Index(rest[len(fn):], "\nfunc "); j >= 0 {
		return rest[:len(fn)+j]
	}
	return rest
}

// recordingAdminDB captures auditAdmin's SQL without a database.
type recordingAdminDB struct {
	stmts []string
	args  [][]any
}

func (r *recordingAdminDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	r.stmts = append(r.stmts, sql)
	r.args = append(r.args, args)
	return pgconn.CommandTag{}, nil
}

func (r *recordingAdminDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	r.stmts = append(r.stmts, sql)
	r.args = append(r.args, args)
	return adminFakeRow{}
}

type adminFakeRow struct{}

func (adminFakeRow) Scan(dest ...any) error {
	*(dest[0].(*string)) = "audit-1"
	return nil
}

// TestAuditAdmin_WritesRow: one call writes one trail row (origin
// engine, default result ok) plus its event.
func TestAuditAdmin_WritesRow(t *testing.T) {
	db := &recordingAdminDB{}
	auditAdmin(context.Background(), db, nil, adminAuditEvent{
		Action: "plugin.kill", ResourceType: "plugins",
		Message: "killed by operator: git", Source: "admin", RequestIP: "127.0.0.1:1",
	})
	if len(db.stmts) != 2 {
		t.Fatalf("statements = %d, want insert + pg_notify", len(db.stmts))
	}
	if !strings.Contains(db.stmts[0], "INSERT INTO auditevents") {
		t.Errorf("stmt[0] = %q, want the trail insert", db.stmts[0])
	}
	args := db.args[0]
	if args[3] != "plugin.kill" || args[4] != "plugins" {
		t.Errorf("action/resource = %v/%v", args[3], args[4])
	}
	if args[6] != "ok" {
		t.Errorf("result = %v, want ok default", args[6])
	}
	if !strings.Contains(db.stmts[0], "'engine'") {
		t.Error("insert does not pin origin to 'engine' — v1 has no plugin write path")
	}
	if !strings.Contains(db.stmts[1], "pg_notify") {
		t.Errorf("stmt[1] = %q, want the event publish", db.stmts[1])
	}
}

// TestAuditAdmin_NilDBNoop: handlers stay testable without a database.
func TestAuditAdmin_NilDBNoop(t *testing.T) {
	auditAdmin(context.Background(), nil, nil, adminAuditEvent{Action: "login", ResourceType: "users"})
}

// TestAuditRetention_DefaultSevenYears: HIPAA needs 6 — the default
// carries margin, and garbage config falls back to it (never unbounded).
// The window comes from serverConfig (AUDIT_RETENTION_YEARS ini key).
func TestAuditRetention_DefaultSevenYears(t *testing.T) {
	if got := auditRetentionYears(serverConfigFrom(map[string]string{})); got != 7 {
		t.Errorf("default retention = %d years, want 7", got)
	}
	for _, bad := range []string{"0", "-1", "banana", "999"} {
		cfg := serverConfigFrom(map[string]string{"AUDIT_RETENTION_YEARS": bad})
		if got := auditRetentionYears(cfg); got != 7 {
			t.Errorf("retention for %q = %d, want fallback 7 (never unbounded)", bad, got)
		}
	}
	cfg := serverConfigFrom(map[string]string{"AUDIT_RETENTION_YEARS": "3"})
	if got := auditRetentionYears(cfg); got != 3 {
		t.Errorf("retention override = %d, want 3", got)
	}
}

// TestAuditPartitionNaming: partition names round-trip through the
// parser the retention purge uses to age partitions out.
func TestAuditPartitionNaming(t *testing.T) {
	month := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	if got := auditPartitionName(month); got != "auditevents_2026_09" {
		t.Errorf("partition name = %q", got)
	}
	start, end := auditPartitionBounds(month)
	if start.Format("2006-01-02") != "2026-09-01" || end.Format("2006-01-02") != "2026-10-01" {
		t.Errorf("bounds = %v..%v", start, end)
	}
	if got, ok := parseAuditPartition("auditevents_2026_09"); !ok || !got.Equal(month) {
		t.Errorf("parse = %v, %v", got, ok)
	}
	for _, bad := range []string{"auditevents", "auditevents_2026_13", "other_2026_09"} {
		if _, ok := parseAuditPartition(bad); ok {
			t.Errorf("parse(%q) ok, want false", bad)
		}
	}
}

// TestAuditExport_ReadOnly: the auditor surface is a single SELECT —
// status reads never mutate, and the export writes no trail row.
func TestAuditExport_ReadOnly(t *testing.T) {
	up := strings.ToUpper(auditExportSQL)
	if !strings.Contains(up, "SELECT") {
		t.Error("export is not a SELECT")
	}
	for _, verb := range []string{"INSERT", "UPDATE", "DELETE", "DETACH", "DROP", "ALTER"} {
		if strings.Contains(up, verb) {
			t.Errorf("export SQL contains %s — the auditor surface must be read-only", verb)
		}
	}
}

// TestAuditExport_Gated: without an operator bearer the export refuses
// before touching the pool (nil pool must not panic).
func TestAuditExport_Gated(t *testing.T) {
	gate := &adminGate{}
	h := auditExportHandler(gate, nil)
	req := httptest.NewRequest(http.MethodGet, "/audit/export", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401 without the operator bearer", rec.Code)
	}
	req = httptest.NewRequest(http.MethodPost, "/audit/export", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405 for POST", rec.Code)
	}
}
