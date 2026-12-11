package schemaops

import (
	"fmt"
	"sort"
	"strings"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
)

// Group fragments: the unit of schema ownership for user tables.
//
// A group fragment is owned by a group (owner_kind = group, owner_id the
// group uuid) and named for the group's handle. It lives in
// schema_fragments like any other, has no disk file (the boot reconcile
// already preserves file-less fragments), and merges in name order with
// the rest. Nothing creates it ahead of time; the first apply to it
// creates it.
//
// A non-operator may apply to a fragment their group owns: the gate
// (cmd/omni/schema.go) authorises `write` on the pseudo-resource
// `schema` at the group's ltree path. What the fragment may contain is
// checked here, at plan and apply time, after parse and before merge.
//
// **invariant:** a group fragment holds only table and rename blocks for
// its own tables; every table is @scoped; references run toward core,
// never to a plugin or another group's fragment; block names are global
// and a reuse is refused, not disambiguated; every table is named with the
// group's handle as a prefix.

// Fragment owner kinds, as recorded in schema_fragments.owner_kind.
const (
	OwnerCore   = "core"
	OwnerPlugin = "plugin"
	OwnerGroup  = "group"
)

// FragmentOwner reports who owns a fragment, from its owner columns. A row
// no reconcile has backfilled yet (both columns empty) reads as core for a
// core file fragment and as a plugin named for the fragment otherwise; the
// boot reconcile (ReconcileFragmentOwners) writes the columns so this
// fallback only serves a fragment built in memory.
func FragmentOwner(frag Fragment) (kind, id string) {
	if frag.OwnerKind != "" {
		return frag.OwnerKind, frag.OwnerID
	}
	if IsCoreFragment(frag.Name) {
		return OwnerCore, ""
	}
	return OwnerPlugin, frag.Name
}

// IsCoreFragment reports whether a fragment name holds omni's own
// vocabulary: the historical bare `core` or a `core-*` file fragment.
func IsCoreFragment(name string) bool {
	return name == "core" || strings.HasPrefix(name, "core-")
}

// isCoreFragment is IsCoreFragment by its historic name.
func isCoreFragment(name string) bool { return IsCoreFragment(name) }

// fragmentKind classifies a fragment for the reference rules.
func fragmentKind(frag Fragment) string {
	kind, _ := FragmentOwner(frag)
	return kind
}

// tableOwners maps every table-declaring block name to its fragment.
// Rename blocks declare no tables and are skipped. When two fragments
// claim one block (only an old database holds that), the first name in
// sorted order wins here; CheckNoDuplicateBlocks reports the duplication
// itself.
func tableOwners(frags []Fragment) map[string]string {
	owner := map[string]string{}
	names := make([]string, 0, len(frags))
	byName := make(map[string]Fragment, len(frags))
	for _, f := range frags {
		names = append(names, f.Name)
		byName[f.Name] = f
	}
	sort.Strings(names)
	for _, n := range names {
		for _, b := range parser.SplitBlocks([]byte(byName[n].DSL)) {
			switch strings.ToLower(b.Kind) {
			case "table", "ticket", "series", "file":
			default:
				continue
			}
			if _, dup := owner[b.Name]; !dup {
				owner[b.Name] = n
			}
		}
	}
	return owner
}

func fragsByName(frags []Fragment) map[string]Fragment {
	m := make(map[string]Fragment, len(frags))
	for _, f := range frags {
		m[f.Name] = f
	}
	return m
}

