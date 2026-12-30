package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
)

// The AuditEvents table (schema/core-audit.dsl) is the server-owned,
// append-only compliance trail: one row per mutation, denial, and
// admin/auth event. The GUI binds it like any other DSL table, but the
// SERVER is its only writer — bootstrap grants system_admin read +
// subscribe only, and every write below goes through SQL underneath
// GraphQL plus the same <resource>.<action> event publishing as
// plugins_store.go, so subscriptions fire.
//
// PLUGIN BOUNDARY (v2 reservation, design only): when product plugins
// need domain-narrative rows, the server will force actor to the
// caller's own verified identity (the reverse-RPC identity-envelope
// pattern), set origin to plugin-annotated, and never let plugins
// modify, delete, or write as anyone else. This build ships the origin
// column and nothing more. If any session proposes plugin-side audit
// writes, point here and refuse.

// auditDBTimeout bounds each trail write; an audit row must never hang
// an auth/admin handler on a slow database. Mirrors
// registrationDBTimeout.
const auditDBTimeout = 5 * time.Second

// adminAuditDB is the slice of pgxpool.Pool the admin/auth recorder
// needs. Exec doubles as the eventbus.Exec Notify publishes through.
type adminAuditDB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// adminQueryDB is adminAuditDB for what also lists rows.
type adminQueryDB interface {
	adminAuditDB
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// adminAuditEvent is one auth/admin-plane trail row. Action is the
// operation ("login", "apikey.issue", "plugin.kill", "schema.apply",
// "plugin.config", "bootstrap.user"); ResourceType is the affected
// resource ("users", "apikeys", "plugins", "schema", ...);
// Result is "ok" or "denied" with the reason in Message.
type adminAuditEvent struct {
	Action       string
	ResourceType string
	ResourceID   string
	Result       string // "" defaults to "ok"
	Message      string
	Source       string // "auth" | "admin" | ...
	RequestIP    string
	ActorID      string // "" resolves from ctx
	ActorKind    string
	ActorName    string
	// Before and After are the columns an update changed, for a change to a row
	// made here and not through GraphQL; nil otherwise. They are written as they
	// are: never put a secret in them.
	Before, After map[string]any
}

// auditAdminInsertSQL writes one auditevents row and returns its id.
// origin is always 'engine' — the v2 plugin-annotated path does not
// exist, and plugins can never write the trail.
const auditAdminInsertSQL = `INSERT INTO auditevents
    (actor_id, actor_kind, actor_name, action, resource_type, resource_id,
     group_id, before, after, result, message, source, request_ip, origin)
    VALUES ($1, $2, $3, $4, $5, $6, NULL, $11::jsonb, $12::jsonb, $7, $8, $9, $10, 'engine')
    RETURNING id::text`

// auditAdmin records one auth/admin-plane trail row plus its
// <resource>.inserted event. Two lines at each call site. Failures
// log-and-continue (availability over fail-closed); a nil db is a no-op
// so handlers stay testable without a database.
func auditAdmin(ctx context.Context, db adminAuditDB, log *slog.Logger, e adminAuditEvent) {
	if db == nil {
		return
	}
	// Production call sites pass *pgxpool.Pool, which may be a typed
	// nil (token-only gates, handler tests) — a non-nil interface
	// holding a nil pool. Guard before any method call panics.
	if p, ok := db.(*pgxpool.Pool); ok && p == nil {
		return
	}
	if log == nil {
		log = slog.Default()
	}
	result := e.Result
	if result == "" {
		result = "ok"
	}
	actorID, actorKind, actorName := e.ActorID, e.ActorKind, e.ActorName
	if actorID == "" && actorKind == "" {
		if u, ok := auth.UserFromContext(ctx); ok {
			actorID, actorKind = u.ID, u.Kind
			if actorKind == "" {
				actorKind = "human"
			}
		}
	}
	tctx, cancel := context.WithTimeout(context.Background(), auditDBTimeout)
	defer cancel()
	var id string
	err := db.QueryRow(tctx, auditAdminInsertSQL,
		nullAuditText(actorID), nullAuditText(actorKind), nullAuditText(actorName),
		e.Action, e.ResourceType, nullAuditText(e.ResourceID),
		result, nullAuditText(e.Message), nullAuditText(e.Source), nullAuditText(e.RequestIP),
		auditColumns(e.Before), auditColumns(e.After),
	).Scan(&id)
	if err != nil {
		log.Error("audit trail: admin event write failed (continuing)",
			"action", e.Action, "resource", e.ResourceType, "err", err)
		return
	}
	if perr := eventbus.Notify(tctx, db, eventbus.Event{
		EventType:    e.ResourceType + ".inserted",
		ResourceType: e.ResourceType,
		ResourceID:   id,
		ActorUserID:  actorID,
	}); perr != nil {
		log.Error("audit trail: admin event publish failed (continuing)",
			"action", e.Action, "resource", e.ResourceType, "err", perr)
	}
}

// auditColumns is a row image as JSON text, or nil for none.
func auditColumns(row map[string]any) any {
	if row == nil {
		return nil
	}
	raw, err := json.Marshal(row)
	if err != nil {
		return nil
	}
	return string(raw)
}

func nullAuditText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// adminRoute documents one instrumented admin surface: where the
// operation lives, how its trail row is produced, and which audit
// action it records. The coverage test below iterates this table, so a
// new admin handler without a row fails the build — instrumentation
// stays complete by construction, not by code review.
type adminRoute struct {
	Route   string // HTTP route, CLI subcommand, or operation
	Handler string // function/method owning the recorder call
	Kind    string // "explicit" = two-line auditAdmin call; "central" = engine hook capture (no opt-out)
	Event   string // audit action recorded
}

// adminAuditRoutes is the explicit instrumentation list: every surface
// in it records its trail row, either inline (explicit) or through the
// central mutation capture that cannot be opted out of (central).
var adminAuditRoutes = []adminRoute{
	{Route: "/auth/{provider}/callback", Handler: "oidcHandler.callback", Kind: "explicit", Event: "login"},
	{Route: "/auth/{provider}/callback (empty name filled)", Handler: "oidcHandler.fillEmptyName", Kind: "explicit", Event: "update"},
	{Route: "apikey issuance (server apikey)", Handler: "ensureAPIKey", Kind: "explicit", Event: "apikey.issue"},
	{Route: "apikey issuance (SSO desktop)", Handler: "oidcHandler.mintAPIKey", Kind: "explicit", Event: "apikey.issue"},
	{Route: "apikey revocation", Handler: "deleteApiKeys mutation", Kind: "central", Event: "delete"},
	{Route: "POST /auth/keys", Handler: "selfService.issueOwn", Kind: "explicit", Event: "apikey.issue"},
	{Route: "DELETE /auth/keys/{id}", Handler: "selfService.revokeOwn", Kind: "explicit", Event: "apikey.revoke"},
	{Route: "POST /auth/signout-everywhere", Handler: "selfService.signOutEverywhere", Kind: "explicit", Event: "signout.everywhere"},
	{Route: "/auth/sign/* (proof minted)", Handler: "signingHandler.mint", Kind: "explicit", Event: "signing.proof.mint"},
	{Route: "/auth/sign/* (refused)", Handler: "signingHandler.refuseMint", Kind: "explicit", Event: "signing.proof.mint"},
	{Route: "/plugin/<handler> (signing proof)", Handler: "signingHandler.redeem", Kind: "explicit", Event: "signing.proof.use"},
	{Route: "/plugins/kill", Handler: "pluginKillHandler", Kind: "explicit", Event: "plugin.kill"},
	{Route: "/plugins/enable", Handler: "pluginEnableHandler", Kind: "explicit", Event: "plugin.enable"},
	{Route: "/plugins/enable (module)", Handler: "pluginEnableOrModuleHandler", Kind: "explicit", Event: "plugin.module.enable"},
	{Route: "/plugins/disable", Handler: "pluginDisableHandler", Kind: "explicit", Event: "plugin.disable"},
	{Route: "/plugins/restart", Handler: "pluginRestartHandler", Kind: "explicit", Event: "plugin.restart"},
	{Route: "/plugins/approve", Handler: "pluginApproveHandler", Kind: "explicit", Event: "plugin.verdict"},
	{Route: "/accessrequests/approve", Handler: "accessRequestsApproveHandler", Kind: "explicit", Event: "accessrequests.approve"},
	{Route: "/accessrequests/deny", Handler: "accessRequestsDenyHandler", Kind: "explicit", Event: "accessrequests.deny"},
	{Route: "/plugins/permissions/decide", Handler: "pluginPermissionsDecideHandler", Kind: "explicit", Event: "plugin.permissions.decide"},
	{Route: "/apps/publish", Handler: "appPublishHandler", Kind: "explicit", Event: "app.publish"},
	{Route: "/schema/apply", Handler: "schemaServer.handleApply", Kind: "explicit", Event: "schema.apply"},
	{Route: "plugin config sets", Handler: "pluginStore.Registered", Kind: "explicit", Event: "plugin.config"},
	{Route: "bootstrap user creation", Handler: "ensureBootstrapPluginUser", Kind: "explicit", Event: "bootstrap.user"},
	{Route: "plugin service-account creation", Handler: "ensurePluginUser", Kind: "explicit", Event: "bootstrap.user"},
	{Route: "role/permission grants", Handler: "RolePermissions/GroupRoles/Memberships mutations", Kind: "central", Event: "create/update"},
}

// --- Monthly partitions + retention ------------------------------------

// auditRetentionYears resolves the retention window from serverConfig
// (AUDIT_RETENTION_YEARS ini key, 7-year default covering HIPAA's 6 with
// margin). Unbounded retention is refused — a zero struct (no config)
// falls back to the default rather than "keep forever".
func auditRetentionYears(cfg serverConfig) int {
	if cfg.AuditRetentionYears > 0 && cfg.AuditRetentionYears <= 30 {
		return cfg.AuditRetentionYears
	}
	return 7
}

// auditPartitionName renders the partition for the month containing t.
func auditPartitionName(t time.Time) string {
	return fmt.Sprintf("auditevents_%04d_%02d", t.Year(), int(t.Month()))
}

// auditPartitionBounds returns the [start, end) month bounds for t.
func auditPartitionBounds(t time.Time) (time.Time, time.Time) {
	start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 1, 0)
}

