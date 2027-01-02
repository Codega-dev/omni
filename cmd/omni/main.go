// Command server runs the omni GraphQL server. /query is the
// runtime IR-driven engine — it loads the DSL from OMNI_SCHEMA_DIR
// at startup, builds a graphql.Schema, and serves queries, mutations,
// and subscriptions without any compile-time codegen for the user's
// tables. The framework's auth tables (users, apikeys, permissions)
// are still queried by hand-written SQL where the engine doesn't
// suffice — those queries live in this package.
//
// The /query chain is fronted by observability, authentication, and
// rate-limiting middleware (see middleware.go): a request is timed,
// authenticated against an API key (or JWT), and rate-limited per
// user before it reaches a resolver. /subscriptions runs the
// graphql-transport-ws transport.
//
// Schema changes flow in over HTTP: POST /schema/apply (gated by the
// admin gate — a signed-in system_admin) runs the migration through a
// separate DDL pool
// (the codegen-migrator role) and hot-reloads the live engine in place,
// so the new schema serves with no restart. The DB (schema_versions) is
// the source of truth; on boot the server self-migrates to match. The
// old cmd/codegen-migrate CLI is no longer required.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"strings"
	"time"
	_ "time/tzdata" // plugin.Window.Time, on a host without zones

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/graphql-go/graphql"

	"example.com/omni/generated/bootstrap"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/eventbus"
	"example.com/omni/internal/logtail"
	"example.com/omni/internal/observability"
	"example.com/omni/internal/permissions"
	"example.com/omni/internal/pluginproto"
	"example.com/omni/internal/storage"
	"example.com/omni/internal/ticketmigrate"
)

// effectivePermissionQuery returns a GraphQL field that resolves the caller's
// effective permission level on a given file. Level is the maximum across all
// matching FileAcls rows (direct file grants + ancestor folder grants), with
// owner (from Files.owner_user_id) implicitly above manager.
//
// Returns one of: "owner" | "manager" | "edit" | "comment" | "view" | "none".
func effectivePermissionQuery(pool *pgxpool.Pool) *graphql.Field {
	return &graphql.Field{
		Type:        graphql.String,
		Description: "Effective permission level the authenticated caller holds on the given file.",
		Args: graphql.FieldConfigArgument{
			"fileId": {Type: graphql.NewNonNull(graphql.String)},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			u, ok := auth.UserFromContext(p.Context)
			if !ok || u.ID == "" {
				return "none", nil
			}
			fileID, _ := p.Args["fileId"].(string)
			if fileID == "" {
				return "none", nil
			}
			var level string
			err := pool.QueryRow(p.Context, `
				WITH
				-- The file's direct metadata.
				file_info AS (
					SELECT owner_user_id, folder_id FROM files WHERE id = $1
				),
				-- All folders that are ancestors of (or equal to) the file's folder.
				-- ff.path <@ f.path means "ff is a descendant of f", i.e. f is an ancestor.
				ancestor_folders AS (
					SELECT f.id
					FROM   folders f, file_info fi
					JOIN   folders ff ON ff.id = fi.folder_id
					WHERE  ff.path <@ f.path
				),
				-- Caller's group memberships.
				caller_groups AS (
					SELECT group_id FROM memberships WHERE user_id = $2
				),
				-- ACL rows that apply to this file (direct or via ancestor folder)
				-- and whose principal matches the caller.
				matching AS (
					SELECT fa.level
					FROM   fileacls fa
					WHERE (fa.file_id = $1 OR fa.folder_id IN (SELECT id FROM ancestor_folders))
					  AND (fa.principal = 'user:' || $2
					    OR fa.principal = '*'
					    OR fa.principal IN (SELECT 'group:' || group_id FROM caller_groups))
				)
				SELECT CASE
					WHEN (SELECT owner_user_id = $2 FROM file_info) THEN 'owner'
					WHEN EXISTS (SELECT 1 FROM matching WHERE level = 'manager') THEN 'manager'
					WHEN EXISTS (SELECT 1 FROM matching WHERE level = 'edit')    THEN 'edit'
					WHEN EXISTS (SELECT 1 FROM matching WHERE level = 'comment') THEN 'comment'
					WHEN EXISTS (SELECT 1 FROM matching WHERE level = 'view')    THEN 'view'
					ELSE 'none'
				END`,
				fileID, u.ID).Scan(&level)
			if err != nil {
				return "none", nil
			}
			return level, nil
		},
	}
}

// enrichQuota resolves the billing quotas for userID: the user's own plan
// limits + usage, and the billing group's plan limits + usage. It returns
// one Quota per axis; an action is allowed only while NEITHER axis is over
// (deny if userOver OR groupOver — see pluginproto.Allow).
//
// Billing root (Plan 179 decision): Groups.plan_id FK → Plans (nullable =
// inherit = unlimited) is the group axis, and Users.billing_group_id names
// the group whose quota gates this user. Resolution order: the explicit
// billing_group_id wins; else the single Direct group when the caller holds
// exactly one membership; else (zero or many — including plugin callers,
// who see every group) no billing group resolves and the
// group quota is the unlimited sentinel. The server never sums over all
// Visible groups: an ambiguous multi-group caller must set an explicit
// billing_group_id rather than be gated on a merged total.
//
// Sentinel rules: an axis with no plan (user or group exists but names
// none) resolves to pluginproto.UnlimitedQuota() with a nil error —
// fail-open and explicit, never the zero value (which now means
// deny-all). An unknown user/group or any query error resolves the same
// sentinel with a non-nil error. Callers forward the returned quotas even
// when err != nil; err exists only so the caller can log it.
func enrichQuota(ctx context.Context, pool *pgxpool.Pool, userID string, directGroupIDs []string) (userQ, groupQ pluginproto.Quota, err error) {
	userQ = pluginproto.UnlimitedQuota()
	groupQ = pluginproto.UnlimitedQuota()

	// Unknown user vs no plan: the first is an error, the second is a
	// normal unlimited axis. Look up the plan reference first so the
	// two do not collapse into one case.
	var userPlanID *string
	if qerr := pool.QueryRow(ctx,
		`SELECT plan_id::text FROM users WHERE id = $1`, userID).
		Scan(&userPlanID); qerr != nil {
		return userQ, groupQ, qerr
	}
	if userPlanID != nil && *userPlanID != "" {
		if qerr := pool.QueryRow(ctx, `
			SELECT max_storage_bytes, max_ai_spend_cents_month
			FROM   plans
			WHERE  id = $1`, *userPlanID).
			Scan(&userQ.MaxStorageBytes, &userQ.MaxAISpendCents); qerr != nil {
			return userQ, groupQ, qerr
		}

		// Current B2 storage: sum of all delta events for this user,
		// clamped at zero so deletes that overshoot read back as 0,
		// never negative.
		_ = pool.QueryRow(ctx,
			`SELECT GREATEST(COALESCE(SUM(bytes_delta), 0), 0) FROM storagedelta WHERE user_id = $1`, userID).
			Scan(&userQ.StorageBytesUsed)

		// AI spend this calendar month (UTC).
		yearMonth := time.Now().UTC().Format("2006-01")
		_ = pool.QueryRow(ctx, `
			SELECT COALESCE(SUM(amount_cents), 0)
			FROM   aicalls
			WHERE  user_id = $1
			  AND  to_char(recorded_at AT TIME ZONE 'UTC', 'YYYY-MM') = $2`,
			userID, yearMonth).
			Scan(&userQ.AISpendCentsMonth)
	}

	// Billing group axis. resolveBillingGroupID applies the single
	// rule both here and in EnrichIdentity: explicit billing_group_id
	// wins, else the single direct group, else none (unlimited).
	if billingGroupID := resolveBillingGroupID(ctx, pool, userID, directGroupIDs); billingGroupID != "" {
		groupQ, err = enrichGroupQuota(ctx, pool, billingGroupID)
		return userQ, groupQ, err
	}
	// Zero or many direct groups and no explicit billing group: no single
	// group to gate on → unlimited. Multi-group callers set an explicit
	// billing_group_id.
	return userQ, groupQ, nil
}

// resolveBillingGroupID names the group whose plan quota gates userID:
// the explicit Users.billing_group_id first, else the single direct
// group when the caller holds exactly one membership, else "" (no
// billing group → unlimited). A missing billing_group_id column
// (database predates the Plan 179 schema) or any query error falls
// through to the heuristic, never to a failure. Super-admin and plugin
// callers, who see every group, resolve "" unless they set an explicit
// billing_group_id — the server never gates on a merged total.
func resolveBillingGroupID(ctx context.Context, pool rowQuerier, userID string, directGroupIDs []string) string {
	var explicit *string
	if err := pool.QueryRow(ctx,
		`SELECT billing_group_id::text FROM users WHERE id = $1`, userID).
		Scan(&explicit); err == nil && explicit != nil && *explicit != "" {
		// An explicit billing group that names a personal group is
		// ignored: personal groups are never billing groups.
		var kind *string
		_ = pool.QueryRow(ctx,
			`SELECT kind FROM groups WHERE id = $1::uuid`, *explicit).Scan(&kind)
		if kind == nil || *kind != "personal" {
			return *explicit
		}
	}
	if len(directGroupIDs) == 1 {
		return directGroupIDs[0]
	}
	return ""
}

