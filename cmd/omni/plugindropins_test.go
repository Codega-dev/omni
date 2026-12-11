package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// legacySeedStmt and legacyDropInStmt are the pre-policy roster
// statements, byte for byte: under the manual policy the seed and the
// drop-in upsert must be identical to these (every row lands pending,
// no trust statement follows).
const (
	legacySeedStmt = "INSERT INTO plugins (name, package, unit, connected, approved)\n" +
		"\t\t\t VALUES ($1, $2, $3, false, 'pending')\n" +
		"\t\t\t ON CONFLICT (name) DO NOTHING"
	legacyDropInStmt = "INSERT INTO plugins (name, package, unit, connected, approved) VALUES ($1, $2, $3, false, 'pending')\n" +
		"\t\t\t ON CONFLICT (name) DO UPDATE SET\n" +
		"\t\t\t     package = EXCLUDED.package,\n" +
		"\t\t\t     unit    = EXCLUDED.unit"
)

// trustPromoteStmt is trustOnInstall's statement under the packaged
// policy: the named row, pending or approved-but-unmarked, becomes
// approved and Plugins.packaged; a rejected row is untouched.
const trustPromoteStmt = `UPDATE plugins SET approved = 'approved', packaged = true WHERE name = $1 AND (approved = 'pending' OR (approved = 'approved' AND NOT packaged))`

// execRecorder captures roster writes without a database.
type execRecorder struct {
	stmts []string
	args  [][]any
}

