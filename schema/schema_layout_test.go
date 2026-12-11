// Package schema_test pins properties of the shipped schema that other repos
// and the deployment sequence depend on. The whole directory is the schema —
// see parser.MergeDir.
package schema_test

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"example.com/omni/gen/parser"
)

// pluginOwnedFiles are the *.dsl in this directory whose blocks belong to a
// plugin rather than to omni. No plugin file ships here anymore: plugins
// announce their vocabulary at registration (plugin.Plugin.Schema) and the
// server converges the announced fragment like a file in schema/ — see
// internal/pluginproto ConvergeAnnouncedFragment and its round-trip test,
// which carry the contract these ownership tests used to pin against
// mci.dsl. The map stays (empty) so the closed-world test below keeps
// failing loudly if a new plugin file slips in unowned.
var pluginOwnedFiles = map[string]string{}

// TestSchemaDirParses is the base guarantee of a merged directory: every file
// in it, together, is one valid schema. It also catches a duplicate — the
// parser rejects a table declared twice, so a stale shadow copy of part of the
// schema fails loudly here instead of silently shadowing (which is exactly
// what a set of years-stale per-table files did before this layout).
func TestSchemaDirParses(t *testing.T) {
	s, err := parser.ParseDir(".")
	if err != nil {
		t.Fatalf("schema directory does not parse as one schema: %v", err)
	}
	if len(s.Tables) == 0 {
		t.Fatal("schema parsed to zero tables")
	}
}

// TestCoreDoesNotDependOnPluginVocabulary is the invariant that makes the
// fragment split mean something. Core may not reference a table a plugin
// owns: the dependency runs one way, from vocabulary to primitive. A core
// table with a foreign key into an announced plugin table would silently
// weld that plugin into omni. (With no plugin file shipping here, the
// announced-fragment converge enforces the same rule at registration time;
// this test guards the files that remain.)
//
// The reverse direction is fine and expected — announced kinds reference Tickets,
// Users and Groups precisely because those are the primitives it builds on.
func TestCoreDoesNotDependOnPluginVocabulary(t *testing.T) {
	owner := blockOwners(t)

	full, err := parser.ParseDir(".")
	if err != nil {
		t.Fatalf("ParseDir: %v", err)
	}
	for _, name := range full.TableNames() {
		declaredIn := owner[name]
		if _, isPlugin := pluginOwnedFiles[declaredIn]; isPlugin {
			continue // a plugin's own table may reference anything
		}
		tbl := full.Tables[name]
		for _, f := range tbl.Fields {
			if f.References == nil {
				continue
			}
			target := owner[f.References.Table]
			if who, isPlugin := pluginOwnedFiles[target]; isPlugin {
				t.Errorf("core table %s.%s (%s) references %s, which belongs to %s (%s) — "+
					"core must not depend on plugin vocabulary, or that file can never move out",
					name, f.Name, declaredIn, f.References.Table, who, target)
			}
		}
	}
}

// TestNoCrossPluginReferences: one plugin's tables are not another plugin's
// foundation. Plugin fragments may reference core and their own tables, but a
// foreign key from mci into some future plugin's vocabulary would weld the two
// plugins together — neither file could move out on its own afterwards.
func TestNoCrossPluginReferences(t *testing.T) {
	owner := blockOwners(t)

	full, err := parser.ParseDir(".")
	if err != nil {
		t.Fatalf("ParseDir: %v", err)
	}
	for _, name := range full.TableNames() {
		declaredIn := owner[name]
		owningPlugin, isPlugin := pluginOwnedFiles[declaredIn]
		if !isPlugin {
			continue // core tables are covered by TestCoreDoesNotDependOnPluginVocabulary
		}
		tbl := full.Tables[name]
		for _, f := range tbl.Fields {
			if f.References == nil {
				continue
			}
			target := owner[f.References.Table]
			if other, isOtherPlugin := pluginOwnedFiles[target]; isOtherPlugin && target != declaredIn {
				t.Errorf("plugin table %s.%s (%s, %s) references %s, which belongs to %s (%s) — "+
					"plugins may build on core and on their own tables, not on each other",
					name, f.Name, declaredIn, owningPlugin, f.References.Table, other, target)
			}
		}
	}
}

// TestEveryNonCoreFileDeclaresAnOwner keeps ownership closed-world: a .dsl
// file that is neither core (core-*) nor registered in pluginOwnedFiles fails
// loudly, so a new plugin vocabulary file cannot slip in unowned. The failure
// is the prompt to declare the owner, not to delete the test.
func TestEveryNonCoreFileDeclaresAnOwner(t *testing.T) {
	for _, name := range dslFiles(t) {
		if strings.HasPrefix(name, "core-") {
			continue
		}
		if _, ok := pluginOwnedFiles[name]; !ok {
			t.Errorf("schema file %s is neither core (core-*) nor registered in pluginOwnedFiles — "+
				"declare which plugin owns it so the file stays extractable", name)
		}
	}
}

// dslFiles lists the *.dsl in this directory.
func dslFiles(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".dsl") {
			out = append(out, e.Name())
		}
	}
	if len(out) == 0 {
		t.Fatal("no *.dsl files in the schema directory")
	}
	return out
}

// blockOwners maps every table name to the .dsl file that declares it, by
// scanning block headers. Files are NOT parsed individually: a file may
// legitimately reference a table declared in another (core-files.dsl points at
// Groups in core-auth.dsl), so only the merged directory is a valid schema.
func blockOwners(t *testing.T) map[string]string {
	t.Helper()
	header := regexp.MustCompile(`(?m)^(?:table|ticket|series|file)\s+(\w+)\s*\{`)
	owner := map[string]string{}
	for _, name := range dslFiles(t) {
		body, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range header.FindAllStringSubmatch(string(body), -1) {
			if prev, dup := owner[m[1]]; dup {
				t.Errorf("table %s declared in both %s and %s", m[1], prev, name)
			}
			owner[m[1]] = name
		}
	}
	return owner
}
