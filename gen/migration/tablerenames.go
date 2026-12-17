package migration

import (
	"fmt"
	"strings"

	"example.com/omni/gen/ir"
)

// Table renames: the DDL half of a `rename NewName { table <OldName> ... }`
// DSL block.
//
// A `table <OldName>` line declares that the block's table was once
// known by OldName and that the physical table must be renamed in
// place rather than dropped and recreated — so the table's rows, and
// for a ticket kind its tickets, comments, links, and history, keep
// their ids. The planner runs TableRenameOps as a pre-pass between
// Introspect and ColumnRenameOps: for each table rename whose old
// physical name still exists in `current`, it emits one RenameTable
// op, the constraint and index renames that adopt the desired names
// (constraint and index names embed the table name), and — when the
// old table had the ticket `_data` shape — a DropView for the old
// bare view name, then rewrites the introspected schema: the table
// entry itself (Name), its constraint and index names, and every FK's
// RefTable pointing at the old table — to the new shape, so Diff
// sees no drop and no add. The pass runs in two phases: every
// table's Name and every FK RefTable pointing at a renamed table are
// rewritten FIRST, for all renames, before any constraint/index
// pairing — so a self-referencing FK, or an FK from a table renamed
// first to a table renamed later, already points at the new name
// when its constraints are paired, and matches its desired
// counterpart: it renames instead of diffing as drop+add.
//
// When the renamed table is a ticket kind, the kind's identity lives
// in more places than the table: TableRenameOps also returns the
// identity ops — row-rename UPDATEs moving the kind name on ticket
// rows (tickets.kind), workflow and state registration rows
// (workflowstates.ticket_kind), role permissions (rolepermissions.resource),
// and RewriteText ops replacing the kind name and its GraphQL field
// inside the free text saved views and board layouts store. Plan
// places them after all DDL, in the same apply transaction, so
// tickets, comments, links and history keep their ids and stay
// attached. The GraphQL view follows the new name because it is
// generated from the DSL.
//
// A rename whose old physical name is absent emits nothing: on a
// fresh database the same plan's CreateTable builds the table under
// the new name, and the identity row renames match zero rows. Both
// old candidates present (the `_data` extension table and the bare
// old name) is ambiguous — the pre-pass fails naming the relations.
// Old and new both present is a collision — the pre-pass fails
// naming both tables. Either way, before anything is changed.
//
// Ticket kinds resolve to their `_data` extension tables exactly as
// RenameOps does. The returned Schema is `current` with every
// emitted rename applied (deep-copied; `current` is untouched) so
// Plan can diff desired against it. The DDL ops come first in the
// plan, before every other op; the identity row renames append after
// all DDL, before the directive's own row renames.
func TableRenameOps(s ir.Schema, current Schema) (ddl []Op, identity []Op, rewritten Schema, err error) {
	desired := BuildDesired(s)
	out := CopySchema(current)
	// Phase 1: resolve and validate every table rename. A rename
	// whose old physical name is absent emits nothing; an ambiguous
	// old name (bare and `_data` both present) or a collision (old
	// and new both present) stops the plan before anything changes.
	type pending struct {
		r        ir.RenameDef
		curTbl   *Table
		desTbl   *Table
		oldPhys  string
		newPhys  string
		hasData  bool
		isTicket bool
	}
	var pendings []pending
	for _, r := range s.Renames {
		if r.OldTable == "" {
			continue
		}
		newTbl, ok := s.Tables[r.Table]
		if !ok {
			continue
		}
		newPhys := newTbl.SQLName()
		oldLower := strings.ToLower(r.OldTable)
		oldData := oldLower + "_data"
		hasData := current.FindTable(oldData) != nil
		hasBare := current.FindTable(oldLower) != nil
		if !hasData && !hasBare {
			continue
		}
		if hasData && hasBare {
			return nil, nil, Schema{}, fmt.Errorf("rename %q: both %q and %q exist — the old table's name is ambiguous", r.Table, oldData, oldLower)
		}
		oldPhys := oldPhysOf(hasData, oldLower, oldData)
		if current.FindTable(newPhys) != nil {
			return nil, nil, Schema{}, fmt.Errorf("rename %q: both the old table %q and the rename target %q exist — the rename cannot proceed", r.Table, oldPhys, newPhys)
		}
		curTbl := out.FindTable(oldPhys)
		desTbl := desired.FindTable(newPhys)
		if curTbl == nil || desTbl == nil {
			continue
		}
		pendings = append(pendings, pending{
			r:        r,
			curTbl:   curTbl,
			desTbl:   desTbl,
			oldPhys:  oldPhys,
			newPhys:  newPhys,
			hasData:  hasData,
			isTicket: newTbl.Ticket != nil,
		})
	}
	// Phase 2: set every renamed table's new name and rewrite every
	// FK reference to a renamed table BEFORE any pairing. PG carries
	// FKs along on RENAME, and the desired side already carries the
	// new RefTable, so a self-referencing FK — or an FK from a table
	// renamed first to a table renamed later — must already point at
	// the new name when its constraints are paired, or it would diff
	// as drop+add instead of renaming.
	for _, p := range pendings {
		p.curTbl.Name = p.newPhys
		for ti := range out.Tables {
			for fi := range out.Tables[ti].ForeignKeys {
				fk := &out.Tables[ti].ForeignKeys[fi]
				if fk.RefTable == p.oldPhys {
					fk.RefTable = p.newPhys
				}
			}
		}
	}
	// Phase 3: emit the DDL ops, adopting the desired names for the
	// renamed tables' constraints and indexes, and collect the
	// ticket kind's identity row renames.
	for _, p := range pendings {
		ddl = append(ddl, RenameTable{From: p.oldPhys, To: p.newPhys})
		if p.hasData {
			// The old kind's read view rebinds to the renamed
			// extension table on its own; drop it so the dead kind
			// name stops serving the same data. GenerateTicketViewDDL
			// recreates the view under the new name after the plan.
			ddl = append(ddl, DropView{Name: strings.ToLower(p.r.OldTable)})
		}
		ddl = append(ddl, renameTableObjects(p.curTbl, p.desTbl, p.newPhys, p.r.Columns)...)
		if p.isTicket || p.hasData {
			identity = append(identity, ticketKindIdentityOps(s, out, p.r, strings.ToLower(p.r.OldTable), strings.ToLower(p.r.Table))...)
		}
	}
	sortSchema(&out)
	return ddl, identity, out, nil
}

