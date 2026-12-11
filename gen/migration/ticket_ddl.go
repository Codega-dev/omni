package migration

import (
	"strings"

	"example.com/omni/gen/ir"
)

// GenerateTicketViewDDL returns the post-migration SQL that (re)creates
// each ticket kind's read view: the bare lower-cased kind name selecting
// the anchor row joined 1:1 with the kind's `_data` extension row. The
// engine's flattened TableDef reads through this view, which is why the
// extension's physical table cedes the bare name (ir.TableDef.SQLName).
//
// DROP VIEW IF EXISTS + CREATE VIEW keeps the script idempotent across
// column-set changes (CREATE OR REPLACE VIEW rejects column removals /
// reorders). Nothing depends on these views — they exist for the engine
// and ad-hoc SQL only — so the drop is safe.
//
// Introspection never sees these views (it reads pg_class relkind='r'
// only), so the migration differ neither creates nor drops them; this
// script is the single owner.
//
// Empty schema or a schema with no ticket blocks returns "".
//
// **invariant:** every statement ends with a semicolon followed by a
// newline so callers can split the script on `;\n` if they need to
// execute statement-by-statement.
func GenerateTicketViewDDL(s ir.Schema) string {
	anchor, ok := s.Tables[ir.TicketAnchorTable]
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, name := range s.TableNames() {
		t := s.Tables[name]
		if t.Ticket == nil {
			continue
		}
		view := strings.ToLower(t.Name)
		var cols []string
		for i := range anchor.Fields {
			cols = append(cols, "a."+quoteIdent(anchor.Fields[i].Name))
		}
		for i := range t.Fields {
			if t.Fields[i].Name == "id" {
				continue // the anchor's id is the shared id
			}
			cols = append(cols, "x."+quoteIdent(t.Fields[i].Name))
		}
		b.WriteString("DROP VIEW IF EXISTS " + quoteIdent(view) + ";\n")
		b.WriteString("CREATE VIEW " + quoteIdent(view) + " AS SELECT " +
			strings.Join(cols, ", ") +
			" FROM " + quoteIdent(anchor.SQLName()) + " a JOIN " +
			quoteIdent(t.SQLName()) + " x ON x.id = a.id;\n")
	}
	return b.String()
}

// DropTicketViewsSQL lists DROP VIEW IF EXISTS for each ticket kind's read
// view. Apply runs it BEFORE the diff ops: a view selecting a dropped
// column blocks the drop, while nothing depends on the views themselves
// and the post-migration pass recreates them — so the pre-drop is safe
// and the pair keeps column removals working.
func DropTicketViewsSQL(s ir.Schema) string {
	var b strings.Builder
	for _, name := range s.TableNames() {
		t := s.Tables[name]
		if t.Ticket == nil {
			continue
		}
		b.WriteString("DROP VIEW IF EXISTS " + quoteIdent(strings.ToLower(t.Name)) + ";\n")
	}
	return b.String()
}
