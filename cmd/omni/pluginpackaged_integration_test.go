//go:build integration

// Plugins.packaged end to end: the roster's trust-on-install statement
// writes the column, and rule 5 at the schema gate reads it.
//
//	go test -tags integration ./cmd/omni/ -run TestIntegration_PackagedPluginExemptFromPrefix
package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/schemaops"
)

// TestIntegration_PackagedPluginExemptFromPrefix: under the packaged policy
// trustOnInstall marks an installed plugin (pending, or already approved)
// packaged, and that plugin's unprefixed fragment passes rule 5; a
// registration-only plugin and a rejected one are not marked, and their
// unprefixed fragments are refused naming the shape.
func TestIntegration_PackagedPluginExemptFromPrefix(t *testing.T) {
	pool := selfMigratePool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `create table plugins (
		name text primary key,
		package text, unit text,
		approved text not null default 'pending',
		packaged boolean not null default false)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `insert into plugins (name, package, unit, approved) values
		('git', 'omni-git-plugin', 'omni-git-plugin.service', 'pending'),
		('wiki', 'omni-wiki-plugin', 'omni-wiki-plugin.service', 'approved'),
		('hello', 'omni-hello-plugin', 'omni-hello-plugin.service', 'rejected'),
		('tools', null, null, 'approved')`); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"git", "wiki", "hello"} {
		if err := trustOnInstall(ctx, pool, name, "packaged"); err != nil {
			t.Fatalf("trustOnInstall(%s): %v", name, err)
		}
	}
	var hello string
	if err := pool.QueryRow(ctx, `select approved from plugins where name = 'hello'`).Scan(&hello); err != nil || hello != "rejected" {
		t.Errorf("rejected row = %q (%v), want it left rejected", hello, err)
	}

	ss := &schemaServer{ddl: pool}
	const plain = "table Widgets {\n  id uuid pk\n}\n"
	next := func(name string) []schemaops.Fragment {
		return []schemaops.Fragment{
			{Name: "core-a", OwnerKind: "core", DSL: "table Users {\n  id uuid pk\n}\n"},
			{Name: name, OwnerKind: "plugin", OwnerID: name, DSL: plain},
		}
	}
	for _, name := range []string{"git", "wiki"} {
		if err := ss.validatePluginPrefix(ctx, name, next(name)); err != nil {
			t.Errorf("packaged %s refused: %v", name, err)
		}
	}
	for _, name := range []string{"tools", "hello", "unknown"} {
		err := ss.validatePluginPrefix(ctx, name, next(name))
		if err == nil || !strings.Contains(err.Error(), name+"_Widgets") || !strings.Contains(err.Error(), "(rule 5)") {
			t.Errorf("unpackaged %s: err = %v, want a rule 5 refusal naming %s_Widgets", name, err, name)
		}
	}
}

// TestIntegration_ReservedNameSources: the one-row read behind plugin
// registration's reserved-name check returns the fragments with their
// owner columns, the plugin names and the group handles, and a Groups
// table that predates the handle column reads as no handles.
func TestIntegration_ReservedNameSources(t *testing.T) {
	pool := selfMigratePool(t)
	ctx := context.Background()
	if err := schemaops.EnsureSchemaFragments(ctx, pool); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`create table plugins (name text primary key)`,
		`insert into plugins values ('git'), ('mci')`,
		`create table groups (id uuid primary key, handle text)`,
		`insert into groups values ('11111111-1111-1111-1111-111111111111', 'acme'), ('22222222-2222-2222-2222-222222222222', null)`,
		`insert into schema_fragments (name, dsl, owner_kind, owner_id) values
			('core-auth', E'table Users {\n  id uuid pk\n}\n', 'core', null),
			('mci', E'table Hidden {\n  id uuid pk\n}\n', 'plugin', 'mci')`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	frags, plugins, handles, err := loadReservedNameSources(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(frags) != 2 || strings.Join(plugins, ",") != "git,mci" || strings.Join(handles, ",") != "acme" {
		t.Fatalf("frags %+v, plugins %v, handles %v", frags, plugins, handles)
	}
	for name, by := range map[string]string{"acme": "group handle acme", "users": "core table Users", "core": "core fragment core-auth"} {
		if err := pluginNameReserved(name, frags, plugins, handles); err == nil || !strings.Contains(err.Error(), by) {
			t.Errorf("%s: err = %v, want it to name %q", name, err, by)
		}
	}
	if err := pluginNameReserved("gadgets", frags, plugins, handles); err != nil {
		t.Errorf("gadgets refused: %v", err)
	}
	if _, err := pool.Exec(ctx, `alter table groups drop column handle`); err != nil {
		t.Fatal(err)
	}
	if _, _, handles, err := loadReservedNameSources(ctx, pool); err != nil || len(handles) != 0 {
		t.Errorf("no handle column: handles %v, err %v, want none and no error", handles, err)
	}
}

// mciTableBlocks mirrors the table and rename blocks of mci's fragment
// (mci/internal/vocab/mci.dsl): plain names, no mci_ prefix.
const mciTableBlocks = "table HoldoutScores {\n  id uuid pk\n}\n\ntable PlanSurfaces {\n  id uuid pk\n}\n\n" +
	"table PlanLandings {\n  id uuid pk\n}\n\ntable PlanRuns {\n  id uuid pk\n}\n\n" +
	"table AgentSessions {\n  id uuid pk\n}\n\nrename WorkflowStates {\n  handler -> handler\n}\n"

// TestIntegration_MciIsPackaged: mci is an official plugin shipped from its
// own repo. Both of its install paths make its row packaged under
// PLUGIN_TRUST=packaged — the drop-in its package installs
// (plugins.d/mci.json, read by loadPluginDropIns) and, in dev, its sibling
// checkout (OMNI_DEV_SIBLING_PLUGINS, read by discoverSiblingPlugins) — so
// rule 5 accepts its unprefixed fragment, while a registration-only remote
// plugin's identical fragment is still refused.
func TestIntegration_MciIsPackaged(t *testing.T) {
	ctx := context.Background()
	fragment := mciTableBlocks
	if raw, err := os.ReadFile(filepath.Join("..", "..", "..", "mci", "internal", "vocab", "mci.dsl")); err == nil {
		fragment = string(raw) // the real fragment when the sibling checkout is present
	}
	next := func(name string) []schemaops.Fragment {
		return []schemaops.Fragment{
			{Name: "core-a", OwnerKind: "core", DSL: "table Users {\n  id uuid pk\n}\n"},
			{Name: name, OwnerKind: "plugin", OwnerID: name, DSL: fragment},
		}
	}
	install := map[string]func(t *testing.T, pool *pgxpool.Pool){
		"drop-in": func(t *testing.T, pool *pgxpool.Pool) {
			dir := t.TempDir()
			writeDropIn(t, dir, "mci.json", pluginRow{Name: "mci", Package: "mci-plugin", Unit: "mci-plugin.service"})
			if err := loadPluginDropIns(ctx, pool, dir, quietLogger(), "packaged"); err != nil {
				t.Fatal(err)
			}
		},
		"sibling checkout": func(t *testing.T, pool *pgxpool.Pool) {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "omni"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, "mci"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "mci", "go.mod"), []byte("module example.com/mci\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			discoverSiblingPlugins(ctx, pool, filepath.Join(root, "omni"), []string{"../mci"}, "packaged", quietLogger())
		},
	}
	for path, run := range install {
		t.Run(path, func(t *testing.T) {
			pool := selfMigratePool(t)
			if _, err := pool.Exec(ctx, `create table plugins (
				name text primary key,
				package text, unit text,
				connected boolean not null default false,
				approved text not null default 'pending',
				packaged boolean not null default false)`); err != nil {
				t.Fatal(err)
			}
			// mci registered (pending) before its install path ran, the way a
			// dev box or an upgrade meets it; a remote plugin only registered.
			if _, err := pool.Exec(ctx, `insert into plugins (name, approved) values ('mci', 'pending'), ('remote', 'approved')`); err != nil {
				t.Fatal(err)
			}
			run(t, pool)
			var approved string
			var packaged bool
			if err := pool.QueryRow(ctx, `select approved, packaged from plugins where name = 'mci'`).Scan(&approved, &packaged); err != nil {
				t.Fatal(err)
			}
			if approved != "approved" || !packaged {
				t.Fatalf("mci row = %s/packaged=%v, want approved and packaged", approved, packaged)
			}
			ss := &schemaServer{ddl: pool}
			if err := ss.validatePluginPrefix(ctx, "mci", next("mci")); err != nil {
				t.Errorf("mci's unprefixed fragment refused: %v", err)
			}
			err := ss.validatePluginPrefix(ctx, "remote", next("remote"))
			if err == nil || !strings.Contains(err.Error(), "(rule 5)") {
				t.Errorf("registration-only remote: err = %v, want a rule 5 refusal", err)
			}
		})
	}
}