// enrichGroupQuota resolves the quota for one billing group: its plan's
// limits plus usage summed over rows stamped with that group_id. Rows with
// a NULL group_id (pre-backfill history, or writes from callers with no
// billing group) are excluded from every group's sums. A group with no
// plan resolves the unlimited sentinel with a nil error; an unknown group
// or any query error resolves the same sentinel with a non-nil error.
func enrichGroupQuota(ctx context.Context, pool *pgxpool.Pool, groupID string) (pluginproto.Quota, error) {
	q := pluginproto.UnlimitedQuota()
	var groupPlanID *string
	if err := pool.QueryRow(ctx,
		`SELECT plan_id::text FROM groups WHERE id = $1`, groupID).
		Scan(&groupPlanID); err != nil {
		return q, err
	}
	if groupPlanID == nil || *groupPlanID == "" {
		return q, nil
	}
	if err := pool.QueryRow(ctx, `
		SELECT max_storage_bytes, max_ai_spend_cents_month
		FROM   plans
		WHERE  id = $1`, *groupPlanID).
		Scan(&q.MaxStorageBytes, &q.MaxAISpendCents); err != nil {
		return q, err
	}
	_ = pool.QueryRow(ctx,
		`SELECT GREATEST(COALESCE(SUM(bytes_delta), 0), 0) FROM storagedelta WHERE group_id = $1`, groupID).
		Scan(&q.StorageBytesUsed)
	yearMonth := time.Now().UTC().Format("2006-01")
	_ = pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(amount_cents), 0)
		FROM   aicalls
		WHERE  group_id = $1
		  AND  to_char(recorded_at AT TIME ZONE 'UTC', 'YYYY-MM') = $2`,
		groupID, yearMonth).
		Scan(&q.AISpendCentsMonth)
	return q, nil
}

// minPoolConns is the fewest database connections the server allows itself
// when DATABASE_URL sets no pool_max_conns.
const minPoolConns = 16

// groupResolver returns the caller's GroupSet: the groups in ctx's
// memberships (Direct) expanded downward to the whole subtree beneath
// each (Visible). The engine's @scoped hooks filter reads and reject
// out-of-subtree writes on Visible, and auto-fill group_id on create
// for single-Direct-group callers. A plugin caller keeps the all-groups
// branch deliberately, so a plugin serving every tenant keeps
// cross-tenant visibility — narrowing that is a later decision, not this
// plan. An operator sees the groups their memberships reach, like every
// other caller. An unauthenticated caller gets empty sets
// (not nil): empty means no access. Without this wired into engine.New,
// @scoped enforcement is silently inert — group_id is never auto-filled
// (a NOT NULL violation on create) and reads aren't isolated by
// membership.
//
// Both gates read the tree the same way: the permission resolver
// walks up (a grant held on an ancestor reaches the target) while this
// resolver expands down (a membership in a group reaches every child).
// Grant on acme authorizes a write anchored at acme.sales, and the
// same membership makes acme.sales rows visible. Expansion is downward
// only (mg.path @> g.path, g at or below the membership's group), so a
// tenant never sees another tenant or its children.
//
// The same query also returns the groups strictly above each
// membership (g.path @> mg.path, g != mg) as Ancestors, in one round
// trip: the reach of something offered at a group to the groups
// beneath it (a saved tree filter shared at acme reaches a member of
// acme.sales). Direct and Visible come from the downward rows exactly
// as before; @scoped enforcement never reads Ancestors.
func groupResolver(pool *pgxpool.Pool) engine.GroupResolver {
	return func(ctx context.Context) (engine.GroupSet, error) {
		u, ok := auth.UserFromContext(ctx)
		if !ok {
			return engine.GroupSet{Direct: []string{}, Visible: []string{}, Ancestors: []string{}}, nil
		}
		set, err := groupSetForUser(ctx, pool, u)
		if err != nil {
			return engine.GroupSet{}, err
		}
		return cutToLimit(ctx, pool, u.Limit, set)
	}
}

// groupSetForUser is groupResolver's body for one named user: the same
// membership expansion, personal-group and bound cuts, keyed on u rather
// than on the request's caller. POST /access/explain uses it to ask for
// the explained user's Visible set instead of the caller's.
func groupSetForUser(ctx context.Context, pool *pgxpool.Pool, u auth.User) (engine.GroupSet, error) {
	{
		if u.Kind == "plugin" {
			rows, err := pool.Query(ctx, `SELECT id::text FROM groups`)
			if err != nil {
				return engine.GroupSet{}, err
			}
			defer rows.Close()
			var all []string
			for rows.Next() {
				var gid string
				if err := rows.Scan(&gid); err != nil {
					return engine.GroupSet{}, err
				}
				all = append(all, gid)
			}
			if err := rows.Err(); err != nil {
				return engine.GroupSet{}, err
			}
			return engine.GroupSet{Direct: all, Visible: all, Ancestors: all}, nil
		}
		// below is true for a group at or beneath the membership's group
		// (the rows Direct and Visible always came from) and false for one
		// strictly above it (Ancestors).
		rows, err := pool.Query(ctx, `
			SELECT DISTINCT g.id::text, g.path::text, (g.id = m.group_id) AS direct, (mg.path @> g.path) AS below
			FROM memberships m
			JOIN groups mg ON mg.id = m.group_id
			JOIN groups g  ON mg.path @> g.path OR g.path @> mg.path
			WHERE m.user_id = $1`, u.ID)
		if err != nil {
			return engine.GroupSet{}, err
		}
		defer rows.Close()
		var direct, visible []string
		ancestors := []string{}
		seenAncestor := map[string]bool{}
		// groupPath maps each returned group id to its ltree path, so a
		// bound caller can cut the sets to the bound.
		groupPath := map[string]string{}
		type rowInfo struct {
			gid      string
			path     string
			isDirect bool
			below    bool
		}
		var allRows []rowInfo
		for rows.Next() {
			var gid, path string
			var isDirect, below bool
			if err := rows.Scan(&gid, &path, &isDirect, &below); err != nil {
				return engine.GroupSet{}, err
			}
			groupPath[gid] = path
			allRows = append(allRows, rowInfo{gid: gid, path: path, isDirect: isDirect, below: below})
		}
		for _, r := range allRows {
			if !r.below {
				if !seenAncestor[r.gid] {
					seenAncestor[r.gid] = true
					ancestors = append(ancestors, r.gid)
				}
				continue
			}
			visible = append(visible, r.gid)
			if r.isDirect {
				direct = append(direct, r.gid)
			}
		}
		if err := rows.Err(); err != nil {
			return engine.GroupSet{}, err
		}
		if direct == nil {
			direct = []string{}
		}
		if visible == nil {
			visible = []string{}
		}
		// A person's own personal groups are visible to them, but never
		// Direct or Ancestors: billing derivation and the @scoped group_id
		// auto-fill are therefore unchanged.
		if u.Kind == "human" {
			seen := map[string]bool{}
			for _, g := range visible {
				seen[g] = true
			}
			prows, err := pool.Query(ctx, `SELECT id::text, path::text FROM groups WHERE owner_user_id = $1`, u.ID)
			if err != nil {
				return engine.GroupSet{}, err
			}
			defer prows.Close()
			for prows.Next() {
				var gid, path string
				if err := prows.Scan(&gid, &path); err != nil {
					return engine.GroupSet{}, err
				}
				groupPath[gid] = path
				if !seen[gid] {
					seen[gid] = true
					visible = append(visible, gid)
				}
			}
			if err := prows.Err(); err != nil {
				return engine.GroupSet{}, err
			}
		}
		// A caller bound to a group acts only inside it: cut every set to
		// the groups whose ltree path equals or lies beneath the bound.
		if bound := u.GroupBound; bound != "" {
			inside := func(gid string) bool {
				p, ok := groupPath[gid]
				if !ok {
					return false
				}
				return p == bound || strings.HasPrefix(p, bound+".")
			}
			var newVisible, newDirect, newAncestors []string
			for _, gid := range visible {
				if inside(gid) {
					newVisible = append(newVisible, gid)
				}
			}
			for _, gid := range direct {
				if inside(gid) {
					newDirect = append(newDirect, gid)
				}
			}
			for _, gid := range ancestors {
				if inside(gid) {
					newAncestors = append(newAncestors, gid)
				}
			}
			// When the bound is reachable only through a membership above
			// it, the bound's own group becomes a direct group.
			boundGroupID := ""
			for gid, p := range groupPath {
				if p == bound {
					boundGroupID = gid
					break
				}
			}
			if boundGroupID != "" {
				seenDirect := map[string]bool{}
				for _, gid := range newDirect {
					seenDirect[gid] = true
				}
				seenVisible := map[string]bool{}
				for _, gid := range newVisible {
					seenVisible[gid] = true
				}
				if seenVisible[boundGroupID] && !seenDirect[boundGroupID] {
					newDirect = append(newDirect, boundGroupID)
					if !seenVisible[boundGroupID] {
						newVisible = append(newVisible, boundGroupID)
					}
				}
			}
			if newVisible == nil {
				newVisible = []string{}
			}
			if newDirect == nil {
				newDirect = []string{}
			}
			if newAncestors == nil {
				newAncestors = []string{}
			}
			return engine.GroupSet{Direct: newDirect, Visible: newVisible, Ancestors: newAncestors}, nil
		}
		return engine.GroupSet{Direct: direct, Visible: visible, Ancestors: ancestors}, nil
	}
}

func main() {
	// Secrets are read from the secrets file (loadSecrets below), never from
	// the environment. Configuration is never read from env either:
	// loadServerConfig reads the ini files, and `omni dev` passes its
	// per-child values as --dev-* flags.
	// A first word that is no subcommand is a typo: say so and exit rather
	// than start a server against the configured database.
	switch classifyCLI(os.Args[1:]) {
	case cliHelp:
		printUsage(os.Stdout)
		return
	case cliUnknown:
		fmt.Fprintf(os.Stderr, "omni: unknown command %q\n\n", os.Args[1])
		printUsage(os.Stderr)
		os.Exit(2)
	}
	launch = parseDevLaunch(os.Args[1:])

	// `server bootstrap [...]` seeds the database and `server apikey
	// [...]` issues an API key, each then exits; with no subcommand
	// the server runs normally.
	if len(os.Args) > 1 && os.Args[1] == "bootstrap" {
		runBootstrap(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "migrate-tickets" {
		runMigrateTickets(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "migrate-bug-columns" {
		runMigrateBugColumns(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "migrate-ticket-owner" {
		runMigrateTicketOwner(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "apikey" {
		runAPIKey(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "enroll-token" {
		runEnrollToken(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "signup-rule" {
		runSignupRule(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "provision" {
		runProvision(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "deploy" {
		runDeploy(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "scim-token" {
		runSCIMToken(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "service-account" {
		runServiceAccount(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "admin" {
		runAdmin(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "group-mapping" {
		runGroupMapping(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "dev" {
		runDev(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "converge-plugins" {
		runConvergePlugins()
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "project-server" {
		runProjectServer(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "app" {
		if err := runApp(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}

	// Server mode (no recognized subcommand above). The only flag it
	// takes is --allow-destructive, which permits the boot
	// self-migrate to apply destructive ops — the same meaning the
	// flag carries on `migrate apply` and /schema/apply: the
	// operator owns the consequences, no covering backup is taken.
	// Unknown arguments are otherwise ignored (historical
	// behavior), but THIS flag is now honored instead of silently
	// dropped — a silently ignored destructive flag is how an
	// operator believes a migration ran that never did.
	allowDestructive := extractAllowDestructive(os.Args[1:])
	if allowDestructive {
		log.Print("self-migrate: --allow-destructive set — boot may apply destructive ops without a covering backup")
	}

	secrets := loadSecrets()
	cfg := loadServerConfig()
	port := cfg.Port
	dsn := cfg.DatabaseURL
	schemaDir := cfg.SchemaDir
	if schemaDir == "" {
		log.Fatal("OMNI_SCHEMA_DIR is required — the engine loads the IR from this directory at startup")
	}

	logTail := logtail.New(logtail.Keep) // GET /logs
	obs := observability.New(io.MultiWriter(os.Stdout, logTail), slog.LevelInfo)

	// Storage credentials come from the secrets file; the engine builds its
	// file storages inside engine.New below.
	storage.SetCredentials(secrets.Storage)
	// The deployment's bucket and region (blank = the schema's own).
	storage.SetBackblazeOverride(cfg.B2Bucket, cfg.B2Region)

	// Parse the DSN so a query tracer can be attached — every DB
	// query's duration is then recorded in the observability registry.
	// The pool does not dial until the first query, so the server
	// starts without a database.
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		log.Fatalf("database DSN: %v", err)
	}
	applyDBPassword(poolCfg.ConnConfig, secrets.PGPassword)
	poolCfg.ConnConfig.Tracer = &queryTracer{obs: obs}
	// The driver's default is one connection per CPU, at least four. On a
	// small server a few slow queries then hold every connection and even
	// the quickest request waits behind them.
	if poolCfg.MaxConns < minPoolConns && !strings.Contains(dsn, "pool_max_conns") {
		poolCfg.MaxConns = minPoolConns
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		log.Fatalf("database pool: %v", err)
	}
	defer pool.Close()

	// DDL pool for schema migrations and the /schema/* endpoints. Falls back
	// to pool (DATABASE_URL) so omni-app — which owns the database — handles
	// DDL directly. MIGRATE_DATABASE_URL is accepted as an optional override
	// for deployments that want a separate DDL role.
	ddlPool := pool
	if mdsn := cfg.MigrateDatabaseURL; mdsn != "" {
		var mpool *pgxpool.Pool
		mcfg, perr := pgxpool.ParseConfig(mdsn)
		if perr != nil {
			log.Fatalf("migrate database DSN: %v", perr)
		}
		applyDBPassword(mcfg.ConnConfig, secrets.PGPassword)
		mpool, err = pgxpool.NewWithConfig(context.Background(), mcfg)
		if err != nil {
			log.Fatalf("migrate database pool: %v", err)
		}
		defer mpool.Close()
		ddlPool = mpool
	}

	permEngine := permissions.New(resolvePermissions(pool))
	permEngine.SetBoundLookup(func(ctx context.Context) string {
		u, _ := auth.UserFromContext(ctx)
		return u.GroupBound
	})
	permEngine.SetLimits(engineLimit, resolveCeiling(pool))
	// Plugin denial handling: enforce denies, record observes and allows.
	// Never the default; set PLUGIN_PERMISSIONS=record only to migrate or
	// for the checker's dynamic pass.
	engine.SetPluginRecordMode(cfg.PluginPermissions == "record")

	// The event hub fans Postgres NOTIFY events out to subscription
	// resolvers; the listener holds its own dedicated connection for
	// LISTEN.
	hub := eventbus.NewHub()
	listenCfg := listenConnConfig(poolCfg)
	listener := eventbus.NewListener(hub, func(ctx context.Context) (eventbus.NotifyConn, error) {
		return pgx.ConnectConfig(ctx, listenCfg.Copy())
	}, obs.Logger)
	go listener.Run(context.Background())

	// Canonicalise legacy link rows before the new CHECK/unique land,
	// so self-migrate finds clean rows. Idempotent; no-op when the table
	// does not exist yet.
	if err := canonTicketLinks(context.Background(), pool, obs.Logger); err != nil {
		obs.Logger.Warn("canon ticket links", "err", err)
	}

	// Make workflow state and transition names unique before the new
	// unique constraints land (Plan 273): the oldest row of each duplicate
	// set keeps its name, the rest are renamed, nothing is deleted or
	// repointed. Idempotent; no-op when the tables do not exist yet.
	if _, err := ticketmigrate.RenameDuplicateWorkflowRows(context.Background(), pool, ticketmigrate.Options{}, func(format string, args ...any) {
		obs.Logger.Warn(fmt.Sprintf(format, args...))
	}); err != nil {
		obs.Logger.Warn("rename duplicate workflow rows", "err", err)
	}

	// Converge pre-Plan-179 plan rows (0 = unlimited) to the new
	// negative-means-unlimited sentinel (0 = deny-all) before the new
	// schema is planned, so legacy plans stay unlimited after upgrade.
	// Idempotent; no-op on fresh installs and once converged.
	if err := migrateQuotaSentinel(context.Background(), pool, obs.Logger); err != nil {
		obs.Logger.Warn("migrate quota sentinel", "err", err)
	}

	// Rename tickets.reporter_id to tickets.owner_user_id in place before
	// the new schema is planned, so self-migrate sees no column drop/add
	// and every row keeps its owner. Idempotent; no-op on fresh installs
	// and once renamed. Runs on the DDL pool — RENAME is DDL, which the
	// app role may not hold.
	if _, err := ticketmigrate.RenameTicketOwnerColumn(context.Background(), ddlPool, ticketmigrate.Options{}); err != nil {
		obs.Logger.Warn("rename ticket owner column", "err", err)
	}

	// Rename workflowstates.owner to workflowstates.turn the same way
	// (Plan 102): in place, before the schema is planned, so every state
	// keeps its human/computer value. Not a DSL rename directive — the mci
	// fragment owns the `rename WorkflowStates` block. Idempotent; no-op on
	// fresh installs and once renamed. DDL pool for the same reason.
	if _, err := ticketmigrate.RenameWorkflowStateTurnColumn(context.Background(), ddlPool, ticketmigrate.Options{}); err != nil {
		obs.Logger.Warn("rename workflow state turn column", "err", err)
	}

	// Give every transition with a null roles list its list from the old
	// actor_kind/auto_fire pair, BEFORE the schema is planned: the new
	// schema drops those columns and makes roles non-null, so no row may
	// reach the drop with a null list. Idempotent; never overwrites a
	// non-null list; no-op on fresh installs and once the old columns are
	// gone.
	if _, err := ticketmigrate.BackfillTransitionRoles(context.Background(), ddlPool, ticketmigrate.Options{}); err != nil {
		obs.Logger.Warn("backfill transition roles", "err", err)
	}

	// Give every ticket its description from the kind extension table that
	// still carries it, BEFORE the schema is planned: the new schema moves
	// description onto the Tickets anchor and drops the extension column,
	// so no text may reach the drop un-copied. Idempotent; never overwrites
	// a non-null anchor value; no-op on fresh installs and once the
	// extension columns are gone.
	if _, err := ticketmigrate.BackfillAnchorDescription(context.Background(), ddlPool, ticketmigrate.Options{}); err != nil {
		obs.Logger.Warn("backfill anchor description", "err", err)
	}

	// Source of truth: the DB (schema_versions) when a DDL pool is wired,
	// else disk. loadSchemaIR seeds the table from OMNI_SCHEMA_DIR on first
	// boot, so existing deployments are unaffected.
	ir, err := loadSchemaIR(context.Background(), ddlPool, schemaDir, obs.Logger, allowDestructive, cfg)
	if err != nil {
		log.Fatalf("load schema: %v", err)
	}
	expandedIR, _, _ := engine.ExpandTicketKinds(ir)
	permEngine.SetBoundSafeResources(engine.BoundSafeResources(expandedIR))

	// Ticket actions (Plan 103): give every existing `write` holder on a
	// ticket resource transition/assign/change_owner, once, so the upgrade
	// that gates state moves on transition stops none. After the schema
	// load (the resource set comes from the merged IR, plugin-fragment
	// kinds included) and BEFORE bootstrap.Run, whose system_admin ticket-
	// action seed would otherwise trip the one-shot guard. Idempotent;
	// no-op on fresh installs and once any ticket action exists.
	if err := grandfatherTicketActions(context.Background(), pool, ticketActionResources(ir), obs.Logger); err != nil {
		obs.Logger.Warn("grandfather ticket actions", "err", err)
	}

	// Self-bootstrap: seed the auth tables (root group, roles, permissions)
	// on every boot — idempotent, a no-op once seeded. With self-migrate above,
	// a fresh deploy comes up fully ready with no out-of-band bootstrap step.
	if err := bootstrap.Run(context.Background(), pool); err != nil {
		log.Fatalf("self-bootstrap: %v", err)
	}

	// Report stored conditions that no longer validate under the current
	// rules (e.g. written in the retired format); leave the rows alone.
	countInvalidRolePermissionConditions(context.Background(), pool, ir, obs.Logger)

	// Installable plugins: the merged plugins rows this
	// install should run. The baseline seeds run first, then installed
	// packages declare themselves via drop-ins (a drop-in's package/unit
	// wins over the built-in defaults for the same name). `omni provision`
	// reads the enabled set via /plugins/desired and converges the box to it.
	if err := grandfatherPluginApprovals(context.Background(), pool, obs.Logger); err != nil {
		obs.Logger.Warn("grandfather plugin approvals", "err", err)
	}
	if err := seedDefaultPlugins(context.Background(), pool, cfg.PluginTrust); err != nil {
		obs.Logger.Warn("seed default plugins", "err", err)
	}
	// Installed plugin packages declare themselves here, so adding a plugin to
	// a box needs no change to the server. Runs after the seed so a drop-in's
	// package/unit wins over the built-in defaults for the same name.
	dropInDir := cfg.PluginsDir
	if dropInDir == "" {
		dropInDir = pluginDropInDir
	}
	if err := loadPluginDropIns(context.Background(), pool, dropInDir, obs.Logger, cfg.PluginTrust); err != nil {
		obs.Logger.Warn("load plugin drop-ins", "dir", dropInDir, "err", err)
	}

	// Compliance trail partitions + retention (monthly RANGE on
	// occurred_at, 7-year default window, detach-never-delete). Runs
	// after the self-migrate above so the table exists; warn-and-continue
	// covers SCHEMA_AUTO_MIGRATE=off deployments that haven't applied it
	// yet. The periodic partition pre-creation scheduler is relay's to
	// own when it lands — until then every boot pre-creates three
	// months; see ensureAuditPartitions.
	if err := ensureAuditPartitions(context.Background(), ddlPool, obs.Logger, cfg); err != nil {
		obs.Logger.Warn("ensure audit partitions", "err", err)
	}
	// Grant changes end the affected users' sessions (revocation.go).
	if err := ensureGrantVersionTrigger(context.Background(), ddlPool); err != nil {
		obs.Logger.Warn("grant-version trigger", "err", err)
	}
	// A role may only be held in its own group (rolegroup.go): the trigger
	// enforces it on every write path, and the check reports pre-existing
	// rows that break it without changing them.
	if err := ensureRoleGroupTrigger(context.Background(), ddlPool); err != nil {
		obs.Logger.Warn("role-group trigger", "err", err)
	}
	if err := checkRoleGroupInvariant(context.Background(), ddlPool, obs.Logger); err != nil {
		obs.Logger.Warn("role-group invariant check", "err", err)
	}

	// AccessRequests workflow: converge the requested → approved |
	// denied states at boot (idempotent), the same way the plugin-owned
	// kinds converge theirs. Warn-and-continue: tickets of this kind
	// cannot be filed until the workflow exists, but the server must
	// still boot on a schema that predates the kind.
	if err := engine.ConvergeAccessRequestsWorkflow(context.Background(), ir, engine.NewPgxSource(pool)); err != nil {
		obs.Logger.Warn("converge accessrequests workflow", "err", err)
	}
	// Plain ticket workflow: converge the todo → in_progress → done
	// states at boot (idempotent), the same way. Warn-and-continue:
	// bare tickets cannot be filed until the workflow exists, but the
	// server must still boot on a schema that predates the kind.
	if err := engine.ConvergeTicketWorkflow(context.Background(), ir, engine.NewPgxSource(pool)); err != nil {
		obs.Logger.Warn("converge ticket workflow", "err", err)
	}
	// Conversations workflow: converge the idle → running → idle and
	// idle → archived states at boot (idempotent), the same way.
	// Warn-and-continue: chat tickets cannot be filed until the
	// workflow exists, but the server must still boot on a schema that
	// predates the kind.
	if err := engine.ConvergeConversationsWorkflow(context.Background(), ir, engine.NewPgxSource(pool)); err != nil {
		obs.Logger.Warn("converge conversations workflow", "err", err)
	}

	// Observed-plugins table (Plugins, part of the DSL schema —
	// created by the self-migrate above): populated when a plugin announces
	// itself on the WS registration path. The startup sweep clears connected
	// flags left over from the previous server process.
	if err := resetPluginsConnected(context.Background(), pool); err != nil {
		obs.Logger.Warn("reset plugins connected flags", "err", err)
	}

	// Process secret (JWT signing key): generated + stored
	// in the DB on first boot and reused thereafter, so it rides the backup
	// instead of being injected. Must run before the issuer/authenticator below
	// read it; a value in the secrets file still overrides.
	if err := ensureServerSecrets(context.Background(), pool, &secrets); err != nil {
		log.Fatalf("server secrets: %v", err)
	}
	// One letter case per address, so sign-in never splits an account.
	if err := normalizeUserEmails(context.Background(), pool, obs.Logger); err != nil {
		obs.Logger.Warn("normalize user emails", "err", err)
	}

	// The compliance trail (AuditEvents) is engine core: the server is
	// its sole writer through the DML pool underneath GraphQL, with
	// bounded synchronous writes that log-and-continue into
	// audit_dropped_total. A nil DB would disable capture (tests).
	auditDropped := obs.Metrics.Counter("audit_dropped_total")
	auditCfg := &engine.AuditConfig{
		DB:          pool,
		Log:         obs.Logger,
		MarkDropped: auditDropped.Inc,
	}
	var router *engine.PluginRouter // the engine's, which asks canPerform once it serves
	eng, err := engine.New(engine.Config{
		IR:          ir,
		Pool:        pool,
		Hub:         hub,
		Permissions: permEngine,
		// Row-anchored writes: a grant must reach the group a row lands
		// in. Plugins authorize through the same engine as humans.
		WriteScope: writeScope{db: pool},
		Groups:     groupResolver(pool),
		// Named transition roles: which of the edge's role names the
		// caller holds in the ticket's group reach (group, ancestor,
		// or system). The move hook calls this; nil would admit only
		// empty role lists.
		RoleHolders: resolveRoleHolders(pool),
		// _access decides through the same write scope and role holders
		// as the writes, so the report and the enforcement agree.
		RowAccessDeps: &engine.RowAccessDeps{Scope: writeScope{db: pool}, RoleHolders: resolveRoleHolders(pool)},
		Audit:         auditCfg,
		ExtraQueries: graphql.Fields{
			"effectivePermission": effectivePermissionQuery(pool),
			// Who the caller is (null without a user identity); no grant
			// needed to learn it.
			"viewer": engine.ViewerField(engine.NewPgxSource(pool), ir.Tables["Users"]),
			// Where the caller may share saved tree filters and which
			// groups they curate: the same two functions the
			// SavedTreeFilters write hooks call.
			"savedTreeFilterAccess": engine.SavedTreeFilterAccessField(engine.NewPgxSource(pool), ir.Tables["Groups"], groupResolver(pool), permEngine),
			"canPerform":            canPerformQuery(permEngine, writeScope{db: pool}, func(h string) string { return router.Owner(h) }, pool),
			"ticketFunnel":          ticketFunnelQuery(engine.NewPgxSource(pool), permEngine, groupResolver(pool), ir.Tables["Tickets"]),
		},
		ExtraMutations: graphql.Fields{
			"ensurePersonalGroup": ensurePersonalGroupField(pool),
		},
	})
	if err != nil {
		log.Fatalf("engine.New: %v", err)
	}
	router = eng.PluginRouter()
	registrations := newPluginStore(pool, obs.Logger)
	// Trail writer for plugin config sets (nil in tests, pool here).
	registrations.audit = pool
	// Direct-SQL principal writes bypass the GraphQL hooks, so flush the
	// permission cache explicitly.
	registrations.invalidate = permEngine.Invalidate
	eng.SetPluginRegistry(registrations)

	// Dev supervision: the server owns its plugins' processes (see
	// pluginsupervisor.go). Opt-in by env so production — where systemd
	// owns them — never supervises. Started here so the lifecycle
	// endpoints can nudge it below.
	var devSupervisor *pluginSupervisor
	if superviseEnabled() {
		devSupervisor = newPluginSupervisor(pool, "http://127.0.0.1:"+port, obs.Logger)
		go devSupervisor.Run(context.Background())
	}
	// Orphan protection for launcher-owned servers (see devwatch.go):
	// `omni dev [--all]` holds the write end of the watched pipe; its
	// death closes it and this process exits instead of stranding a
	// server holding its port. No-ops without the launcher env.
	startDevWatchdog(obs.Logger)

	// /query chain (outer → inner): observability times the whole
	// request and records its status; the authenticator attaches the
	// API-key/JWT user or rejects with 401; the rate limiter charges
	// queries per user (WebSocket subscriptions bypass it).
	// One Issuer mints the SSO login JWTs and verifies them on later requests,
	// so both paths share a single signing secret.
	issuer := auth.NewIssuer(loadJWTSecret(secrets.JWTSecret), 15*time.Minute)
	plugins := newPluginRegistry()
	authenticator := newAuthenticator(pool, issuer, plugins)
	ledger := newUsageLedger(pool, time.Now, obs.Logger)
	limiter := newRateLimiter(pool, time.Now, ledger)
	go limiter.RunEviction(context.Background(), rateLimitEvictEvery)
	go ledger.Run(context.Background(), 15*time.Second)
	go newBackupAlerter(pool, cfg.StateFile, obs.Logger).Run(context.Background())
	queryHandler := obs.HTTPMiddleware("graphql",
		// A plugin acting for its caller presents a delegated token here.
		authenticator.MiddlewareFor(auth.DelegatedAudience)(rateLimit(limiter, idempotencyKey(eng.HTTPHandler()))))

	http.Handle("/query", queryHandler)
	// /subscriptions can't ride the HTTP auth middleware (it wraps the
	// ResponseWriter, breaking the WS upgrade) and browser clients can't set an
	// Authorization header on a handshake — so the WS handler authenticates from
	// the connection_init payload instead, via this resolver. AuthenticateConnection
	// enforces the accepted-audience contract when the request context carries one
	// (an app host's /subscriptions stamps its origin there): on such a connection
	// only a JWT for that audience, bound to its group, is admitted. The main
	// host's /subscriptions context carries none, so there it is Authenticate
	// unchanged.
	eng.SetSubscriptionAuthenticator(authenticator.AuthenticateConnection)
	// A /query reply larger than QUERY_REPLY_LIMIT bytes is refused with a
	// REPLY_TOO_LARGE error instead of being sent.
	eng.SetQueryReplyLimit(cfg.QueryReplyLimit)
	// Registration needs the plugin's identity even while it is pending, so
	// the row records who the operator is approving (see IdentifyPlugin).
	eng.SetPluginIdentifier(pluginIdentifier(pool, plugins))
	http.Handle("/subscriptions", eng.WebSocketHandler())
	// GET /files/<folder>/<name>: durable, path-addressed download links for the
	// Files block. Behind the same auth chain as /query and resolved only
	// through the @scoped `files` query, so it grants no access /query wouldn't.
	http.Handle("/files/", obs.HTTPMiddleware("files-path",
		// A delegated token reads the same files its caller could.
		authenticator.MiddlewareFor(auth.DelegatedAudience)(rateLimit(limiter, filesPathHandler(eng)))))
	// GET /schema/dsl: the current schema DSL (source of truth = schema_versions),
	// readable by any authenticated client so it can discover what the server
	// offers. Authenticated like /query — the admin gate admits a bearer from
	// a signed-in system_admin.
	http.Handle("/schema/dsl", obs.HTTPMiddleware("schema-dsl",
		authenticator.Middleware(currentSchemaDSLHandler(ddlPool))))
	// Plugin bootstrap. Production serves it on a peer-checked Unix socket
	// (bootstrapsock.go): the kernel names the calling OS user, and only a
	// plugin's own system user gets its key. The loopback HTTP route, which
	// hands any local process any plugin's key, is mounted only where the
	// socket cannot run: a non-Linux host, or a server not started by its
	// systemd unit (development, where /run/omni does not exist).
	if err := listenBootstrapSocket(pluginproto.BootstrapSocketPath, plugins, obs.Logger); err == nil {
		obs.Logger.Info("plugin bootstrap on peer-checked socket", "path", pluginproto.BootstrapSocketPath)
	} else {
		obs.Logger.Warn("plugin bootstrap on loopback HTTP: any local process can obtain any plugin's key; production must run under omni.service",
			"reason", err)
		http.Handle("/plugin/bootstrap", obs.HTTPMiddleware("plugin-bootstrap", plugins.bootstrapHandler()))
	}
	// /plugins/desired: localhost-only roster read for `omni provision`, which
	// runs as root and cannot peer-auth to Postgres as omni-app.
	http.Handle("/plugins/desired", obs.HTTPMiddleware("plugins-desired", pluginsDesiredHandler(pool)))
	// /plugins/kill: operator-gated bounce of a connected plugin — shutdown
	// frame down its registration WS, systemd restarts the process.
	// /plugins/enable|disable|restart: the lifecycle switchboard over the
	// desired-state roster (see pluginlifecycle.go). changed nudges the
	// dev supervisor and drops the converge trigger the privileged
	// converger watches — both best-effort, the DB flip is the commit.
	killGate := &adminGate{auth: authenticator, pool: pool}
	http.Handle("/plugins/kill", obs.HTTPMiddleware("plugins-kill",
		pluginKillHandler(killGate, registrations, eng.KillPlugin)))
	// Unauthenticated-route limiter (per client network): shared by the
	// email sign-in pair below and the plugin enrolment redemption.
	authIPLimiter := newAuthIPLimiter()
	go authIPLimiter.RunEviction(context.Background(), 5*time.Minute)
	// Remote enrolment: the mint path is admin-gated (same gate), the
	// redeem path is unauthenticated — a remote plugin reaches the HTTPS
	// listener with nothing but the token — and covered by the auth IP
	// rate limiter like the email sign-in routes. Mounted on the
	// default mux so both the plain and the HTTPS listeners serve them.
	http.Handle("/plugins/enroll-token", obs.HTTPMiddleware("plugins-enroll-token",
		pluginEnrollTokenHandler(killGate, registrations)))
	http.Handle("/plugin/enroll", obs.HTTPMiddleware("plugin-enroll",
		authIPRateLimit(authIPLimiter, pluginEnrollHandler(registrations))))
	pluginChanged := func(name string) {
		if devSupervisor != nil {
			devSupervisor.Nudge()
		}
		requestConverge(obs.Logger)
	}
	// pluginReattach is the non-terminal twin of eng.KillPlugin: the
	// session unroutes, receives a reattach frame, and re-registers
	// attached or dark according to its row — no process bounce. The
	// server decides attachment; supervisors only keep processes alive.
	// Reached through the engine's WS handler, next to eng.KillPlugin.
	pluginReattach := func(pluginID, reason string) bool {
		if h, ok := eng.WebSocketHandler().(*engine.WebSocketHandler); ok {
			return h.ReattachPlugin(pluginID, reason)
		}
		return false
	}
	// Automatic key rotation on the registration socket: a session whose
	// stored key expires within seven days is renewed at registration
	// and re-checked once a day on its heartbeat (see needsRotation).
	// Bootstrap identities hold no stored key and are never rotated.
	if h, ok := eng.WebSocketHandler().(*engine.WebSocketHandler); ok {
		h.SetKeyRotation(registrations)
	}
	// The combined /plugins/enable handler builds its lifecycle half
	// without an explicit closure, so the lifecycle switch reads this
	// fallback. Disable and approve take the closure explicitly below.
	lifecycleReattach = pluginReattach
	// pluginRotateKey delivers a rotated key down the plugin's live
	// registration session (see WebSocketHandler.RotatePlugin); the
	// table rotation itself lives in the handler via the store.
	pluginRotateKey := func(pluginID, key string, expires time.Time) bool {
		if h, ok := eng.WebSocketHandler().(*engine.WebSocketHandler); ok {
			return h.RotatePlugin(pluginID, key, expires)
		}
		return false
	}
	http.Handle("/plugins/rotate", obs.HTTPMiddleware("plugins-rotate",
		pluginRotateHandler(killGate, registrations, pluginRotateKey)))
	// /plugins/enable and /accessrequests/approve|deny read the caller
	// from the request context, so they mount behind
	// authenticator.Middleware like /auth/keys: it attaches the caller or
	// answers 401. Plain Middleware, never MiddlewareFor(DelegatedAudience):
	// a plugin acting for a person must not enable modules or decide
	// access. TestCallerRoutesMountBehindAuthenticator pins this wiring.
	// The lifecycle half of /plugins/enable still narrows to the operator
	// through killGate.
	http.Handle("/plugins/enable", obs.HTTPMiddleware("plugins-enable",
		authenticator.Middleware(rateLimit(limiter,
			pluginEnableOrModuleHandler(killGate, registrations, pluginChanged, writeScopeGate(pool, permEngine))))))
	// /accessrequests/approve|deny: the AccessRequests transition — the
	// approval screen's materialiser (see accessrequests.go). Human-only
	// (accessApprover); the caller needs a grant reaching the request's
	// group (the module gate); the mode is validated against the request
	// shape before anything materialises. The old permissions-approve
	// operator endpoint is removed: plugin requests approve through the
	// same transition, which calls grantDeclared.
	http.Handle("/accessrequests/approve", obs.HTTPMiddleware("accessrequests-approve",
		authenticator.Middleware(rateLimit(limiter,
			accessRequestsApproveHandler(registrations, writeScopeGate(pool, permEngine), pool)))))
	http.Handle("/accessrequests/deny", obs.HTTPMiddleware("accessrequests-deny",
		authenticator.Middleware(rateLimit(limiter,
			accessRequestsDenyHandler(registrations, writeScopeGate(pool, permEngine), pool)))))
	// /plugins/permissions/decide: one answer for some of a plugin's
	// declared permissions, behind the access requests' own gate.
	http.Handle("/plugins/permissions/decide", obs.HTTPMiddleware("plugins-permissions-decide",
		authenticator.Middleware(rateLimit(limiter,
			pluginPermissionsDecideHandler(registrations, writeScopeGate(pool, permEngine), pool)))))
	// /access/explain: why the engine allows or refuses a user an
	// action on a resource in a group (see accessexplain.go). Mounted
	// behind plain authenticator.Middleware like the other caller
	// routes: session or API key only, no OAuth audience.
	http.Handle("/access/explain", obs.HTTPMiddleware("access-explain",
		authenticator.Middleware(rateLimit(limiter,
			accessExplainHandler(accessExplainFor(pool, permEngine, ir, func(h string) string { return router.Owner(h) }))))))
	// /access/add-people: add members and invites in one call, behind the
	// ordinary authenticator (see accessaddpeople.go).
	http.Handle("/access/add-people", obs.HTTPMiddleware("access-add-people",
		authenticator.Middleware(rateLimit(limiter,
			addPeopleHandler(pool, addPeopleAuthorize(permEngine), pool)))))
	// /apps/publish: the web app publish route — a version of the
	// group's app goes live: its confirmed files are copied into
	// OMNI_APPS_DIR, the live pointer flips in one transaction, the
	// trail records app.publish, and serving switches (see apps.go).
	// The caller needs write on webapps reaching the version's group.
	// OMNI_APPS_DOMAIN empty: only the root group's app can publish.
	// Set: a version in any group publishes there as a group app, once
	// the group's handle names an app host the public origin and
	// OAUTH_ALLOWED_REDIRECTS do not already claim. Mounted behind
	// authenticator.Middleware like the other caller routes;
	// TestCallerRoutesMountBehindAuthenticator pins this wiring.
	rootLive := &liveApps{}
	appStore := eng.FileStorage("WebAppFiles", "backblaze")
	if appStore == nil {
		appStore = eng.FileStorage("WebAppFiles", "local") // a development schema's
	}
	// The app host table: every published group app's host routes to its
	// handler (see apphost.go). OMNI_APPS_DOMAIN empty: nothing is ever
	// registered and every request goes to the main mux.
	appHostRegistry := newAppHosts(cfg.AppsDomain)
	// An app's token is bound to the app's group: the authenticator's
	// bound lookup resolves an app origin to the group's ltree path, and
	// answers an error for an app whose group was deleted or lost its
	// handle, so its tokens stop working. Any other audience is not ok.
	authenticator.SetBoundLookup(appBoundLookup(appHostRegistry, pool))
	webAppPublisher := &appPublisher{
		db:               pool,
		gate:             writeScopeGate(pool, permEngine),
		store:            appStore,
		appsDir:          cfg.AppsDir,
		origin:           cfg.OAuthRedirectBase,
		live:             rootLive,
		hosts:            appHostRegistry,
		log:              obs.Logger,
		appsDomain:       cfg.AppsDomain,
		allowedRedirects: cfg.OAuthAllowedRedirects,
	}
	http.Handle("/apps/publish", obs.HTTPMiddleware("apps-publish",
		authenticator.Middleware(rateLimit(limiter,
			appPublishHandler(webAppPublisher)))))
	http.Handle("/plugins/disable", obs.HTTPMiddleware("plugins-disable",
		pluginDisableHandler(killGate, registrations, pluginReattach, pluginChanged)))
	http.Handle("/plugins/restart", obs.HTTPMiddleware("plugins-restart",
		pluginRestartHandler(killGate, registrations, eng.KillPlugin)))
	// /plugins/approve: the trust-verdict switchboard over the same rows
	// (see pluginapprove.go). Rejection still kills the live session now;
	// approve and rebind reattach it so a dark plugin goes live within a
	// second. changed still nudges the supervisor/converger — convergence
	// is now an optimisation, not the enforcement.
	http.Handle("/plugins/approve", obs.HTTPMiddleware("plugins-approve",
		pluginApproveHandler(killGate, registrations, eng.KillPlugin, pluginChanged, pluginReattach)))
	// /audit/export: read-only CSV dump of the compliance trail for
	// auditors (the GraphQL binding serves live views; this serves the
	// "hand the auditor a file" flow). Same operator gate as
	// /plugins/kill. Single SELECT — reading the trail writes nothing.
	http.Handle("/audit/export", obs.HTTPMiddleware("audit-export",
		auditExportHandler(killGate, pool)))
	http.Handle("/health/backup", backupHealthHandler(cfg.StateFile))
	http.HandleFunc("GET /health/live", liveHandler)
	http.Handle("GET /health/ready", readyHandler(probeReady(pool)))
	http.Handle("GET /logs", obs.HTTPMiddleware("logs", logsHandler(killGate, logTail)))
	http.Handle("/metrics", loopbackOnly(obs.Metrics.Handler()))

	// /schema/{plan,apply,describe}: operator-only schema management over HTTP —
	// the codegen-migrate replacement. Mounted whenever SCHEMA_ENDPOINTS is on
	// (the DDL pool always exists, falling back to the runtime pool); gated by
	// the adminGate behind them — a bearer from a user holding system_admin.
	// apply runs the DDL,
	// records a schema_versions row, and hot-reloads the live engine (eng.Reload)
	// so the new schema serves with no restart; in-flight WebSocket connections
	// keep their schema until reconnect.
	var mcpSchema *schemaServer // the same server, for the MCP schema tools
	if schemaEndpointsEnabled(cfg) {
		ss := &schemaServer{ddl: ddlPool, gate: adminGate{auth: authenticator, pool: pool}, reload: eng.Reload, policy: cfg.backupPolicy(), invalidate: permEngine.Invalidate, pluginFragmentApplied: registrations.FragmentApplied}
		mcpSchema = ss
		http.Handle("/schema/plan", obs.HTTPMiddleware("schema-plan", http.HandlerFunc(ss.handlePlan)))
		http.Handle("/schema/apply", obs.HTTPMiddleware("schema-apply", http.HandlerFunc(ss.handleApply)))
		// /schema/describe: read-only DSL parse → JSON table+field structure.
		// Used by garnish (and other clients) to inspect schema metadata without
		// importing the omni Go packages. No DB access; gated by the same gate.
		http.Handle("/schema/describe", obs.HTTPMiddleware("schema-describe", http.HandlerFunc(ss.handleDescribe)))
		obs.Logger.Info("schema endpoints mounted", "routes", "/schema/plan, /schema/apply, /schema/describe")
	}

	// /auth/{provider}/{login,callback} + /auth/connections: browser SSO.
	// The handler is the thin router: it lists the auth plugin's enabled
	// connections and starts/completes their flows (auth.oidc.begin/
	// complete), falling back to the legacy env providers only while the
	// plugin has no connection of that name. Mounted whenever
	// OAUTH_REDIRECT_BASE is set — even with no env provider, so
	// plugin-only connections work. These are the login path itself, so
	// they sit outside the auth middleware but inside observability. The
	// callback mints a JWT the rest of the server then accepts as a bearer
	// token. /auth/connections is unauthenticated and shares the email
	// routes' per-client rate limit below.
	oidc, oidcOK := newOIDCHandler(context.Background(), pool, issuer, obs.Logger, cfg, secrets.GoogleOAuthClientSecret)
	if oidcOK {
		// Identity resolution fans out to the auth plugin when it is
		// connected (auth.resolve), falling back to local findOrLink —
		// see resolveIdentity in oidc.go. Wired here because the engine
		// (and its plugin router) exists by this point.
		oidc.dispatch = eng.PluginRouter()
		http.Handle("GET /auth/{provider}/login", obs.HTTPMiddleware("oidc-login", http.HandlerFunc(oidc.login)))
		http.Handle("GET /auth/{provider}/callback", obs.HTTPMiddleware("oidc-callback", http.HandlerFunc(oidc.callback)))
		http.Handle("GET /auth/connections", obs.HTTPMiddleware("auth-connections",
			authIPRateLimit(authIPLimiter, http.HandlerFunc(oidc.connectionsHandler))))
		obs.Logger.Info("oidc sso mounted", "providers", oidc.providerNames())
	}

	// POST /auth/email/start|complete: passwordless email-OTP login.
	// Mounted unconditionally — the handlers answer 503 until the auth
	// plugin connects, so a plugin-less install gains no surface that
	// works. No OIDC provider need be configured: the email driver is
	// independent. Like the OIDC pair these are the login path itself,
	// so they sit outside the auth middleware but inside observability.
	// Brute force is bounded twice: plugin-side per address (attempt cap,
	// resend throttle, codes-per-hour and failures-per-day budget) and
	// here per client network (authIPRateLimit), which also caps how many
	// sends one client can trigger. Bodies are size-capped in the handlers.
	// Created with the plugin mounts above: /plugin/enroll shares it.
	emailAuth := &oidcHandler{
		providers: map[string]*auth.OIDCProvider{},
		issuer:    issuer,
		pool:      pool,
		log:       obs.Logger,
		dispatch:  eng.PluginRouter(),
	}
	http.Handle("POST /auth/email/start", obs.HTTPMiddleware("auth-email-start",
		authIPRateLimit(authIPLimiter, http.HandlerFunc(emailAuth.emailStart))))
	http.Handle("POST /auth/email/complete", obs.HTTPMiddleware("auth-email-complete",
		authIPRateLimit(authIPLimiter, http.HandlerFunc(emailAuth.emailComplete))))

	// /auth/sign/: the fresh sign-in a signed-in person completes before
	// signing something, ending in a single-use signing proof (signing.go).
	// Behind Middleware, which accepts no audience: a delegated, OAuth or app
	// token cannot start one. The begin step is opened by a browser that
	// holds no credential; its sealed ticket says who started the flow.
	signing := &signingHandler{store: pgSigningStore{db: pool}, issuer: issuer, dispatch: eng.PluginRouter(), auditDB: pool, log: obs.Logger, now: time.Now}
	http.Handle("POST /auth/sign/email/start", obs.HTTPMiddleware("auth-sign-email-start",
		authenticator.Middleware(authIPRateLimit(authIPLimiter, http.HandlerFunc(signing.emailStart)))))
	http.Handle("POST /auth/sign/email/complete", obs.HTTPMiddleware("auth-sign-email-complete",
		authenticator.Middleware(authIPRateLimit(authIPLimiter, http.HandlerFunc(signing.emailComplete)))))
	if oidcOK {
		signing.oidc, oidc.signing = oidc, signing
		http.Handle("POST /auth/sign/oidc/start", obs.HTTPMiddleware("auth-sign-oidc-start",
			authenticator.Middleware(authIPRateLimit(authIPLimiter, http.HandlerFunc(signing.oidcStart)))))
		http.Handle("GET /auth/sign/oidc/begin", obs.HTTPMiddleware("auth-sign-oidc-begin",
			authIPRateLimit(authIPLimiter, http.HandlerFunc(signing.oidcBegin))))
	}

	// POST|GET|PUT|PATCH|DELETE /scim/v2/*: IdP push provisioning (SCIM
	// 2.0, RFC 7643/7644). Authenticated like /query, then narrowed to
	// the connection's own service account (scim:<name>@localhost, minted
	// by `omni scim-token`): any other principal answers 403, so one
	// connection can never push another's users or groups. Bodies are
	// capped at 1 MiB and dispatched to the auth plugin's
	// auth.scim.request with the server's own identity and a 15 s budget;
	// with no plugin connected the route answers 503. SCIM semantics live
	// in the plugin — the server only translates the envelope.
	scimH := &scimHandler{pool: pool, dispatch: eng.PluginRouter()}
	http.Handle("/scim/v2/", obs.HTTPMiddleware("scim",
		authenticator.Middleware(authIPRateLimit(authIPLimiter, http.HandlerFunc(scimH.serve)))))

	// Self-service: a signed-in person lists, makes (keylimits.go) and revokes
	// their own API keys, or signs out everywhere (revocation.go).
	self := selfService{db: pool, log: obs.Logger}
	http.Handle("GET /auth/keys", obs.HTTPMiddleware("auth-keys",
		authenticator.Middleware(rateLimit(limiter, http.HandlerFunc(self.listKeys)))))
	http.Handle("POST /auth/keys", obs.HTTPMiddleware("auth-key-make",
		authenticator.Middleware(rateLimit(limiter, http.HandlerFunc(self.makeKey)))))
	http.Handle("DELETE /auth/keys/{id}", obs.HTTPMiddleware("auth-key-revoke",
		authenticator.Middleware(rateLimit(limiter, http.HandlerFunc(self.revokeKey)))))
	http.Handle("POST /auth/signout-everywhere", obs.HTTPMiddleware("auth-signout-everywhere",
		authenticator.Middleware(rateLimit(limiter, http.HandlerFunc(self.signOutEverywhere)))))

	// /plugin/<handler> proxies authenticated client calls to a
	// registered plugin over reverse-RPC. The auth chain mirrors
	// /query so the same API-key/JWT identity flows; EnrichIdentity
	// fills the email + group memberships the server vouches for, which
	// the plugin reads from the request envelope (never from the body).
	pluginShim := engine.NewPluginHTTPHandler(eng.PluginRouter())
	// auth.* resolves identities from a trusted body; only the server's
	// own login handlers (oidc.go) may dispatch it, never a client.
	pluginShim.ServerOnlyPrefixes = []string{"auth."}
	pluginShim.Own = ownPages(corePages)
	// Every caller needs invoke on handler:<name> through the engine,
	// human or plugin alike. The operator keeps working through the
	// invoke grants registration lays on system_admin.
	pluginShim.Authorize = func(ctx context.Context, action, resource string) error {
		u, ok := auth.UserFromContext(ctx)
		userID := ""
		if ok {
			userID = u.ID
		}
		allowed, err := permEngine.Authorize(ctx, permissions.Request{
			UserID:       userID,
			ResourceType: strings.ToLower(resource),
			Action:       strings.ToLower(action),
		})
		if err != nil {
			return err
		}
		if !allowed {
			// Record mode covers invoke grants as it covers tables: a
			// plugin's denial is observed and the call proceeds.
			if engine.ObservePluginDenial(ctx, auditCfg, strings.ToLower(resource), strings.ToLower(action)) {
				return nil
			}
			return fmt.Errorf("not authorized to invoke %s", strings.TrimPrefix(strings.ToLower(resource), "handler:"))
		}
		return nil
	}
	pluginShim.Timeouts = map[string]time.Duration{
		// review.ask runs a multi-round tool loop over the row, its shots,
		// and its frozen contract (plus a cloud fallback): minutes, not
		// seconds. The default 30s budget 504s it mid-thought — the Review
		// page's client waits up to 4 minutes, so the server must wait at
		// least that long.
		"review.ask": 5 * time.Minute,
		// Publishing a signed draft can take several pushes to the git
		// remote: merge the published pages in, write the signatures, then
		// publish. Stopping part way is safe to repeat, but reads as a
		// failure.
		"wiki.draft.publish": 2 * time.Minute,
		// A grounded answer is a search, a call to a model and, when the model's
		// reply cannot be read, a second one. The plugin gives up by itself
		// after 55 seconds.
		"search.answer": time.Minute,
		// The same for a wiki's pages, one call further out.
		"wiki.search.answer": 65 * time.Second,
		// These ask a model that reads several whole pages, twice when its first
		// answer cannot be used, or a long text.
		"wiki.plan_addition":     3 * time.Minute,
		"wiki.extract_additions": 2 * time.Minute,
		"wiki.check_coverage":    5 * time.Minute,
		"wiki.check_text":        2 * time.Minute,
		// A model rewrites up to some pages of text. The plugin gives up a
		// little sooner, and says why.
		"wiki.improve": 3 * time.Minute,
		// chat.openai.completions: a non-streamed completion waits for
		// the whole answer, so it gets a 10-minute budget. The other
		// chat.openai.* handlers keep the default.
		"chat.openai.completions": 10 * time.Minute,
	}
	pluginShim.EnrichQuota = func(ctx context.Context, userID string, groupIDs []string) (pluginproto.Quota, pluginproto.Quota, error) {
		return enrichQuota(ctx, pool, userID, groupIDs)
	}
	pluginShim.EnrichIdentity = func(ctx context.Context, base pluginproto.Identity) (pluginproto.Identity, error) {
		if base.UserID == "" {
			return base, nil
		}
		var email string
		if err := pool.QueryRow(ctx, `SELECT email FROM users WHERE id = $1`, base.UserID).Scan(&email); err == nil {
			base.Email = email
		}
		rows, err := pool.Query(ctx, callerGroupsSQL, base.UserID, callerGroupPaths(ctx))
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var gid string
				if rows.Scan(&gid) == nil {
					base.GroupIDs = append(base.GroupIDs, gid)
				}
			}
		}
		// The billing group rides the vouched identity so writers stamp
		// the same group the quota was measured on — never derived at
		// read time (membership moves). Empty = no billing group.
		base.BillingGroupID = resolveBillingGroupID(ctx, pool, base.UserID, base.GroupIDs)
		return base, nil
	}
	// Each relayed call from a person carries a delegated token for them,
	// so a handler that opts in (plugin.AsCaller) calls omni as its caller.
	pluginShim.Delegate = newDelegationMinter(versionLookup(pool), issuer)
	// A signing proof sent beside the call is checked and used up here; the
	// plugin sees only the sign-in it stands for.
	pluginShim.Redeem = signing.redeem
	http.Handle("/plugin/", obs.HTTPMiddleware("plugin",
		// A plugin acting for its caller may call another plugin as them.
		authenticator.MiddlewareFor(auth.DelegatedAudience)(pluginRateLimit(limiter, pluginShim))))

	// POST /mcp: omni's MCP endpoint (Streamable HTTP, see mcp.go) — the
	// five engine tools and the DSL reference. Authenticated like /query so
	// JWT and API-key identities flow the same way, behind the
	// per-user limiter rather than the query limiter: schema_apply can run
	// for seconds, which the query limiter's 30s hard timeout would cut.
	mcpTools := newMCPTools(eng, mcpSchema, cfg, func(ctx context.Context, fragment string) (string, *schemaFailure) {
		return readSchemaDSL(ctx, ddlPool, fragment)
	})
	mcpTools.publisher = webAppPublisher
	// Plugin-advertised tools ride the same endpoint: listed to callers the
	// invoke grant admits, relayed through the proxy's own Call. Engine tool
	// names are reserved so no plugin tool can shadow one.
	pluginRouter := eng.PluginRouter()
	var reserved []string
	for _, tl := range mcpTools.list() {
		reserved = append(reserved, tl.Name)
	}
	pluginRouter.SetReservedToolNames(reserved)
	mcpTools.plugins = &mcpPlugins{
		listed:     pluginRouter.Tools,
		owner:      registrations.PluginNameForIdentity,
		authorize:  pluginShim.Authorize,
		call:       pluginShim.Call,
		budget:     pluginShim.Budget,
		serverOnly: pluginShim.ServerOnlyPrefixes,
	}
	// /mcp alone accepts a token whose audience is the OAuth resource; every
	// other mount uses Middleware, which accepts none. With no public origin
	// the resource is empty and no audience token exists.
	oauthMeta := newOAuthMetadata(cfg.OAuthRedirectBase)
	mcpResource := ""
	if oauthMeta.origin != "" {
		mcpResource = oauthMeta.resource()
	}
	mcpChain := authenticator.MiddlewareFor(mcpResource)(pluginRateLimit(limiter, mcpHandler(mcpServer(mcpTools, mcpResources()))))
	// With a public origin configured omni is also the OAuth authorization
	// server for /mcp (oauth.go): discovery documents, and a 401 challenge
	// pointing a client at them. Both are unauthenticated. Sign-in is the
	// OIDC handler's, so without it nothing is advertised or mounted: the
	// authorize and continue routes would otherwise dereference a nil
	// handler on a public route.
	// appOAuthServer is the token endpoint an app host's /oauth/token
	// answers with (see apphost.go); nil when OAuth is not mounted.
	var appOAuthServer *oauthServer
	var ownGrants *grantsHandler // likewise, for the server's own page of access tokens
	if oauthMeta.origin != "" && !oidcOK {
		obs.Logger.Warn("OAuth authorization server not mounted: sign-in (OIDC) is unavailable", "origin", oauthMeta.origin)
	} else if oauthMeta.origin != "" {
		http.Handle("GET /.well-known/oauth-protected-resource", obs.HTTPMiddleware("oauth-resource-metadata", http.HandlerFunc(oauthMeta.protectedResource)))
		http.Handle("GET /.well-known/oauth-authorization-server", obs.HTTPMiddleware("oauth-server-metadata", http.HandlerFunc(oauthMeta.authorizationServer)))
		mcpChain = oauthMeta.challenge(mcpChain)
		// The OAuth server refuses to hand codes to omni's own hosts: an
		// app's client asks for its app's origin alone (see oauthflow.go),
		// self-registration never names an address on those hosts (see
		// oauthregister.go), and the login hand-off never reaches one
		// unless OAUTH_ALLOWED_REDIRECTS lists it (see oidc.go).
		appsDomain := strings.ToLower(strings.TrimSpace(cfg.AppsDomain))
		oauthSrv := &oauthServer{oauthMetadata: oauthMeta, store: pgOAuthStore{db: pool}, log: obs.Logger,
			oidc: oidc, authenticate: authenticator.Authenticate, issuer: issuer, userState: versionLookup(pool), auditDB: pool,
			appsDomain: appsDomain, appClientOrigin: appClientOriginLookup(pool, oauthMeta.origin, appsDomain),
			appClientGroup: appClientGroupLookup(pool, appsDomain)}
		appOAuthServer = oauthSrv
		http.Handle("GET /oauth/authorize", obs.HTTPMiddleware("oauth-authorize", http.HandlerFunc(oauthSrv.authorize)))
		http.Handle("GET /oauth/continue", obs.HTTPMiddleware("oauth-continue", http.HandlerFunc(oauthSrv.continueFlow)))
		http.Handle("POST /oauth/continue", obs.HTTPMiddleware("oauth-continue", http.HandlerFunc(oauthSrv.continueFlow)))
		// The token endpoint is not under authIPRateLimit: codes and refresh
		// tokens are 256-bit, so there is nothing to guess, and every client
		// behind one NAT refreshes hourly.
		http.Handle("POST /oauth/token", obs.HTTPMiddleware("oauth-token", http.HandlerFunc(oauthSrv.token)))
		grants := grantsHandler{oauthSrv}
		ownGrants = &grants
		http.Handle("GET /oauth/grants", obs.HTTPMiddleware("oauth-grants",
			authenticator.Middleware(rateLimit(limiter, http.HandlerFunc(grants.list)))))
		http.Handle("DELETE /oauth/grants/{id}", obs.HTTPMiddleware("oauth-grant-revoke",
			authenticator.Middleware(rateLimit(limiter, http.HandlerFunc(grants.revoke)))))
		http.Handle("POST /oauth/register", obs.HTTPMiddleware("oauth-register",
			authIPRateLimit(authIPLimiter, http.HandlerFunc(oauthSrv.registerClient))))
	}
	http.Handle("/mcp", obs.HTTPMiddleware("mcp", mcpChain))

	// The server's own pages (own_pages.go), filled by what the endpoints above do.
	maps.Copy(pluginShim.Own, keysPage{keys: self, grants: ownGrants, may: pluginShim.Authorize}.handlers())
	maps.Copy(pluginShim.Own, serverPages{db: pool, log: logTail, plugins: registrations, kill: eng.KillPlugin, call: pluginShim.Call, closed: pluginShim.ServerOnlyPrefixes}.handlers())
	if err := grantOwnHandlers(context.Background(), pool, pluginShim.Own); err != nil {
		obs.Logger.Warn("own pages: grant system_admin their handlers", "err", err)
	}

	// /v1/chat/completions + /v1/models: the OpenAI-compatible chat bridge
	// (see chatbridge.go), relayed to the chat plugin through pluginShim.
	// Authenticated like /query so the same API-key/JWT identity flows,
	// but deliberately outside the query rate limiter: a completion runs
	// for minutes, and the limiter charges a request's whole duration
	// with a 30s hard timeout — meaningless here.
	http.Handle("/v1/chat/completions", obs.HTTPMiddleware("chat",
		authenticator.Middleware(chatBridgeHandler(chatBridgeFrom(pluginShim)))))
	http.Handle("/v1/models", obs.HTTPMiddleware("chat-models",
		authenticator.Middleware(chatModelsHandler(chatBridgeFrom(pluginShim)))))

	// Dev-only: serve any LocalStorage-backed file blocks. Each handler
	// already verifies the HMAC signature on its presigned URLs, so it
	// is mounted outside the auth middleware. Remote adapters
	// (Backblaze, S3) register nothing here — their bytes go directly
	// between client and storage.
	for prefix, h := range eng.LocalFileHandlers() {
		http.Handle(prefix+"/", h)
		obs.Logger.Info("mounted local file storage", "prefix", prefix)
	}

	// Federated Drive downloads (drive byte-mode file blocks). These
	// handlers spend the server-held service-account token, so unlike the
	// self-verifying local handlers above they mount BEHIND the same auth
	// chain as /query — federation means one omni identity in, backend
	// credential applied server-side, no Google login or token in URLs.
	for prefix, h := range eng.DriveFileHandlers() {
		http.Handle(prefix+"/", obs.HTTPMiddleware("drive-bytes",
			authenticator.Middleware(h)))
		obs.Logger.Info("mounted drive federated downloads", "prefix", prefix)
	}

	// Static web app — "/" serves the root group's app: the live
	// published directory (OMNI_APPS_DIR/<version_id>) once a publish has
	// flipped the live pointer (see apps.go), the OMNI_WEBAPP_DIR directory
	// (the TinyGo-compiled garnish designer: index.html + .wasm +
	// wasm_exec.js) until then. Mounted last and on the least specific
	// pattern, so every API route above still wins; only paths no API
	// route claimed fall through to the app. Reached at app.codega.io
	// (covered by the same wildcard TLS cert as the apex).
	//
	// Nothing is mounted at "/" when there is nothing to serve it: no
	// OMNI_WEBAPP_DIR directory and publishing disabled (empty
	// OMNI_APPS_DIR) — as before the publish plane existed. A
	// non-directory OMNI_WEBAPP_DIR counts as unset. With publishing
	// enabled the catch-all is mounted even before a version goes live:
	// the boot restore and a runtime publish flip the pointer.
	webappDir := cfg.WebappDir
	if webappDir != "" {
		if info, statErr := os.Stat(webappDir); statErr != nil || !info.IsDir() {
			obs.Logger.Warn("OMNI_WEBAPP_DIR set but not a directory; web app not served", "dir", cfg.WebappDir)
			webappDir = ""
		}
	}
	if webappDir != "" || cfg.AppsDir != "" {
		http.Handle("/", obs.HTTPMiddleware("webapp",
			mainAppHandler(rootLive, webappDir, cfg.OAuthRedirectBase, eng.StorageOrigins)))
		obs.Logger.Info("web app catch-all mounted", "fallback_dir", webappDir, "live_dir", cfg.AppsDir)
	}

	// Boot restore runs in the background: the live-pointer lookup and,
	// when the live version's directory is missing under OMNI_APPS_DIR,
	// the re-fetch of its files from storage must never delay the
	// listeners. Until it finishes, "/" serves the OMNI_WEBAPP_DIR
	// fallback (or 404s when there is none); a failed restore is logged
	// with the version id and retried on the next boot (see apps.go).
	go func() {
		restoreLiveApp(context.Background(), pool, rootLive, cfg.AppsDir, appStore, obs.Logger,
			appHostRegistry, cfg.OAuthRedirectBase)
		webAppPublisher.cleanupLoop(context.Background())
	}()

	// Optional TLS listener — when TLS_CERT_FILE, TLS_KEY_FILE, and HTTPS_PORT are
	// all set, a second listener handles external HTTPS traffic. The plain-HTTP
	// listener on PORT stays up for internal plugin connections (same host, no cert).
	certFile := cfg.TLSCertFile
	keyFile := cfg.TLSKeyFile
	httpsPort := cfg.HTTPSPort
	// Both listeners bound the request-header read: a peer that opens a
	// connection and trickles headers (slowloris) holds it for ten
	// seconds, not forever. No other server-wide timeout — a WebSocket is
	// hijacked past these, and the query path has its own 30s budget in
	// the rate limiter.
	newServer := func(addr string, handler http.Handler) *http.Server {
		return &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	}
	// Both listeners get one handler that looks at the request's host
	// first: a host that is the app host of a published group app is
	// served by that app's handler, and every other host — the main host
	// included — is served by the existing mux exactly as before (see
	// apphost.go). With OMNI_APPS_DOMAIN empty nothing is registered and
	// every request goes to the mux.
	appRouter := &appHostRouter{
		hosts: appHostRegistry,
		mux:   http.DefaultServeMux,
		build: func(route appRoute) http.Handler {
			return appHostHandler(route, appHostDeps{
				eng:             eng,
				limiter:         limiter,
				authenticator:   authenticator,
				oauth:           appOAuthServer,
				obs:             obs,
				live:            rootLive,
				publicOrigin:    cfg.OAuthRedirectBase,
				queryReplyLimit: cfg.QueryReplyLimit,
				log:             obs.Logger,
			})
		},
	}
	if certFile != "" && keyFile != "" && httpsPort != "" {
		obs.Logger.Info("HTTPS listener starting", "port", httpsPort)
		go func() {
			log.Fatal(newServer(":"+httpsPort, hstsHandler(appRouter)).ListenAndServeTLS(certFile, keyFile))
		}()
	}

	obs.Logger.Info("server starting",
		"bind", cfg.BindAddr, "port", port, "query", "/query",
		"subscriptions", "/subscriptions", "metrics", "/metrics",
		"schema_dir", schemaDir)
	log.Fatal(newServer(cfg.BindAddr+":"+port, appRouter).ListenAndServe())
}

// hstsMaxAge is the Strict-Transport-Security lifetime the HTTPS listener
// advertises: browsers that reached us over TLS keep using HTTPS for a
// year. No includeSubDomains, no preload — the owner decides those per
// domain. The loopback plain-HTTP listener (nil handler above) never sends
// it: HSTS over cleartext is ignored by browsers and would only confuse.
const hstsMaxAge = "max-age=31536000"

// hstsHandler wraps the HTTPS listener's handler and stamps
// Strict-Transport-Security on every response it serves.
func hstsHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Strict-Transport-Security", hstsMaxAge)
		next.ServeHTTP(w, r)
	})
}

// extractAllowDestructive reports whether args contain exactly
// "--allow-destructive". Only called in server mode (after
// subcommand dispatch), so a subcommand's own flags are never
// affected. Pure for tests.
func extractAllowDestructive(args []string) bool {
	for _, a := range args {
		if a == "--allow-destructive" {
			return true
		}
	}
	return false
}

// resolvePermissionsSQL is the ltree-walking rule query the
// permissions engine uses to find every rule that applies to a
// (user, resource, action) tuple. With a target path ($4), only grants
// held in that group or an ancestor apply, plus grants held in the root
// "system" group, which reach every tree (top-level groups included).
// The trailing role and group columns let POST /access/explain name
// the membership each rule came through; the engine ignores them.
const resolvePermissionsSQL = `
SELECT
  rp.effect,
  rp.conditions,
  nlevel(mg.path)::integer AS depth,
  gr.id::text AS role_id,
  gr.name AS role_name,
  mg.id::text AS group_id,
  mg.path::text AS group_path
FROM memberships m
JOIN grouproles gr      ON gr.id = m.group_role_id
JOIN groups mg          ON mg.id = m.group_id
JOIN rolepermissions rp ON rp.group_role_id = gr.id
WHERE m.user_id = $1
  AND rp.resource = $2
  AND rp.action = $3
  AND ($4::text = '' OR mg.path @> $4::ltree OR mg.path = 'system'::ltree
       OR ($4::text <> '' AND EXISTS (
             SELECT 1 FROM groups pg
             JOIN groups org ON org.id = pg.org_id
             WHERE pg.owner_user_id = $1::uuid
               AND pg.kind = 'personal'
               AND pg.path @> $4::ltree
               AND org.path @> mg.path)))
ORDER BY depth DESC
`

// resolveRoleHoldersSQL is the membership query behind the ticket-move
// roles rule: the caller's memberships whose group is the target group,
// an ancestor of it, or the root system group (the same reach rule
// resolvePermissionsSQL uses), joined to GroupRoles on name = ANY(names).
// Only the held names come back (DISTINCT); the hook decides admission.
// Unlike the permissions query there is no "no target" form: a role is
// always held somewhere in particular.
const resolveRoleHoldersSQL = `
SELECT DISTINCT gr.name
FROM memberships m
JOIN grouproles gr ON gr.id = m.group_role_id
JOIN groups mg     ON mg.id = m.group_id
WHERE m.user_id = $1
  AND gr.name = ANY($2::text[])
  AND (mg.path @> $3::ltree OR mg.path = 'system'::ltree OR EXISTS (
        SELECT 1 FROM groups pg
        JOIN groups org ON org.id = pg.org_id
        WHERE pg.owner_user_id = $1::uuid
          AND pg.kind = 'personal'
          AND pg.path @> $3::ltree
          AND org.path @> mg.path))
`

// resolveRoleHolders returns the RoleHolderFunc the ticket-move hook
// calls to check a transition edge's named roles: which of names the
// user holds with reach to groupPath. An unauthenticated caller (empty
// user ID) holds nothing by definition — the uuid comparison would
// otherwise fail noisily instead of denying cleanly — as does an empty
// name list. An empty group path holds nothing too (fail closed): the
// hook always resolves the ticket's group before asking.
func resolveRoleHolders(pool *pgxpool.Pool) engine.RoleHolderFunc {
	return func(ctx context.Context, userID string, names []string, groupPath string) ([]string, error) {
		if userID == "" || len(names) == 0 || groupPath == "" {
			return nil, nil
		}
		rows, err := pool.Query(ctx, resolveRoleHoldersSQL, userID, names, groupPath)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var held []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return nil, err
			}
			held = append(held, name)
		}
		return held, rows.Err()
	}
}

// resolvePermissions returns the RuleResolver the permissions engine
// uses to load rules from Postgres.
func resolvePermissions(pool *pgxpool.Pool) permissions.RuleResolver {
	return func(ctx context.Context, query permissions.Query) ([]permissions.Rule, error) {
		// An unauthenticated caller carries user ID "". Passing it to
		// Postgres fails with invalid input syntax for type uuid (SQLSTATE
		// 22P02) instead of denying cleanly, and an anonymous caller has no
		// memberships by definition — so resolve to no rules (default deny)
		// without touching the database.
		if query.UserID == "" {
			return nil, nil
		}
		rows, err := pool.Query(ctx, resolvePermissionsSQL,
			query.UserID, query.ResourceType, query.Action, query.TargetPath)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var rules []permissions.Rule
		for rows.Next() {
			var (
				effect     string
				conditions []byte
				depth      int32
				roleID     string
				roleName   string
				groupID    string
				groupPath  string
			)
			if err := rows.Scan(&effect, &conditions, &depth, &roleID, &roleName, &groupID, &groupPath); err != nil {
				return nil, err
			}
			// roleID, roleName, groupID and groupPath are scanned for
			// column alignment only: POST /access/explain reads them
			// from the same query; the engine ignores them.
			rules = append(rules, permissions.Rule{
				Effect:     permissions.Effect(effect),
				Conditions: json.RawMessage(conditions),
				Depth:      int(depth),
			})
		}
		return rules, rows.Err()
	}
}