func oldPhysOf(hasData bool, oldLower, oldData string) string {
	if hasData {
		return oldData
	}
	return oldLower
}

// ticketKindIdentityOps returns the row-rename UPDATEs that move a
// renamed ticket kind's identity wherever core stores it: the kind
// name on ticket rows (tickets.kind), workflow and state registration
// rows (workflowstates.ticket_kind), and role permissions
// (rolepermissions.resource), plus RewriteText ops replacing the kind
// name and its GraphQL field in the free text saved views and board
// layouts store. Each equality op stands on its own — on a database
// whose rows already converged it matches zero rows. Ops whose table
// the schema does not have are skipped.
func ticketKindIdentityOps(s ir.Schema, out Schema, r ir.RenameDef, oldLower, newLower string) []Op {
	var ops []Op
	anchor := "tickets"
	if t, ok := s.Tables[ir.TicketAnchorTable]; ok {
		anchor = t.SQLName()
	}
	if out.FindTable(anchor) != nil {
		ops = append(ops, RenameRows{
			Table: anchor,
			Match: []Assignment{{Column: "kind", Value: oldLower}},
			Set:   []Assignment{{Column: "kind", Value: newLower}},
			Since: r.Since,
		})
	}
	if out.FindTable("workflowstates") != nil {
		ops = append(ops, RenameRows{
			Table: "workflowstates",
			Match: []Assignment{{Column: "ticket_kind", Value: oldLower}},
			Set:   []Assignment{{Column: "ticket_kind", Value: newLower}},
			Since: r.Since,
		})
	}
	if out.FindTable("rolepermissions") != nil {
		ops = append(ops, RenameRows{
			Table: "rolepermissions",
			Match: []Assignment{{Column: "resource", Value: oldLower}},
			Set:   []Assignment{{Column: "resource", Value: newLower}},
			Since: r.Since,
		})
	}
	// Saved views and board layouts store text omni never parses; a
	// view or layout naming the kind or its GraphQL field keeps the
	// old name after the rename unless the text is rewritten. Rows
	// keep their ids: replace() in place, no delete+insert.
	replaces := []TextReplacement{
		{From: r.OldTable, To: r.Table},
		{From: oldLower, To: newLower},
		{From: lowerFirst(r.OldTable), To: lowerFirst(r.Table)},
	}
	for _, tw := range []struct{ table, column string }{
		{"savedviews", "name"},
		{"savedviews", "title"},
		{"savedviews", "source"},
		{"savedboardlayouts", "layout"},
	} {
		if out.FindTable(tw.table) == nil {
			continue
		}
		ops = append(ops, RewriteText{
			Table:    tw.table,
			Column:   tw.column,
			Replaces: replaces,
		})
	}
	return ops
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

// TextReplacement is one from→to identifier pair inside a RewriteText.
type TextReplacement struct {
	From string
	To   string
}

// RewriteText replaces identifier occurrences inside the free text a
// row stores (a saved view's file text, a board layout's encoded
// text): UPDATE <table> SET <column> = replace(..., from, to) per
// pair. Emitted only while a ticket-kind table rename is in flight;
// replace() is the guard — once the text converged it matches nothing
// and the row keeps its id.
type RewriteText struct {
	Table    string
	Column   string
	Replaces []TextReplacement
}

func (o RewriteText) SQL() string {
	expr := quoteIdent(o.Column)
	for _, rep := range o.Replaces {
		expr = "replace(" + expr + ", " + quoteLiteral(rep.From) + ", " + quoteLiteral(rep.To) + ")"
	}
	return "UPDATE " + quoteIdent(o.Table) + " SET " + quoteIdent(o.Column) + " = " + expr
}

func (o RewriteText) Description() string {
	parts := make([]string, 0, len(o.Replaces))
	for _, rep := range o.Replaces {
		parts = append(parts, rep.From+"→"+rep.To)
	}
	return "rename text " + o.Table + "." + o.Column + " " + strings.Join(parts, " ")
}

func (o RewriteText) Destructive() bool { return false }

// renameTableObjects adopts the desired names for a renamed table's
// constraints and indexes, emitting one rename op per name that
// actually moves. Pairing is by shape (the same matchers
// ColumnRenameOps uses), never by name: constraint and index names
// embed the table name, so a table rename moves every desired name
// at once. When the same block also renames columns, the current
// shapes are compared under the names the columns will have (cols
// mapped), so an index, check or FK whose shape includes a renamed
// column still pairs with its desired counterpart and is physically
// renamed here — ColumnRenameOps runs after this pass and would
// otherwise adopt the desired name in the introspected schema only,
// leaving the database on the stale name and the next plan seeing
// drop+add drift. A current object with no desired counterpart
// keeps its name — Diff reports it as drift to remove, and an
// undeclared rename stays drop+add behind the destructive gate.
func renameTableObjects(curTbl, desTbl *Table, newPhys string, cols []ir.ColumnRename) []Op {
	var ops []Op
	colMap := make(map[string]string, len(cols))
	for _, c := range cols {
		colMap[strings.ToLower(c.From)] = strings.ToLower(c.To)
	}
	oldPkName := ""
	if curTbl.PrimaryKey != nil {
		oldPkName = curTbl.PrimaryKey.Name
		if desTbl.PrimaryKey != nil &&
			stringsEqual(mapColumnNames(curTbl.PrimaryKey.Columns, colMap), desTbl.PrimaryKey.Columns) &&
			curTbl.PrimaryKey.Name != desTbl.PrimaryKey.Name {
			ops = append(ops, RenameConstraint{Table: newPhys, From: oldPkName, To: desTbl.PrimaryKey.Name})
			curTbl.PrimaryKey.Name = desTbl.PrimaryKey.Name
		}
	}
	for i := range curTbl.ForeignKeys {
		fk := &curTbl.ForeignKeys[i]
		shaped := *fk
		shaped.Columns = mapColumnNames(fk.Columns, colMap)
		if fk.RefTable == curTbl.Name {
			shaped.RefColumns = mapColumnNames(fk.RefColumns, colMap)
		}
		if want := findDesiredForeignKey(desTbl, &shaped); want != nil && want.Name != fk.Name {
			ops = append(ops, RenameConstraint{Table: newPhys, From: fk.Name, To: want.Name})
			fk.Name = want.Name
		}
	}
	for i := range curTbl.Checks {
		ck := &curTbl.Checks[i]
		shaped := *ck
		shaped.Expr = renameIdentsInExpr(ck.Expr, cols)
		if want := findDesiredCheck(desTbl, &shaped); want != nil && want.Name != ck.Name {
			ops = append(ops, RenameConstraint{Table: newPhys, From: ck.Name, To: want.Name})
			ck.Name = want.Name
		}
	}
	for i := range curTbl.Indexes {
		idx := &curTbl.Indexes[i]
		if idx.Name == oldPkName {
			// The index backing the PK carries the constraint's
			// name; RENAME CONSTRAINT moved it already.
			continue
		}
		shaped := *idx
		shaped.Columns = make([]IndexColumn, len(idx.Columns))
		for j := range idx.Columns {
			shaped.Columns[j] = idx.Columns[j]
			if to, ok := colMap[idx.Columns[j].Name]; ok {
				shaped.Columns[j].Name = to
			}
			if idx.Columns[j].Expression != "" {
				shaped.Columns[j].Expression = renameIdentsInExpr(idx.Columns[j].Expression, cols)
			}
		}
		if want := findDesiredIndex(desTbl, &shaped); want != nil && want.Name != idx.Name {
			ops = append(ops, RenameIndex{From: idx.Name, To: want.Name})
			idx.Name = want.Name
		}
	}
	return ops
}

// mapColumnNames returns names with every entry the block renames
// mapped to its new name; the input slice is not modified.
func mapColumnNames(names []string, colMap map[string]string) []string {
	if len(colMap) == 0 {
		return names
	}
	out := make([]string, len(names))
	for i, n := range names {
		if to, ok := colMap[n]; ok {
			out[i] = to
		} else {
			out[i] = n
		}
	}
	return out
}

// renameIdentsInExpr rewrites every column the block renames inside
// a SQL expression fragment (check predicate, index expression), in
// declaration order.
func renameIdentsInExpr(expr string, cols []ir.ColumnRename) string {
	for _, c := range cols {
		expr = renameIdentInExpr(expr, strings.ToLower(c.From), strings.ToLower(c.To))
	}
	return expr
}
