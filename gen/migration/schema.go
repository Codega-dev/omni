package migration

import (
	"sort"
	"strings"
)

// Schema is the in-memory representation of a Postgres schema, used as
// both the "desired" side (built from ir.Schema by BuildDesired) and the
// "current" side (built from a live database by Introspect). Diff
// compares two Schemas of this shape.
//
// **invariant:** Tables is sorted by Name (ASCII), and each Table's
// Columns, Indexes, ForeignKeys, and Checks are sorted by Name (ASCII).
// PrimaryKey, when set, has Columns in the order that defines the key.
// Sorting is what makes Diff deterministic; BuildDesired and Introspect
// both establish it before returning.
type Schema struct {
	Tables []Table
}

// Table is one Postgres table.
type Table struct {
	Name        string
	Columns     []Column
	PrimaryKey  *PrimaryKey
	Indexes     []Index
	ForeignKeys []ForeignKey
	Checks      []Check
}

// Column is one Postgres column. Type is a raw SQL fragment ("uuid",
// "text", "bigint", "vector(384)", "ltree") — the format
// `format_type(atttypid, atttypmod)` would return, after the
// introspector normalises a few aliases (timestamp with time zone →
// timestamptz, time without time zone → time, character varying →
// varchar). BuildDesired emits the same normalised forms so Diff can
// compare by string equality.
type Column struct {
	Name     string
	Type     string
	Nullable bool
	// Default is the raw SQL expression PG returns from
	// pg_attrdef.adsrc / pg_get_expr, normalised to lowercase keyword
	// + canonical-cast form. Empty means no default.
	Default string
}

// PrimaryKey is the primary key of a table. Columns is ordered.
type PrimaryKey struct {
	Name    string // PG-assigned (or explicit) constraint name
	Columns []string
}

// Index is one index. Method is "btree" / "gist" / "gin" / "hnsw".
// Columns is one entry per indexed column or expression, in order.
// Opclasses, when non-empty, has one entry per Columns entry; an
// empty string means "default opclass for this type".
//
// Identity for Diff purposes is the combination of (Name, Method,
// Unique, Columns-in-order, Opclasses, Where). Two indexes with the
// same name but different shape are NOT equal — they're a drop+add.
type Index struct {
	Name      string
	Method    string
	Unique    bool
	Columns   []IndexColumn
	Opclasses []string
	Where     string // partial-index predicate, empty = full index
}

// IndexColumn is either a plain column reference (Name set) or an
// expression (Expression set). Exactly one is non-empty.
type IndexColumn struct {
	Name       string
	Expression string
}

// ForeignKey is one FK constraint. OnDelete / OnUpdate use Postgres'
// canonical action names: "NO ACTION", "RESTRICT", "CASCADE", "SET
// NULL", "SET DEFAULT". BuildDesired emits "NO ACTION" to match the
// existing atlas.go convention.
type ForeignKey struct {
	Name       string
	Columns    []string
	RefTable   string
	RefColumns []string
	OnDelete   string
	OnUpdate   string
}

// Check is one CHECK constraint. Expr is the raw SQL predicate.
type Check struct {
	Name string
	Expr string
}

// FindTable returns a pointer to the table with the given name, or nil.
// Linear scan; Schema is small enough that a map isn't worth it.
func (s Schema) FindTable(name string) *Table {
	for i := range s.Tables {
		if s.Tables[i].Name == name {
			return &s.Tables[i]
		}
	}
	return nil
}

// FindColumn returns a pointer to the column with the given name on
// the table, or nil.
func (t Table) FindColumn(name string) *Column {
	for i := range t.Columns {
		if t.Columns[i].Name == name {
			return &t.Columns[i]
		}
	}
	return nil
}

// FindIndex returns a pointer to the index with the given name on the
// table, or nil.
func (t Table) FindIndex(name string) *Index {
	for i := range t.Indexes {
		if t.Indexes[i].Name == name {
			return &t.Indexes[i]
		}
	}
	return nil
}

// FindForeignKey returns a pointer to the FK with the given name on
// the table, or nil.
func (t Table) FindForeignKey(name string) *ForeignKey {
	for i := range t.ForeignKeys {
		if t.ForeignKeys[i].Name == name {
			return &t.ForeignKeys[i]
		}
	}
	return nil
}

// FindCheck returns a pointer to the check with the given name on the
// table, or nil.
func (t Table) FindCheck(name string) *Check {
	for i := range t.Checks {
		if t.Checks[i].Name == name {
			return &t.Checks[i]
		}
	}
	return nil
}

// sortSchema sorts every list in s by Name. Both BuildDesired and
// Introspect call this before returning so callers can rely on the
// **invariant** above.
func sortSchema(s *Schema) {
	sort.Slice(s.Tables, func(i, j int) bool { return s.Tables[i].Name < s.Tables[j].Name })
	for ti := range s.Tables {
		t := &s.Tables[ti]
		sort.Slice(t.Columns, func(i, j int) bool { return t.Columns[i].Name < t.Columns[j].Name })
		sort.Slice(t.Indexes, func(i, j int) bool { return t.Indexes[i].Name < t.Indexes[j].Name })
		sort.Slice(t.ForeignKeys, func(i, j int) bool { return t.ForeignKeys[i].Name < t.ForeignKeys[j].Name })
		sort.Slice(t.Checks, func(i, j int) bool { return t.Checks[i].Name < t.Checks[j].Name })
	}
}

// CopySchema deep-copies a Schema. Used by tests that want to mutate
// one side of a Diff without affecting the other; production code
// has no reason to call it.
func CopySchema(s Schema) Schema {
	out := Schema{Tables: make([]Table, len(s.Tables))}
	for i, t := range s.Tables {
		out.Tables[i] = copyTable(t)
	}
	return out
}

func copyTable(t Table) Table {
	out := Table{
		Name:    t.Name,
		Columns: append([]Column(nil), t.Columns...),
	}
	if t.PrimaryKey != nil {
		pk := *t.PrimaryKey
		pk.Columns = append([]string(nil), t.PrimaryKey.Columns...)
		out.PrimaryKey = &pk
	}
	out.Indexes = make([]Index, len(t.Indexes))
	for i, idx := range t.Indexes {
		cidx := idx
		cidx.Columns = append([]IndexColumn(nil), idx.Columns...)
		cidx.Opclasses = append([]string(nil), idx.Opclasses...)
		out.Indexes[i] = cidx
	}
	out.ForeignKeys = make([]ForeignKey, len(t.ForeignKeys))
	for i, fk := range t.ForeignKeys {
		cfk := fk
		cfk.Columns = append([]string(nil), fk.Columns...)
		cfk.RefColumns = append([]string(nil), fk.RefColumns...)
		out.ForeignKeys[i] = cfk
	}
	out.Checks = append([]Check(nil), t.Checks...)
	return out
}

// quoteIdent wraps a Postgres identifier in double quotes. Identifiers
// in this codebase come from the DSL after parser validation and
// lowercasing, so they're always safe baretokens — but quoting matches
// pg_dump output and protects against any future identifier that
// collides with a reserved word.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// quoteIdents wraps each identifier and joins with ", ".
func quoteIdents(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = quoteIdent(n)
	}
	return strings.Join(out, ", ")
}
