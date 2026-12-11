package migration

import (
	"fmt"
	"strings"

	"example.com/omni/gen/ir"
)

// Row renames: the UPDATE half of a `rename Table { ... }` DSL block.
//
// A rename directive is a standing historical fact ("rows once known
// by the match values are now known by the set values"), not a
// versioned migration step. Plan appends one RenameRows op per
// directive, unconditionally and after all DDL, in DSL declaration
// order. The UPDATE itself is the guard: on a database whose rows
// already converged it matches zero rows — a no-op — so directives
// are never sequenced and survive version skips. There is deliberately
// no diffing against live rows at plan time: Plan is schema-only, and
// the table may not even exist yet on a fresh database (the CREATE
// TABLE from the same plan lands first, in the same transaction).
//
// Because the op is always emitted, it is always reported in plan
// output — even when it will match nothing. Read "rename rows …"
// steps as intent ("converge these rows if present"), not as proof
// that old rows exist.
//
// internal/schemaops is not an exception here: migration.Plan counts (CountSQL) in order and leaves a rename that would change none out of the returned plan; migration.Plan still emits DDL the same way.

// Assignment is one column=value pair in a RenameRows match or set
// list. Value is the DSL spelling; SQL() emits it as a string
// literal, which Postgres coerces to the column's type.
type Assignment struct {
	Column string
	Value  string
}

// RenameRows rewrites the rows of one table from old values to new
// values: UPDATE <table> SET <set...> WHERE <match... ANDed>.
type RenameRows struct {
	// Table is the physical SQL table name (ticket kinds resolve to
	// their `_data` extension tables at plan time).
	Table string
	// Match lists the WHERE pairs, ANDed. Non-empty by
	// construction — the parser rejects an unguarded rename.
	Match []Assignment
	// Set lists the SET pairs. Non-empty; never touches the
	// primary key (parser-enforced).
	Set []Assignment
	// Since is the release annotation from the directive, carried
	// for plan readability. Empty when the author omitted it.
	Since string
	// Rows is how many rows CountSQL counted at plan time, in order after earlier renames. Only valid when Counted is true.
	Rows int64
	// Counted reports whether Rows was set by plan-time counting. Uncounted renames render without a row suffix.
	Counted bool
}

func (o RenameRows) SQL() string {
	sets := make([]string, 0, len(o.Set))
	for _, a := range o.Set {
		sets = append(sets, quoteIdent(a.Column)+" = "+quoteLiteral(a.Value))
	}
	wheres := make([]string, 0, len(o.Match))
	for _, a := range o.Match {
		wheres = append(wheres, quoteIdent(a.Column)+" = "+quoteLiteral(a.Value))
	}
	return "UPDATE " + quoteIdent(o.Table) +
		" SET " + strings.Join(sets, ", ") +
		" WHERE " + strings.Join(wheres, " AND ")
}

// CountSQL returns SELECT count(*) for the rows SQL() would change right now: same table and same WHERE. Zero means settled. Read-only.
func (o RenameRows) CountSQL() string {
	wheres := make([]string, 0, len(o.Match))
	for _, a := range o.Match {
		wheres = append(wheres, quoteIdent(a.Column)+" = "+quoteLiteral(a.Value))
	}
	return "SELECT count(*) FROM " + quoteIdent(o.Table) +
		" WHERE " + strings.Join(wheres, " AND ")
}

func (o RenameRows) Description() string {
	pairs := func(as []Assignment) string {
		parts := make([]string, 0, len(as))
		for _, a := range as {
			parts = append(parts, a.Column+"="+a.Value)
		}
		return strings.Join(parts, " ")
	}
	d := "rename rows " + o.Table + " " + pairs(o.Match) + " → " + pairs(o.Set)
	if o.Since != "" {
		d += " [since " + o.Since + "]"
	}
	if o.Counted && o.Rows > 0 {
		d += fmt.Sprintf(" (%d rows)", o.Rows)
	}
	return d
}

// Destructive is always false. The reasoning is deliberate: the
// directive in the merged DSL — reviewed in git, applied by an
// operator holding the DDL privilege — IS the authorization, and the
// statement is conditional (a no-op when rows already converged).
// Marking it destructive would force --allow-destructive on every
// apply forever, since the op is emitted unconditionally; operators
// would learn to always pass the flag, which is a worse posture than
// treating declared, conditional row convergence as safe.
func (o RenameRows) Destructive() bool { return false }

// Standing reports that the op is standing: it is emitted on every plan
// and matches no row once the rows have converged, so its presence in a
// plan says nothing changed. It is an optional interface, not part of
// Op; schemaops reads it to tell a plan's changes from its standing
// intent.
func (o RenameRows) Standing() bool { return true }

