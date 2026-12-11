package pluginproto

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
)

// Announced schema fragments: how a plugin's vocabulary converges.
//
// A plugin that owns tables owns a fragment named for it. It announces
// the fragment's DSL at registration (plugin.Plugin.Schema); the server
// records it as a proposal on the plugin's row and, once an operator
// approves it, converges it like a file in schema/ — this package is
// that convergence for the merge-and-validate half:
//
//  1. the core files (core-*.dsl) plus the announced text merge in
//     fragment-name order, byte-identical to what parser.MergeDir
//     produces when the fragment ships as a file;
//  2. the merge parses as one schema (a fragment is never valid alone —
//     a `ticket` kind extends the core anchor);
//  3. the ownership rules hold: a table is declared in exactly one
//     fragment (the parse fails on duplicates), and core tables never
//     reference announced ones (that would weld the plugin into omni
//     and the fragment could never move out). The reverse is fine and
//     expected — vocabulary builds on primitives.
//
// Rename blocks are directives, not ownership: a rename travels with
// the fragment that owns the ROWS (usually the plugin's), even when it
// names a core table, so block sets below key data blocks only and
// renames pass through untouched.

// ReadCoreSchemaDir returns the merged text of a schema directory's core
// files (core-*.dsl, in name order). Plugin vocabulary never comes from
// disk — it arrives announced — so non-core files are skipped, never
// merged.
func ReadCoreSchemaDir(schemaDir string) (string, error) {
	entries, err := os.ReadDir(schemaDir)
	if err != nil {
		return "", fmt.Errorf("read schema dir %s: %w", schemaDir, err)
	}
	var bodies []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".dsl") || !strings.HasPrefix(e.Name(), "core-") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(schemaDir, e.Name()))
		if err != nil {
			return "", fmt.Errorf("read %s: %w", e.Name(), err)
		}
		bodies = append(bodies, string(raw))
	}
	if len(bodies) == 0 {
		return "", fmt.Errorf("no core-*.dsl files in %s", schemaDir)
	}
	return strings.Join(bodies, "\n"), nil
}

// dataBlocks maps every data-block table name (table/ticket/series/file
// — never rename) in dsl to the fragment that declares it.
func dataBlocks(dsl, fragment string) (map[string]string, error) {
	owner := map[string]string{}
	for _, b := range parser.SplitBlocks([]byte(dsl)) {
		switch b.Kind {
		case "table", "ticket", "series", "file":
			if prev, dup := owner[b.Name]; dup {
				return nil, fmt.Errorf("table %s declared twice in %s (also in %s)", b.Name, fragment, prev)
			}
			owner[b.Name] = fragment
		}
	}
	return owner, nil
}

// ConvergeAnnouncedFragment merges a plugin's announced vocabulary with
// the core schema as fragment pluginName and returns the merged IR —
// the same schema the server would plan, apply, and serve had the
// fragment arrived as a file. Fragments merge in name order; the result
// parses as one schema with the ownership rules enforced.
func ConvergeAnnouncedFragment(core, pluginName, announced string) (ir.Schema, error) {
	if strings.TrimSpace(announced) == "" {
		return ir.Schema{}, fmt.Errorf("plugin %q announced an empty schema fragment", pluginName)
	}
	coreTables, err := dataBlocks(core, "core")
	if err != nil {
		return ir.Schema{}, err
	}
	announcedTables, err := dataBlocks(announced, pluginName)
	if err != nil {
		return ir.Schema{}, err
	}
	for name := range announcedTables {
		if _, dup := coreTables[name]; dup {
			return ir.Schema{}, fmt.Errorf("table %s declared in both core and plugin %q — one declaration only", name, pluginName)
		}
	}
	frags := map[string]string{"core": core, pluginName: announced}
	names := []string{"core", pluginName}
	sort.Strings(names)
	var merged strings.Builder
	for _, name := range names {
		merged.WriteString(frags[name])
		merged.WriteString("\n")
	}
	s, err := parser.Parse(pluginName+".dsl", []byte(merged.String()))
	if err != nil {
		return ir.Schema{}, fmt.Errorf("merged schema with plugin %q: %w", pluginName, err)
	}
	for tblName, tbl := range s.Tables {
		if _, isAnnounced := announcedTables[tblName]; isAnnounced {
			continue // a plugin's own tables may reference anything
		}
		for _, f := range tbl.Fields {
			if f.References == nil {
				continue
			}
			if _, isAnnounced := announcedTables[f.References.Table]; isAnnounced {
				return ir.Schema{}, fmt.Errorf("core table %s.%s references %s, owned by plugin %q — "+
					"core must not depend on plugin vocabulary, or the fragment can never move out",
					tblName, f.Name, f.References.Table, pluginName)
			}
		}
	}
	return s, nil
}