func (r *execRecorder) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	r.stmts = append(r.stmts, sql)
	r.args = append(r.args, args)
	return pgconn.CommandTag{}, nil
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func writeDropIn(t *testing.T, dir, file string, body any) {
	t.Helper()
	var raw []byte
	switch v := body.(type) {
	case string:
		raw = []byte(v)
	default:
		var err error
		if raw, err = json.Marshal(v); err != nil {
			t.Fatalf("marshal %s: %v", file, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, file), raw, 0o644); err != nil {
		t.Fatalf("write %s: %v", file, err)
	}
}

// TestLoadPluginDropIns_UpsertsValidFiles is the core of the packaging
// story: a plugin package drops one JSON file and the roster gains a row,
// with no list compiled into the server.
func TestLoadPluginDropIns_UpsertsValidFiles(t *testing.T) {
	dir := t.TempDir()
	writeDropIn(t, dir, "git.json", pluginRow{Name: "git", Package: "omni-git-plugin", Unit: "omni-git-plugin.service"})
	writeDropIn(t, dir, "wiki.json", pluginRow{Name: "wiki", Package: "omni-wiki-plugin", Unit: "omni-wiki-plugin.service"})

	db := &execRecorder{}
	if err := loadPluginDropIns(context.Background(), db, dir, quietLogger(), "manual"); err != nil {
		t.Fatalf("loadPluginDropIns: %v", err)
	}
	if len(db.stmts) != 2 {
		t.Fatalf("wrote %d statements, want 2", len(db.stmts))
	}
	for i, stmt := range db.stmts {
		if !strings.Contains(stmt, "INSERT INTO plugins") {
			t.Errorf("statement %d is not a merged-row upsert: %s", i, stmt)
		}
		// enabled and desired_version are the operator's; a drop-in must not touch them.
		if strings.Contains(stmt, "enabled") || strings.Contains(stmt, "desired_version") {
			t.Errorf("statement %d overwrites an operator field: %s", i, stmt)
		}
	}
	names := []string{db.args[0][0].(string), db.args[1][0].(string)}
	if names[0] != "git" || names[1] != "wiki" {
		t.Errorf("upserted %v, want [git wiki] in directory order", names)
	}
}

// TestLoadPluginDropIns_SkipsBadFiles: one unreadable or incomplete file
// must not stop the plugins either side of it from landing. A drop-in dir
// is assembled by whatever packages happen to be installed, so it is never
// all-or-nothing.
func TestLoadPluginDropIns_SkipsBadFiles(t *testing.T) {
	dir := t.TempDir()
	writeDropIn(t, dir, "aaa-broken.json", "{not json")
	writeDropIn(t, dir, "bbb-partial.json", pluginRow{Name: "partial"}) // no package/unit
	writeDropIn(t, dir, "ccc-good.json", pluginRow{Name: "search", Package: "omni-search-plugin", Unit: "omni-search-plugin.service"})
	writeDropIn(t, dir, "ddd-ignored.txt", "not a drop-in")

	db := &execRecorder{}
	if err := loadPluginDropIns(context.Background(), db, dir, quietLogger(), "manual"); err != nil {
		t.Fatalf("loadPluginDropIns: %v", err)
	}
	if len(db.stmts) != 1 {
		t.Fatalf("wrote %d statements, want 1 (only the valid drop-in)", len(db.stmts))
	}
	if got := db.args[0][0].(string); got != "search" {
		t.Errorf("upserted %q, want search", got)
	}
}

// TestLoadPluginDropIns_MissingDir: a dev box has no installed plugin RPMs
// and so no drop-in directory. That is the ordinary case, not an error.
func TestLoadPluginDropIns_MissingDir(t *testing.T) {
	db := &execRecorder{}
	err := loadPluginDropIns(context.Background(), db, filepath.Join(t.TempDir(), "absent"), quietLogger(), "manual")
	if err != nil {
		t.Fatalf("missing drop-in dir returned %v, want nil", err)
	}
	if len(db.stmts) != 0 {
		t.Errorf("wrote %d statements for a missing dir, want 0", len(db.stmts))
	}
}

// TestLoadPluginDropIns_ManualIsLegacy: under the manual policy the
// upsert is byte-identical to the pre-policy statement — the row lands
// pending for an administrator and no trust statement follows.
func TestLoadPluginDropIns_ManualIsLegacy(t *testing.T) {
	dir := t.TempDir()
	writeDropIn(t, dir, "git.json", pluginRow{Name: "git", Package: "omni-git-plugin", Unit: "omni-git-plugin.service"})

	db := &execRecorder{}
	if err := loadPluginDropIns(context.Background(), db, dir, quietLogger(), "manual"); err != nil {
		t.Fatalf("loadPluginDropIns: %v", err)
	}
	if len(db.stmts) != 1 {
		t.Fatalf("wrote %d statements, want 1 (no trust promotion under manual)", len(db.stmts))
	}
	if db.stmts[0] != legacyDropInStmt {
		t.Errorf("manual upsert differs from the legacy statement:\n got: %q\nwant: %q", db.stmts[0], legacyDropInStmt)
	}
	if len(db.args[0]) != 3 {
		t.Errorf("manual upsert carries %d args, want 3 (no approved argument)", len(db.args[0]))
	}
}

// TestLoadPluginDropIns_PackagedTrustsOnInstall: under the packaged
// policy the insert carries approved, the conflict clause promotes a
// still-pending row (and only such a row), and trustOnInstall follows
// as its own statement. Operator fields stay untouched.
func TestLoadPluginDropIns_PackagedTrustsOnInstall(t *testing.T) {
	dir := t.TempDir()
	writeDropIn(t, dir, "git.json", pluginRow{Name: "git", Package: "omni-git-plugin", Unit: "omni-git-plugin.service"})

	db := &execRecorder{}
	if err := loadPluginDropIns(context.Background(), db, dir, quietLogger(), "packaged"); err != nil {
		t.Fatalf("loadPluginDropIns: %v", err)
	}
	if len(db.stmts) != 2 {
		t.Fatalf("wrote %d statements, want 2 (upsert + trust promotion)", len(db.stmts))
	}
	upsert := db.stmts[0]
	if !strings.Contains(upsert, "VALUES ($1, $2, $3, false, $4)") {
		t.Errorf("packaged insert does not carry approved as an argument: %s", upsert)
	}
	if args := db.args[0]; len(args) != 4 || args[3] != "approved" {
		t.Errorf("packaged insert args = %v, want approved fourth", args)
	}
	if !strings.Contains(upsert, "approved = CASE WHEN plugins.approved = 'pending'") {
		t.Errorf("packaged conflict clause does not promote only pending rows: %s", upsert)
	}
	if strings.Contains(upsert, "enabled") || strings.Contains(upsert, "desired_version") {
		t.Errorf("packaged upsert overwrites an operator field: %s", upsert)
	}
	if db.stmts[1] != trustPromoteStmt {
		t.Errorf("trust statement = %q, want %q", db.stmts[1], trustPromoteStmt)
	}
	if args := db.args[1]; len(args) != 1 || args[0] != "git" {
		t.Errorf("trust args = %v, want [git]", args)
	}
}

// TestSeedDefaultPlugins_ManualIsLegacy: under manual each seed insert
// is byte-identical to the pre-policy statement and no trust statement
// follows — every row lands pending.
func TestSeedDefaultPlugins_ManualIsLegacy(t *testing.T) {
	db := &execRecorder{}
	if err := seedDefaultPlugins(context.Background(), db, "manual"); err != nil {
		t.Fatalf("seedDefaultPlugins: %v", err)
	}
	if len(db.stmts) != len(defaultPlugins) {
		t.Fatalf("wrote %d statements, want %d (one insert per seed, no trust promotion)", len(db.stmts), len(defaultPlugins))
	}
	for i, stmt := range db.stmts {
		if stmt != legacySeedStmt {
			t.Errorf("seed statement %d differs from the legacy statement:\n got: %q\nwant: %q", i, stmt, legacySeedStmt)
		}
		if len(db.args[i]) != 3 {
			t.Errorf("seed statement %d carries %d args, want 3", i, len(db.args[i]))
		}
		if got := db.args[i][0].(string); got != defaultPlugins[i].Name {
			t.Errorf("seed statement %d is for %q, want %q", i, got, defaultPlugins[i].Name)
		}
	}
}

// TestSeedDefaultPlugins_PackagedTrustsOnInstall: under packaged each
// seed insert carries approved and trustOnInstall follows it, so a row
// an earlier registration left pending is approved by the seed.
func TestSeedDefaultPlugins_PackagedTrustsOnInstall(t *testing.T) {
	db := &execRecorder{}
	if err := seedDefaultPlugins(context.Background(), db, "packaged"); err != nil {
		t.Fatalf("seedDefaultPlugins: %v", err)
	}
	if len(db.stmts) != 2*len(defaultPlugins) {
		t.Fatalf("wrote %d statements, want %d (insert + trust promotion per seed)", len(db.stmts), 2*len(defaultPlugins))
	}
	for i, p := range defaultPlugins {
		insert, trust := db.stmts[2*i], db.stmts[2*i+1]
		if !strings.Contains(insert, "VALUES ($1, $2, $3, false, $4)") {
			t.Errorf("seed %q insert does not carry approved as an argument: %s", p.Name, insert)
		}
		if args := db.args[2*i]; len(args) != 4 || args[3] != "approved" {
			t.Errorf("seed %q insert args = %v, want approved fourth", p.Name, args)
		}
		if trust != trustPromoteStmt {
			t.Errorf("seed %q trust statement = %q, want %q", p.Name, trust, trustPromoteStmt)
		}
		if args := db.args[2*i+1]; len(args) != 1 || args[0] != p.Name {
			t.Errorf("seed %q trust args = %v, want [%s]", p.Name, args, p.Name)
		}
	}
}