// RenameOps builds one RenameRows op per rename directive in s, in
// DSL declaration order. Table names resolve through the IR table's
// SQLName so `rename Bugs` targets the physical extension table. A
// table the IR does not know falls back to lower-casing (the parser
// rejects unknown tables in real flow; the fallback keeps
// hand-built test schemas usable).
//
// A rename block with only `column` lines and no match/set pairs
// contributes no RenameRows op — there are no rows to converge.
func RenameOps(s ir.Schema) []Op {
	var ops []Op
	for _, r := range s.Renames {
		if len(r.Match) == 0 || len(r.Set) == 0 {
			continue
		}
		table := strings.ToLower(r.Table)
		if t, ok := s.Tables[r.Table]; ok {
			table = t.SQLName()
		}
		match := make([]Assignment, 0, len(r.Match))
		for _, a := range r.Match {
			match = append(match, Assignment{Column: a.Column, Value: a.Value})
		}
		set := make([]Assignment, 0, len(r.Set))
		for _, a := range r.Set {
			set = append(set, Assignment{Column: a.Column, Value: a.Value})
		}
		ops = append(ops, RenameRows{
			Table: table,
			Match: match,
			Set:   set,
			Since: r.Since,
		})
	}
	return ops
}

// Column renames: the RENAME COLUMN half of a `rename Table { ... }`
// DSL block.
//
// A `column <old> <new>` line declares that a column of the block's
// table was once called `old` and is now called `new`. The planner
// runs ColumnRenameOps as a pre-pass between Introspect and Diff: for
// each line whose physical table in `current` still has `From` and
// lacks `To`, it emits one RenameColumn op and rewrites the
// introspected table — the column itself plus the column name inside
// that table's indexes, FKs, checks and PK — to `To`, so Diff sees
// no drop and no add for that column. A line whose table lacks
// `From`, or already has `To`, emits nothing: converged.
//
// Ticket kinds resolve to their `_data` extension tables exactly as
// RenameOps does. The returned Schema is `current` with every
// emitted rename applied (deep-copied; `current` is untouched) so
// Plan can diff desired against it. The ops come first in the plan,
// before every Diff op; the row-rename UPDATEs still append after
// all DDL.
//
// Index, FK and check *names* embed the column name
// (`<table>_<col>_idx`, `<table>_<col>_fkey`, ...). After rewriting
// the column references the pre-pass adopts the desired names for
// the rewritten objects (matched by shape against BuildDesired), so
// Diff emits nothing for them: a pure column rename plans as exactly
// one non-destructive op. Without the directive the same schema
// still plans as drop+add behind the destructive gate — detection
// is declared, never inferred.
func ColumnRenameOps(s ir.Schema, current Schema) ([]Op, Schema) {
	desired := BuildDesired(s)
	out := CopySchema(current)
	var ops []Op
	for _, r := range s.Renames {
		phys := strings.ToLower(r.Table)
		if t, ok := s.Tables[r.Table]; ok {
			phys = t.SQLName()
		}
		desTbl := desired.FindTable(phys)
		for _, cr := range r.Columns {
			curTbl := out.FindTable(phys)
			if curTbl == nil || desTbl == nil {
				continue
			}
			if curTbl.FindColumn(cr.From) == nil {
				continue
			}
			if curTbl.FindColumn(cr.To) != nil {
				continue
			}
			ops = append(ops, RenameColumn{Table: phys, From: cr.From, To: cr.To})
			renameColumnInTable(curTbl, desTbl, cr.From, cr.To)
			// Other tables may reference the renamed column through
			// a foreign key (child.col -> parent.old). Postgres
			// carries those along on RENAME COLUMN, so rewrite the
			// introspected side the same way Diff would see it
			// after the rename.
			for ti := range out.Tables {
				if out.Tables[ti].Name == phys {
					continue
				}
				for fi := range out.Tables[ti].ForeignKeys {
					fk := &out.Tables[ti].ForeignKeys[fi]
					if fk.RefTable != phys {
						continue
					}
					for ci := range fk.RefColumns {
						if fk.RefColumns[ci] == cr.From {
							fk.RefColumns[ci] = cr.To
						}
					}
				}
			}
		}
	}
	sortSchema(&out)
	return ops, out
}

