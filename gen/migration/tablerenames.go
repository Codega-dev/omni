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
// entry itself, its constraint and index names, and every FK's
// RefTable pointing at the old table — to the new shape, so Diff
// sees no drop and no add.
//
// A rename whose old physical name is absent emits nothing: on a
// fresh database the same plan's CreateTable builds the table under
// the new name, and the identity row renames match zero rows. Both
// old candidates present (the `_data` extension table and the bare
// old name), or the new name already taken, is ambiguous or
// colliding — the pre-pass fails naming the relations, before
// anything is changed.
//
// Ticket kinds resolve to their `_data` extension tables exactly as
// RenameOps does. The returned Schema is `current` with every
// emitted rename applied (deep-copied; `current` is untouched) so
// Plan can diff desired against it. The ops come first in the plan,
// before every other op; the row-rename UPDATEs still append after
// all DDL.
func TableRenameOps(s ir.Schema, current Schema) ([]Op, Schema, error) {
	desired := BuildDesired(s)
	out := CopySchema(current)
	var ops []Op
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
			return nil, Schema{}, fmt.Errorf("rename %q: both %q and %q exist — the old table's name is ambiguous", r.Table, oldData, oldLower)
		}
		if current.FindTable(newPhys) != nil {
			return nil, Schema{}, fmt.Errorf("rename %q: the rename target %q already exists", r.Table, newPhys)
		}
		oldPhys := oldLower
		if hasData {
			oldPhys = oldData
		}
		curTbl := out.FindTable(oldPhys)
		desTbl := desired.FindTable(newPhys)
		if curTbl == nil || desTbl == nil {
			continue
		}
		ops = append(ops, RenameTable{From: oldPhys, To: newPhys})
		if hasData {
			// The old kind's read view rebinds to the renamed
			// extension table on its own; drop it so the dead kind
			// name stops serving the same data. GenerateTicketViewDDL
			// recreates the view under the new name after the plan.
			ops = append(ops, DropView{Name: oldLower})
		}
		ops = append(ops, renameTableObjects(curTbl, desTbl, newPhys)...)
		curTbl.Name = newPhys
		// FKs anywhere in the schema that reference the old table
		// (including a self-reference): PG carries them along on
		// RENAME, so rewrite the introspected side the same way Diff
		// would see it after the rename.
		for ti := range out.Tables {
			for fi := range out.Tables[ti].ForeignKeys {
				fk := &out.Tables[ti].ForeignKeys[fi]
				if fk.RefTable == oldPhys {
					fk.RefTable = newPhys
				}
			}
		}
	}
	sortSchema(&out)
	return ops, out, nil
}

// renameTableObjects adopts the desired names for a renamed table's
// constraints and indexes, emitting one rename op per name that
// actually moves. Pairing is by shape (the same matchers
// ColumnRenameOps uses), never by name: constraint and index names
// embed the table name, so a table rename moves every desired name
// at once. A current object with no desired counterpart keeps its
// name — Diff reports it as drift to remove, and an undeclared
// rename stays drop+add behind the destructive gate.
func renameTableObjects(curTbl, desTbl *Table, newPhys string) []Op {
	var ops []Op
	oldPkName := ""
	if curTbl.PrimaryKey != nil {
		oldPkName = curTbl.PrimaryKey.Name
		if desTbl.PrimaryKey != nil &&
			stringsEqual(curTbl.PrimaryKey.Columns, desTbl.PrimaryKey.Columns) &&
			curTbl.PrimaryKey.Name != desTbl.PrimaryKey.Name {
			ops = append(ops, RenameConstraint{Table: newPhys, From: oldPkName, To: desTbl.PrimaryKey.Name})
			curTbl.PrimaryKey.Name = desTbl.PrimaryKey.Name
		}
	}
	for i := range curTbl.ForeignKeys {
		fk := &curTbl.ForeignKeys[i]
		if want := findDesiredForeignKey(desTbl, fk); want != nil && want.Name != fk.Name {
			ops = append(ops, RenameConstraint{Table: newPhys, From: fk.Name, To: want.Name})
			fk.Name = want.Name
		}
	}
	for i := range curTbl.Checks {
		ck := &curTbl.Checks[i]
		if want := findDesiredCheck(desTbl, ck); want != nil && want.Name != ck.Name {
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
		if want := findDesiredIndex(desTbl, idx); want != nil && want.Name != idx.Name {
			ops = append(ops, RenameIndex{From: idx.Name, To: want.Name})
			idx.Name = want.Name
		}
	}
	return ops
}