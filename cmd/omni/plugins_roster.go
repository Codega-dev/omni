package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pluginRow is one installable plugin row — the declarative answer to
// "what plugins should this install run?" that `omni provision`
// converges toward and the dev supervisor starts. It is a read of the
// merged plugins row, not its own table: desired state
// (enabled switch, install facts) and observed state (connection,
// handlers, health) share one row per plugin name, so the two can never
// disagree the way the old split roster did.
type pluginRow struct {
	ID       string `json:"id,omitempty"`       // registration row uuid (empty until first announced)
	Name     string `json:"name"`               // stable short id ("git", "search"); also the SoH key
	Package  string `json:"package"`            // rpm package the provisioner installs ("omni-git-plugin")
	Unit     string `json:"unit"`               // systemd unit the provisioner enables
	Version  string `json:"version,omitempty"`  // pinned package version; "" tracks the repo's latest
	Enabled  bool   `json:"enabled"`            // operator switch; desiredPlugins sets it true (it only returns enabled rows)
	Approved string `json:"approved,omitempty"` // trust verdict; the supervisor and provision converge only approved rows
}

// defaultPlugins seeds an *empty* install set on first boot — the set a
// brand-new tenant with no backup comes up with. A restored tenant
// already carries its rows in the dump, so the seed's ON CONFLICT DO
// NOTHING never fires there.
//
// This list is the baseline only. A plugin does NOT need an entry here
// to be installable: a plugin package ships a roster drop-in (see
// loadPluginDropIns) and the server picks it up on the next boot. Don't
// add new plugins here — ship the drop-in with the package instead.
// Search is not here: it is the heaviest plugin by far and usually runs on
// another machine, beside what it indexes.
var defaultPlugins = []pluginRow{
	{Name: "git", Package: "omni-git-plugin", Unit: "omni-git-plugin.service"},
	{Name: "wiki", Package: "omni-wiki-plugin", Unit: "omni-wiki-plugin.service"},
}

// seedDefaultPlugins inserts one disconnected row per baseline plugin.
// ON CONFLICT DO NOTHING: seeds never touch an existing row - enabled
// stays the operator's, package/unit stay the drop-in's, and a rejected
// verdict stays rejected. Under the packaged trust policy the insert
// carries approved (installing the baseline IS the trust decision) and
// trustOnInstall promotes a row an earlier registration left pending;
// under manual every row lands pending for an administrator.
func seedDefaultPlugins(ctx context.Context, pool rosterExecer, trust string) error {
	for _, p := range defaultPlugins {
		var err error
		if trust == "packaged" {
			_, err = pool.Exec(ctx,
				`INSERT INTO plugins (name, package, unit, connected, approved)
			 VALUES ($1, $2, $3, false, $4)
			 ON CONFLICT (name) DO NOTHING`,
				p.Name, p.Package, p.Unit, "approved")
		} else {
			_, err = pool.Exec(ctx,
				`INSERT INTO plugins (name, package, unit, connected, approved)
			 VALUES ($1, $2, $3, false, 'pending')
			 ON CONFLICT (name) DO NOTHING`,
				p.Name, p.Package, p.Unit)
		}
		if err != nil {
			return err
		}
		if err := trustOnInstall(ctx, pool, p.Name, trust); err != nil {
			return err
		}
	}
	return nil
}