// CheckGroupFragment enforces rules 1-5 for one group fragment against the
// full fragment set and the parsed merge of it:
//
//  1. only `table` blocks and `rename` blocks for its own tables
//     (no `ticket`, `series`, `file`);
//  2. every table carries `@scoped` (the parser already requires
//     `group_id ->Groups.id` with it);
//  3. a foreign key may target a table in the same fragment or a core
//     table; never a plugin fragment, never another group's fragment;
//  4. a block name must not collide with any block in any other fragment;
//  5. every table and rename block is named <handle>_<Table>, the handle
//     being the fragment's own name (CheckOwnerPrefix).
//
// Every failure names the block and the rule. Callers run this after
// parse and before merge; CheckNoDuplicateBlocks still runs as well, so a
// merge that holds one block twice fails naming both owners.
func CheckGroupFragment(frag Fragment, frags []Fragment, merged ir.Schema) error {
	if kind, _ := FragmentOwner(frag); kind != OwnerGroup {
		return fmt.Errorf("fragment %q is not a group fragment (its owner is %s)", frag.Name, kind)
	}

	blocks := parser.SplitBlocks([]byte(frag.DSL))
	ownTables := map[string]bool{}
	for _, b := range blocks {
		if strings.ToLower(b.Kind) == "table" {
			ownTables[b.Name] = true
		}
	}

	// Rule 1: only table and rename blocks for its own tables.
	for _, b := range blocks {
		switch strings.ToLower(b.Kind) {
		case "table":
		case "rename":
			if !ownTables[b.Name] {
				return fmt.Errorf("group fragment %q: rename %q targets table %q which is not declared in the same fragment: renames in a group fragment must target its own tables (rule 1: only table and rename blocks for its own tables)",
					frag.Name, b.Name, b.Name)
			}
		default:
			return fmt.Errorf("group fragment %q: block %q is kind %q: group fragments may contain only table and rename blocks for their own tables, never ticket, series or file (rule 1)",
				frag.Name, b.Name, b.Kind)
		}
	}

	// Rule 5: untrusted tables carry the owner's handle as a prefix.
	if err := CheckOwnerPrefix(frag, false); err != nil {
		return err
	}

	// Rule 2: every table carries @scoped.
	for name := range ownTables {
		t, ok := merged.Tables[name]
		if !ok {
			return fmt.Errorf("group fragment %q: table %q is not in the merged schema: the submission does not parse as one schema", frag.Name, name)
		}
		if !t.Directives.Scoped {
			return fmt.Errorf("group fragment %q: table %q must carry @scoped: group tables are tenant-isolated by group_id (rule 2)", frag.Name, name)
		}
		if g, ok := t.FieldsByName["group_id"]; !ok || g.References == nil ||
			g.References.Table != "Groups" || g.References.Field != "id" {
			return fmt.Errorf("group fragment %q: table %q must carry group_id ->Groups.id with @scoped (rule 2)", frag.Name, name)
		}
	}

	owners := tableOwners(frags)
	byFragName := fragsByName(frags)

	// Rule 4 first, so a reused name reports its owner instead of a parse
	// error: for every block the fragment declares, no other fragment may
	// declare the same kind+name. Kind-qualified like the single-owner
	// rule, so a `rename WorkflowStates` never collides with the
	// `table WorkflowStates` it targets.
	seen := map[string]bool{}
	for _, b := range blocks {
		key := strings.ToLower(b.Kind) + "\x00" + b.Name
		if seen[key] {
			continue
		}
		seen[key] = true
		for _, other := range frags {
			if other.Name == frag.Name {
				continue
			}
			for _, ob := range parser.SplitBlocks([]byte(other.DSL)) {
				if strings.ToLower(ob.Kind) == strings.ToLower(b.Kind) && ob.Name == b.Name {
					return fmt.Errorf("group fragment %q: block %q is already declared by fragment %q: block names are global, a group fragment must not reuse a name (rule 4)",
						frag.Name, b.Name, other.Name)
				}
			}
		}
	}

	// Rule 3: references run toward core or stay inside the fragment.
	for name := range ownTables {
		t := merged.Tables[name]
		for _, f := range t.Fields {
			if f.References == nil {
				continue
			}
			target := f.References.Table
			targetFrag, known := owners[target]
			if !known {
				// Not declared by any fragment but present in the
				// merge (or absent and the parse already failed):
				// only core tables can come from nowhere else.
				if _, inMerge := merged.Tables[target]; inMerge {
					continue
				}
				return fmt.Errorf("group fragment %q: table %q field %q references unknown table %q (rule 3: group tables may reference only tables in the same fragment or core tables)",
					frag.Name, name, f.Name, target)
			}
			if targetFrag == frag.Name {
				continue
			}
			switch fragmentKind(byFragName[targetFrag]) {
			case "core":
				continue
			case "group":
				return fmt.Errorf("group fragment %q: table %q field %q references %q which belongs to group fragment %q: group tables may reference only tables in the same fragment or core tables, never another group's fragment (rule 3)",
					frag.Name, name, f.Name, target, targetFrag)
			default:
				return fmt.Errorf("group fragment %q: table %q field %q references %q which belongs to plugin fragment %q: group tables may reference only tables in the same fragment or core tables, never a plugin fragment (rule 3)",
					frag.Name, name, f.Name, target, targetFrag)
			}
		}
	}
	return nil
}

// CheckFragmentReferences enforces the cross-fragment reference direction
// at apply time for runtime fragments, rather than only by the disk layout
// tests: core and plugin fragments may not reference a group fragment.
// Group-to-plugin and group-to-other-group references are refused here too
// (CheckGroupFragment reports them with the fragment under review named);
// this is the whole-schema backstop that names either side.
func CheckFragmentReferences(frags []Fragment) error {
	merged, err := Parse(MergeSchemaFragments(frags))
	if err != nil {
		return err
	}
	owners := tableOwners(frags)
	byFragName := fragsByName(frags)
	for _, name := range merged.TableNames() {
		srcFrag, known := owners[name]
		if !known {
			continue
		}
		srcKind := fragmentKind(byFragName[srcFrag])
		t := merged.Tables[name]
		for _, f := range t.Fields {
			if f.References == nil {
				continue
			}
			target := f.References.Table
			targetFrag, known := owners[target]
			if !known {
				continue
			}
			targetKind := fragmentKind(byFragName[targetFrag])
			switch {
			case srcKind == "core" && targetKind == "plugin":
				return fmt.Errorf("core table %q (fragment %q) references %q which belongs to plugin fragment %q: core must not depend on plugin vocabulary, references run toward core (rule 2)",
					name, srcFrag, target, targetFrag)
			case srcKind == "core" && targetKind == "group":
				return fmt.Errorf("core table %q (fragment %q) references %q which belongs to group fragment %q: core must not depend on group vocabulary, references run toward core (rule 2)",
					name, srcFrag, target, targetFrag)
			case srcKind == "plugin" && targetKind == "group":
				return fmt.Errorf("plugin table %q (fragment %q) references %q which belongs to group fragment %q: plugins may build on core and on their own tables, not on group fragments (rule 2)",
					name, srcFrag, target, targetFrag)
			case srcKind == "plugin" && targetKind == "plugin" && targetFrag != srcFrag:
				return fmt.Errorf("plugin table %q (fragment %q) references %q which belongs to plugin fragment %q: plugins may build on core and on their own tables, not on each other",
					name, srcFrag, target, targetFrag)
			case srcKind == "group" && targetKind == "plugin":
				return fmt.Errorf("group table %q (fragment %q) references %q which belongs to plugin fragment %q: group tables may reference only tables in the same fragment or core tables (rule 3)",
					name, srcFrag, target, targetFrag)
			case srcKind == "group" && targetKind == "group" && targetFrag != srcFrag:
				return fmt.Errorf("group table %q (fragment %q) references %q which belongs to group fragment %q: group tables may reference only tables in the same fragment or core tables (rule 3)",
					name, srcFrag, target, targetFrag)
			}
		}
	}
	return nil
}