// ensureAuditPartitions brings the physical trail table in line with the
// partitioning design: RANGE-partitioned by month on occurred_at, with
// the current and next two months' partitions present, and partitions
// older than the retention window DETACHED (never DELETE-swept).
//
// Idempotent and warn-and-continue: a deployment with
// SCHEMA_AUTO_MIGRATE=off that hasn't applied the new schema yet simply
// has no table, and a pre-existing non-empty unpartitioned trail is left
// for the operator (Postgres cannot ALTER a populated table into a
// partitioned one in place) with a loud log. Fresh deploys — empty table
// just created by self-migrate — are converted in place.
//
// SCHEDULING OWNER: partition creation runs on every boot (current +
// next two months pre-created, so short restarts never gap). The
// archival half — dump detached months to B2, verify, drop, prune — is
// owned by the omni-backup agent (cmd/omni-backup/audit.go), which
// already runs on a ticker with B2 credentials and a state file; until
// a longer-lived server gets a periodic partition trigger of its own,
// the ops runbook covers month creation past the pre-created window.
// Purge detaches, never drops: detached partitions are dropped only by
// the archiver after a verified upload (see the DETACH notice below).
func ensureAuditPartitions(ctx context.Context, ddl *pgxpool.Pool, log *slog.Logger, cfg serverConfig) error {
	if log == nil {
		log = slog.Default()
	}
	if ddl == nil {
		return nil
	}
	var regclass string
	if err := ddl.QueryRow(ctx, `SELECT to_regclass('public.auditevents')::text`).Scan(&regclass); err != nil || regclass == "" {
		log.Warn("audit partitions: auditevents not present yet — partitioning deferred until the schema lands")
		return nil
	}
	var isPartitioned bool
	if err := ddl.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM pg_partitioned_table WHERE partrelid = 'public.auditevents'::regclass)`).Scan(&isPartitioned); err != nil {
		log.Warn("audit partitions: partition check failed (continuing)", "err", err)
		return nil
	}
	if !isPartitioned {
		var count int64
		if err := ddl.QueryRow(ctx, `SELECT count(*) FROM auditevents`).Scan(&count); err != nil {
			log.Warn("audit partitions: count failed (continuing)", "err", err)
			return nil
		}
		if count > 0 {
			log.Warn("audit partitions: existing unpartitioned trail has rows — leaving in place for the operator to migrate (Postgres cannot partition a populated table in place)")
			return nil
		}
		// Empty table just created by self-migrate: recreate as
		// partitioned. The DSL shape is preserved column-for-column;
		// the check constraints ride along.
		tx, err := ddl.Begin(ctx)
		if err != nil {
			log.Warn("audit partitions: begin failed (continuing)", "err", err)
			return nil
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `ALTER TABLE auditevents RENAME TO auditevents_unpartitioned`); err != nil {
			log.Warn("audit partitions: rename failed (continuing)", "err", err)
			return nil
		}
		// The renamed table is empty by construction (conversion only
		// runs on count == 0), so drop it BEFORE recreating the
		// parent: its constraints still own the canonical names
		// (auditevents_result_check, ...), and creating the parent
		// first makes Postgres disambiguate the new checks with a
		// check1 suffix. Those suffixed names then mismatch the DSL
		// forever — every plan carries phantom DropChecks, and on
		// the partitions those drops fail with 42P16 (inherited
		// constraints drop only via the parent).
		if _, err := tx.Exec(ctx, `DROP TABLE auditevents_unpartitioned`); err != nil {
			log.Warn("audit partitions: drop unpartitioned failed (continuing)", "err", err)
			return nil
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE auditevents (
			id uuid NOT NULL DEFAULT gen_random_uuid(),
			occurred_at timestamptz NOT NULL DEFAULT now(),
			actor_id text,
			actor_kind text,
			actor_name text,
			action text NOT NULL,
			resource_type text NOT NULL,
			resource_id text,
			group_id uuid,
			before jsonb,
			after jsonb,
			result text NOT NULL DEFAULT 'ok' CONSTRAINT auditevents_result_check CHECK (result in ('ok', 'denied')),
			message text,
			source text,
			request_ip text,
			origin text NOT NULL DEFAULT 'engine' CONSTRAINT auditevents_origin_check CHECK (origin in ('engine', 'plugin-annotated')),
			via_id text,
			PRIMARY KEY (id, occurred_at)
		) PARTITION BY RANGE (occurred_at)`); err != nil {
			log.Warn("audit partitions: create partitioned failed (continuing)", "err", err)
			return nil
		}
		// Recreate the forensic btree indexes on the partitioned
		// parent (no GIN on before/after — same rule as the
		// migration emitters). Index attach cascades to partitions.
		for _, idx := range []string{
			`CREATE INDEX IF NOT EXISTS auditevents_occurred_at_idx ON auditevents (occurred_at)`,
			`CREATE INDEX IF NOT EXISTS auditevents_resource_type_idx ON auditevents (resource_type)`,
			`CREATE INDEX IF NOT EXISTS auditevents_resource_id_idx ON auditevents (resource_id)`,
			`CREATE INDEX IF NOT EXISTS auditevents_actor_id_idx ON auditevents (actor_id)`,
			`CREATE INDEX IF NOT EXISTS auditevents_action_idx ON auditevents (action)`,
			`CREATE INDEX IF NOT EXISTS auditevents_result_idx ON auditevents (result)`,
			`CREATE INDEX IF NOT EXISTS auditevents_origin_idx ON auditevents (origin)`,
			`CREATE INDEX IF NOT EXISTS auditevents_actor_kind_idx ON auditevents (actor_kind)`,
			`CREATE INDEX IF NOT EXISTS auditevents_actor_name_idx ON auditevents (actor_name)`,
			`CREATE INDEX IF NOT EXISTS auditevents_group_id_idx ON auditevents (group_id)`,
			`CREATE INDEX IF NOT EXISTS auditevents_source_idx ON auditevents (source)`,
			`CREATE INDEX IF NOT EXISTS auditevents_via_id_idx ON auditevents (via_id)`,
		} {
			if _, err := tx.Exec(ctx, idx); err != nil {
				log.Warn("audit partitions: index failed (continuing)", "index", idx, "err", err)
				return nil
			}
		}
		if err := tx.Commit(ctx); err != nil {
			log.Warn("audit partitions: commit failed (continuing)", "err", err)
			return nil
		}
		log.Info("audit partitions: converted empty auditevents to monthly RANGE partitioning")
	}
	now := time.Now().UTC()
	for i := 0; i < 3; i++ {
		month := now.AddDate(0, i, 0)
		name := auditPartitionName(month)
		start, end := auditPartitionBounds(month)
		if _, err := ddl.Exec(ctx, fmt.Sprintf(
			`CREATE TABLE IF NOT EXISTS %s PARTITION OF auditevents FOR VALUES FROM ('%s') TO ('%s')`,
			name, start.Format("2006-01-02"), end.Format("2006-01-02"))); err != nil {
			log.Warn("audit partitions: create partition failed (continuing)", "partition", name, "err", err)
			return nil
		}
	}
	// Retention purge: DETACH partitions fully older than the window.
	// Never DELETE-sweep a compliance table.
	//
	// DETACH is only phase one of a two-phase lifecycle it shares with
	// the backup strategy (cmd/omni-backup/audit.go): a detached table
	// named auditevents_YYYY_MM with no pg_inherits parent IS the
	// pending-archival queue. The backup agent — which owns the B2
	// credentials, the ticker, and the prune logic — dumps each one to
	// CSV, uploads it under <prefix>/audit/, verifies the upload, and
	// only then DROPs the local table. Past the archive window the
	// agent prunes the B2 copy too. Leaving detached tables on disk
	// here (rather than dropping) is what makes the handoff lossless:
	// boot never destroys what the archiver hasn't verified.
	cutoff := now.AddDate(-auditRetentionYears(cfg), 0, 0)
	rows, err := ddl.Query(ctx,
		`SELECT inhrelid::regclass::text FROM pg_inherits WHERE inhparent = 'public.auditevents'::regclass`)
	if err != nil {
		log.Warn("audit partitions: list partitions failed (continuing)", "err", err)
		return nil
	}
	var partitions []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err == nil {
			partitions = append(partitions, name)
		}
	}
	rows.Close()
	for _, name := range partitions {
		month, ok := parseAuditPartition(name)
		if !ok {
			continue
		}
		_, end := auditPartitionBounds(month)
		if end.Before(cutoff) {
			if _, err := ddl.Exec(ctx, fmt.Sprintf(`ALTER TABLE auditevents DETACH PARTITION %s`, name)); err != nil {
				log.Warn("audit partitions: detach failed (continuing)", "partition", name, "err", err)
				continue
			}
			log.Info("audit partitions: detached partition past retention (pending archival by omni-backup, never auto-dropped)",
				"partition", name, "retention_years", auditRetentionYears(cfg))
		}
	}
	return nil
}