// grandfatherPluginApprovals flips pre-gate rows to approved exactly
// once. ADD COLUMN backfills the new verdict column with its pending
// default, but rows that predate the trust gate were installed under
// the old model where installation WAS the approval — leaving them
// pending would dark the whole running fleet on upgrade.
//
// The NOT EXISTS guard makes it one-shot: it fires only while no row
// carries a verdict yet. Fresh databases (no rows) no-op; later boots
// see approved rows and skip, so genuinely-pending registrations are
// never swept up. Callers run it after the self-migrate that adds the
// column and BEFORE the seeds/drop-ins below, so seeded pending rows
// are never in the table when it fires.
//
// Deployments whose schema predates the column (SCHEMA_AUTO_MIGRATE=off
// without a manual apply) skip silently via the column probe.
func grandfatherPluginApprovals(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger) error {
	var hasColumn bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT FROM information_schema.columns
		  WHERE table_schema = 'public' AND table_name = 'plugins' AND column_name = 'approved')`,
	).Scan(&hasColumn); err != nil {
		return err
	}
	if !hasColumn {
		return nil
	}
	tag, err := pool.Exec(ctx, `
		UPDATE plugins SET approved = 'approved'
		 WHERE approved = 'pending'
		   AND NOT EXISTS (SELECT 1 FROM plugins WHERE approved IN ('approved', 'rejected'))`)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		log.Info("plugin trust gate: grandfathered pre-gate rows to approved", "rows", tag.RowsAffected())
	}
	return nil
}

// trustOnInstall is the single statement that grants install-time trust,
// and records it. The baseline seed, every roster drop-in and checkout
// discovery call it, so all three trust an installed plugin the same way:
// under the packaged policy the named row is approved and marked
// Plugins.packaged. A row a dev run or an early registration created
// pending before the package landed is approved by the drop-in on the
// next boot, which is what installing it means; an already-approved row
// that is not yet marked gains the mark. A rejected row is an operator
// decision and is untouched: it stays rejected and is not marked. Under
// manual (or any unknown value — fail closed) it approves and marks
// nothing and issues no statement. Registration-only rows are never
// passed here, so they are never approved or marked by policy under
// either value.
//
// Plugins.packaged is what the schema gate reads to exempt a plugin's
// fragment from the table-prefix rule (rule 5), so the gate never
// re-derives trust.
func trustOnInstall(ctx context.Context, pool rosterExecer, name, trust string) error {
	if trust != "packaged" {
		return nil
	}
	_, err := pool.Exec(ctx,
		`UPDATE plugins SET approved = 'approved', packaged = true WHERE name = $1 AND (approved = 'pending' OR (approved = 'approved' AND NOT packaged))`,
		name)
	return err
}

// pluginDropInDir is where plugin packages declare themselves. A plugin RPM
// installs one JSON file named for the plugin — the same {name, package, unit}
// shape as a roster row — and the server upserts it on boot. That is what makes
// a plugin RPM self-contained: installing it no longer requires editing a list
// compiled into the server.
//
// A file, not an HTTP call from %post: an RPM installs when the server may well
// not be running (a fresh VM, a restore, an offline image), so the package puts
// the declaration on disk and the running server converges it — the same split
// the schema pipeline uses.
const pluginDropInDir = "/usr/share/omni/plugins.d"

// rosterExecer is the slice of pgxpool.Pool the roster writers need; tests
// substitute a recorder. Same shape and rationale as registrationDB.
type rosterExecer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// loadPluginDropIns upserts every plugin declaration in dir into the
// merged rows.
//
// package and unit are facts the package owns, so an upgrade that renames a
// unit takes effect; enabled and desired_version are operator decisions,
// so an existing row keeps them. Under the packaged trust policy the
// insert carries approved and the conflict clause promotes a still-pending
// row (a rejected row is an operator decision and stays rejected);
// trustOnInstall then promotes the same way as its own statement, so a
// row an earlier registration left pending is approved when its drop-in
// lands. Under manual the upsert lands pending and trustOnInstall is a
// no-op. A missing directory is not an error — a
// dev box has no installed plugin RPMs, and the installable set is simply
// whatever else put rows there.
//
// Timing note: on a first boot the provisioner installs plugin RPMs AFTER the
// server is up, so their drop-ins land too late for this scan and are picked up
// on the next boot. That is why provisioning a brand-new box still installs its
// baseline plugins directly; steady state converges from the rows.
func loadPluginDropIns(ctx context.Context, pool rosterExecer, dir string, log *slog.Logger, trust string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			log.Warn("plugin drop-in: read", "file", path, "err", err)
			continue
		}
		var p pluginRow
		if err := json.Unmarshal(raw, &p); err != nil {
			log.Warn("plugin drop-in: parse", "file", path, "err", err)
			continue
		}
		if p.Name == "" || p.Package == "" || p.Unit == "" {
			log.Warn("plugin drop-in: needs name, package and unit", "file", path)
			continue
		}
		var upsertErr error
		if trust == "packaged" {
			_, upsertErr = pool.Exec(ctx,
				`INSERT INTO plugins (name, package, unit, connected, approved) VALUES ($1, $2, $3, false, $4)
			 ON CONFLICT (name) DO UPDATE SET
			     package = EXCLUDED.package,
			     unit    = EXCLUDED.unit,
			     approved = CASE WHEN plugins.approved = 'pending' THEN EXCLUDED.approved ELSE plugins.approved END`,
				p.Name, p.Package, p.Unit, "approved")
		} else {
			_, upsertErr = pool.Exec(ctx,
				`INSERT INTO plugins (name, package, unit, connected, approved) VALUES ($1, $2, $3, false, 'pending')
			 ON CONFLICT (name) DO UPDATE SET
			     package = EXCLUDED.package,
			     unit    = EXCLUDED.unit`,
				p.Name, p.Package, p.Unit)
		}
		if upsertErr != nil {
			log.Warn("plugin drop-in: upsert", "plugin", p.Name, "err", err)
			continue
		}
		if err := trustOnInstall(ctx, pool, p.Name, trust); err != nil {
			log.Warn("plugin drop-in: trust", "plugin", p.Name, "err", err)
			continue
		}
		log.Info("plugin drop-in applied", "plugin", p.Name, "package", p.Package, "unit", p.Unit)
	}
	return nil
}

// pluginShouldRun is the one verdict predicate: a roster row may be
// started when it is enabled and not rejected. Pending counts as
// runnable — a pending plugin is started and registers dark so the
// administrator sees its announcement (handlers, schema proposal,
// permissions manifest) before approving it. Rejected never runs.
// Stopping a disabled plugin where a supervisor exists is still worth
// doing (an idle plugin holds real RSS), but the stop is a courtesy —
// the server's dark registration is what makes disable true.
func pluginShouldRun(p pluginRow) bool {
	return p.Enabled && p.Approved != "rejected"
}

// selectPluginRows reads installable rows under one WHERE clause for
// the desired (?full=0) and convergence (?full=1) views. legacyWhere is
// the same clause without the approved predicate, for deployments whose
// schema predates the trust-gate column (SCHEMA_AUTO_MIGRATE=off
// without a manual apply): they fall back to the legacy shape with
// every row reading approved — the same fail-open the registration
// store's probe gives the WS path.
func selectPluginRows(ctx context.Context, pool *pgxpool.Pool, where, legacyWhere string) ([]pluginRow, error) {
	rows, err := pool.Query(ctx,
		`SELECT id::text, name, COALESCE(package, ''), COALESCE(unit, ''), COALESCE(desired_version, ''), enabled, COALESCE(approved, 'pending')
		   FROM plugins WHERE `+where+` ORDER BY name`)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42703" {
			return selectPluginRowsLegacy(ctx, pool, legacyWhere)
		}
		return nil, err
	}
	defer rows.Close()
	var out []pluginRow
	for rows.Next() {
		var p pluginRow
		if err := rows.Scan(&p.ID, &p.Name, &p.Package, &p.Unit, &p.Version, &p.Enabled, &p.Approved); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// selectPluginRowsLegacy is the pre-trust-gate shape: no verdict
// column, every row approved.
func selectPluginRowsLegacy(ctx context.Context, pool *pgxpool.Pool, where string) ([]pluginRow, error) {
	rows, err := pool.Query(ctx,
		`SELECT id::text, name, COALESCE(package, ''), COALESCE(unit, ''), COALESCE(desired_version, ''), enabled
		   FROM plugins WHERE `+where+` ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pluginRow
	for rows.Next() {
		var p pluginRow
		if err := rows.Scan(&p.ID, &p.Name, &p.Package, &p.Unit, &p.Version, &p.Enabled); err != nil {
			return nil, err
		}
		p.Approved = "approved"
		out = append(out, p)
	}
	return out, rows.Err()
}