// renameColumnInTable rewrites one column name inside a single
// introspected table: the column itself, the PK column list, every
// index column reference (including searchable expression text),
// every local FK column (and a self-referencing RefColumn), and
// every check expression. Constraint and index *names* that match
// the desired shape are then adopted from desTbl so Diff — which
// compares by name — sees them as unchanged.
func renameColumnInTable(curTbl, desTbl *Table, old, new string) {
	for i := range curTbl.Columns {
		if curTbl.Columns[i].Name == old {
			curTbl.Columns[i].Name = new
		}
	}
	if curTbl.PrimaryKey != nil {
		for i := range curTbl.PrimaryKey.Columns {
			if curTbl.PrimaryKey.Columns[i] == old {
				curTbl.PrimaryKey.Columns[i] = new
			}
		}
	}
	for i := range curTbl.Indexes {
		idx := &curTbl.Indexes[i]
		for j := range idx.Columns {
			if idx.Columns[j].Name == old {
				idx.Columns[j].Name = new
			}
			if idx.Columns[j].Expression != "" {
				idx.Columns[j].Expression = renameIdentInExpr(idx.Columns[j].Expression, old, new)
			}
		}
		if want := findDesiredIndex(desTbl, idx); want != nil {
			idx.Name = want.Name
		}
	}
	for i := range curTbl.ForeignKeys {
		fk := &curTbl.ForeignKeys[i]
		for j := range fk.Columns {
			if fk.Columns[j] == old {
				fk.Columns[j] = new
			}
		}
		if fk.RefTable == curTbl.Name {
			for j := range fk.RefColumns {
				if fk.RefColumns[j] == old {
					fk.RefColumns[j] = new
				}
			}
		}
		if want := findDesiredForeignKey(desTbl, fk); want != nil {
			fk.Name = want.Name
		}
	}
	for i := range curTbl.Checks {
		ck := &curTbl.Checks[i]
		ck.Expr = renameIdentInExpr(ck.Expr, old, new)
		if want := findDesiredCheck(desTbl, ck); want != nil {
			ck.Name = want.Name
		}
	}
}

// findDesiredIndex returns the desired index with the same shape as
// cur (method, uniqueness, predicate, columns, opclasses), ignoring
// the name — or nil when no desired index matches (drift the DSL
// does not own; leave its name alone so Diff still reports it).
func findDesiredIndex(desTbl *Table, cur *Index) *Index {
	for i := range desTbl.Indexes {
		d := &desTbl.Indexes[i]
		if d.Method == cur.Method && d.Unique == cur.Unique && d.Where == cur.Where &&
			indexColumnsEqual(d.Columns, cur.Columns) && opclassesEqual(d.Opclasses, cur.Opclasses, len(cur.Columns)) {
			return d
		}
	}
	return nil
}

// findDesiredForeignKey returns the desired FK with the same shape
// as cur (columns, referenced table/columns, actions), ignoring the
// name — or nil when nothing matches.
func findDesiredForeignKey(desTbl *Table, cur *ForeignKey) *ForeignKey {
	for i := range desTbl.ForeignKeys {
		d := &desTbl.ForeignKeys[i]
		if stringsEqual(d.Columns, cur.Columns) && d.RefTable == cur.RefTable &&
			stringsEqual(d.RefColumns, cur.RefColumns) &&
			normAction(d.OnDelete) == normAction(cur.OnDelete) &&
			normAction(d.OnUpdate) == normAction(cur.OnUpdate) {
			return d
		}
	}
	return nil
}

// findDesiredCheck returns the desired check whose expression is
// canonically equal to cur's (see checkEqual), ignoring the name —
// or nil when nothing matches.
func findDesiredCheck(desTbl *Table, cur *Check) *Check {
	for i := range desTbl.Checks {
		if checkEqual(desTbl.Checks[i], *cur) {
			return &desTbl.Checks[i]
		}
	}
	return nil
}

func indexColumnsEqual(a, b []IndexColumn) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// renameIdentInExpr replaces whole-identifier occurrences of old with
// new in a SQL expression fragment (check predicate, index
// expression). Only bare identifier characters delimit a match, so
// `order` does not rewrite `orders` and `"old"` still rewrites
// (the quote delimits).
func renameIdentInExpr(expr, old, new string) string {
	var b strings.Builder
	i := 0
	for i < len(expr) {
		if isIdentByte(expr[i]) {
			j := i
			for j < len(expr) && isIdentByte(expr[j]) {
				j++
			}
			if expr[i:j] == old {
				b.WriteString(new)
			} else {
				b.WriteString(expr[i:j])
			}
			i = j
		} else {
			b.WriteByte(expr[i])
			i++
		}
	}
	return b.String()
}

// isIdentByte reports whether b may appear in a bare SQL identifier.
func isIdentByte(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// quoteLiteral renders v as a Postgres string literal. Values arrive
// from the DSL after parser validation (bare identifier or quoted
// string); quoting here is escaping, not validation.
func quoteLiteral(v string) string {
	return "'" + strings.ReplaceAll(v, "'", "''") + "'"
}
