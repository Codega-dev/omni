package schemaops

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"example.com/omni/gen/parser"
)

// Group handles: the namespace a group's fragment is named for.
//
// A group fragment is named for its owner's handle (Groups.handle), and an
// untrusted fragment's tables carry that handle as a prefix. A handle is
// therefore a name in the same space as core tables, plugin names and
// fragment names; ReservedNames is the one list all of them consult.

// handleShape is the shape of a handle: lowercase letters and digits,
// starts with a letter, 2-24 characters, no underscore (the underscore is
// the separator between the handle and the table name).
var handleShape = regexp.MustCompile(`^[a-z][a-z0-9]{1,23}$`)

// CheckHandleShape refuses a handle that is not lowercase letters and
// digits, starting with a letter, 2-24 characters, without an underscore.
func CheckHandleShape(handle string) error {
	if handleShape.MatchString(handle) {
		return nil
	}
	return fmt.Errorf("handle %q: a handle is lowercase letters and digits, starts with a letter, 2-24 characters, no underscore (e.g. acme)", handle)
}

// CoreTableNames lists the table-declaring blocks of every core fragment.
func CoreTableNames(frags []Fragment) []string {
	var out []string
	for _, f := range frags {
		if kind, _ := FragmentOwner(f); kind != OwnerCore {
			continue
		}
		for _, b := range parser.SplitBlocks([]byte(f.DSL)) {
			switch strings.ToLower(b.Kind) {
			case "table", "ticket", "series", "file":
				out = append(out, b.Name)
			}
		}
	}
	sort.Strings(out)
	return out
}

// ReservedNames returns the names a handle, a plugin name or a fragment
// name may not take, each mapped to what reserves it ("core table Users",
// "plugin git", "group handle acme", "fragment mci"). Every fragment's
// name is reserved, and a core fragment also reserves its family name, the
// part before the first "-" (core-auth reserves core). Keys are lowercase:
// the comparison against a handle, which is always lowercase, is exact,
// and a plugin or fragment name is compared case-insensitively.
//
// The Groups handle hook, plugin registration and the fragment apply gate
// all consult this one list.
func ReservedNames(frags []Fragment, coreTables, pluginNames, groupHandles []string) map[string]string {
	out := map[string]string{}
	for _, t := range coreTables {
		out[strings.ToLower(t)] = "core table " + t
	}
	for _, p := range pluginNames {
		out[strings.ToLower(p)] = "plugin " + p
	}
	for _, h := range groupHandles {
		out[strings.ToLower(h)] = "group handle " + h
	}
	for _, f := range frags {
		if kind, _ := FragmentOwner(f); kind == OwnerCore {
			family, _, _ := strings.Cut(f.Name, "-")
			if _, taken := out[strings.ToLower(family)]; !taken {
				out[strings.ToLower(family)] = "core fragment " + f.Name
			}
		}
		out[strings.ToLower(f.Name)] = "fragment " + f.Name
	}
	return out
}

// CheckNameNotReserved refuses name when reserved lists it, naming the
// reserver. own is a fragment name the caller itself holds, which is not a
// collision (a group re-applying its own fragment).
func CheckNameNotReserved(name, own string, reserved map[string]string) error {
	if strings.EqualFold(name, own) {
		return nil
	}
	if by, ok := reserved[strings.ToLower(name)]; ok {
		return fmt.Errorf("%q is reserved by %s", name, by)
	}
	return nil
}

// tableSuffixShape is the Table half of <handle>_<Table>: capitalised, no
// underscore.
var tableSuffixShape = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)

// CheckOwnerPrefix is rule 5, shared by the group-fragment check and the
// plugin-fragment apply path: every table and rename block in the fragment
// is named <handle>_<Table>, where handle is exactly the fragment's name
// and Table matches [A-Z][A-Za-z0-9]* (no underscore in either part).
//
// Fragments that are exempt (core and packaged plugins, the vocabulary
// shipped with the product) are not checked: their tables keep their plain
// names, which is what tells a reader the table shipped with omni rather
// than being declared by a tenant.
//
// The lowercase forms the engine derives (SQL table, event type,
// permission resource) are strings.ToLower of the block name, so a prefixed
// name needs no special handling downstream: acme_Notes serves as table
// acme_notes, events acme_notes.inserted, resource acme_notes.
func CheckOwnerPrefix(frag Fragment, exempt bool) error {
	if exempt {
		return nil
	}
	kind, _ := FragmentOwner(frag)
	what := "a group fragment"
	if kind == OwnerPlugin {
		what = "a plugin fragment that is not packaged"
	}
	for _, b := range parser.SplitBlocks([]byte(frag.DSL)) {
		switch strings.ToLower(b.Kind) {
		case "table", "rename":
		default:
			continue
		}
		head, tail, found := strings.Cut(b.Name, "_")
		if found && head == frag.Name && tableSuffixShape.MatchString(tail) {
			continue
		}
		return fmt.Errorf("block %q in fragment %q: tables in %s are named <handle>_<Table>, e.g. %s_%s (rule 5)",
			b.Name, frag.Name, what, frag.Name, exampleTable(b.Name))
	}
	return nil
}

// exampleTable turns a refused block name into a plausible Table half for
// the message: the name itself when it is already shaped, else its
// alphanumerics, capitalised.
func exampleTable(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	s := b.String()
	if s == "" || !(s[0] >= 'A' && s[0] <= 'Z' || s[0] >= 'a' && s[0] <= 'z') {
		return "Notes"
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