func desiredPlugins(ctx context.Context, pool *pgxpool.Pool) ([]pluginRow, error) {
	return selectPluginRows(ctx, pool,
		`enabled AND approved = 'approved' AND package IS NOT NULL AND unit IS NOT NULL`,
		`enabled AND package IS NOT NULL AND unit IS NOT NULL`)
}

// allPluginRows reads the installable set with switch states for the
// converge path: every merged row carrying install facts. Externally
// managed plugins (no package/unit) are never converged — they report,
// nothing drives them. desiredPlugins stays the enabled-only view the
// installer consumes.
func allPluginRows(ctx context.Context, pool *pgxpool.Pool) ([]pluginRow, error) {
	const where = `package IS NOT NULL AND unit IS NOT NULL`
	return selectPluginRows(ctx, pool, where, where)
}

// everyPluginRow reads every merged row with switch states for the dev
// supervisor: install-facts rows and bare checkout-discovered rows
// alike (no package, no unit). The supervisor's runnable predicate
// decides which of them must have a live child.
func everyPluginRow(ctx context.Context, pool *pgxpool.Pool) ([]pluginRow, error) {
	const where = `true`
	return selectPluginRows(ctx, pool, where, where)
}

// pluginsDesiredHandler serves the installable plugin set as JSON to
// localhost only. `omni provision` runs as root and so cannot peer-auth
// to Postgres as omni-app; it fetches the set here once the server is
// healthy, then does the privileged install itself. No auth beyond the
// loopback check — the same trust model as /plugin/bootstrap. ?full=1
// returns disabled rows too (with their switch states) for convergence;
// the default stays the enabled-only view the installer consumes.
func pluginsDesiredHandler(pool *pgxpool.Pool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		host, _, err := net.SplitHostPort(req.RemoteAddr)
		if err != nil || (host != "127.0.0.1" && host != "::1") {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		var plugins []pluginRow
		if req.URL.Query().Get("full") != "" {
			plugins, err = allPluginRows(req.Context(), pool)
		} else {
			plugins, err = desiredPlugins(req.Context(), pool)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(plugins)
	})
}