// parseAuditPartition parses a partition name back to its month.
func parseAuditPartition(name string) (time.Time, bool) {
	rest, ok := strings.CutPrefix(name, "auditevents_")
	if !ok {
		return time.Time{}, false
	}
	parts := strings.Split(rest, "_")
	if len(parts) != 2 {
		return time.Time{}, false
	}
	y, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || m < 1 || m > 12 {
		return time.Time{}, false
	}
	return time.Date(y, time.Month(m), 1, 0, 0, 0, 0, time.UTC), true
}

// --- Read-only CSV export for auditors -----------------------------------

// auditExportSQL is the export's only statement: a single SELECT.
// Status reads never mutate — pinned by TestAuditExport_ReadOnly.
const auditExportSQL = `
			SELECT occurred_at::text, actor_id, actor_kind, actor_name,
			       action, resource_type, resource_id, group_id::text,
			       result, message, source, request_ip, origin
			  FROM auditevents
			 WHERE ($1 = '' OR occurred_at >= $1::timestamptz)
			   AND ($2 = '' OR occurred_at <  $2::timestamptz)
			 ORDER BY occurred_at ASC
			 LIMIT 100000`

// auditExportHandler serves GET /audit/export as a plain CSV dump of the
// trail ordered by occurred_at: the v1 auditor surface (the GraphQL
// binding serves live views; this serves the "hand the auditor a file"
// flow). Operator-gated like /schema/* and /plugins/kill. Read-only by
// construction: the handler issues a single SELECT — status reads never
// mutate, and reading the trail (not @audited) writes no trail row.
func auditExportHandler(gate *adminGate, pool *pgxpool.Pool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		if !gate.allowed(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		q := r.URL.Query()
		rows, err := pool.Query(r.Context(), auditExportSQL,
			q.Get("from"), q.Get("to"))
		if err != nil {
			http.Error(w, "query failed", http.StatusServiceUnavailable)
			return
		}
		defer rows.Close()
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="audit-export.csv"`)
		cw := csv.NewWriter(w)
		_ = cw.Write([]string{"occurred_at", "actor_id", "actor_kind", "actor_name",
			"action", "resource_type", "resource_id", "group_id",
			"result", "message", "source", "request_ip", "origin"})
		for rows.Next() {
			var cols [13]any
			vals := make([]any, len(cols))
			for i := range cols {
				vals[i] = &cols[i]
			}
			if err := rows.Scan(vals...); err != nil {
				continue
			}
			rec := make([]string, len(cols))
			for i, c := range cols {
				if c == nil {
					continue
				}
				rec[i] = fmt.Sprint(c)
			}
			_ = cw.Write(rec)
		}
		cw.Flush()
	})
}
