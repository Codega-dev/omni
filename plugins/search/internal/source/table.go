package source

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
)

// ErrNotAuthorized marks a refusal because the plugin lacks the read grant on
// a table (the operator has not approved it, or revoked it). The manager
// treats it as "this source's rows must leave the index".
var ErrNotAuthorized = errors.New("not authorized")

// tablePageSize is the explicit page size of a table listing; a list field
// with no limit is unbounded.
const tablePageSize = 1000

// RowType is the Item.Type of a table row: rendered text blocks, parsed as
// plain text.
const RowType = "row"

// TableDriver indexes the rows of one opted-in @scoped table: one document per
// row, one block of text per searchable, non-hidden column.
//
// Location keys:
//
//	table — the DSL table name, e.g. "acme_Notes"
//
// The index is a privileged copy of every group's rows, so the driver fails
// closed: each Item carries the row's group as its only principal.
//
// **invariant:** every Item returned from List or Item has non-empty
// Principals. A row with no group is skipped, never indexed without a
// restriction (empty principals mean "visible to everyone who can see the
// source").
type TableDriver struct {
	spec  Spec
	table string
	query QueryFunc
	dsl   DSLFunc
}

// NewTableDriver builds a table driver.
func NewTableDriver(s Spec, query QueryFunc, dsl DSLFunc) *TableDriver {
	return &TableDriver{spec: s, table: s.Location["table"], query: query, dsl: dsl}
}

// ItemEventField is the table's own subscription field.
func (d *TableDriver) ItemEventField() string { return lowerFirst(d.table) + "Events" }

// tableShape is what one reading of the DSL says about the table.
type tableShape struct {
	def        ir.TableDef
	columns    []ir.FieldDef // searchable, not hidden, declaration order
	idIsText   bool
	timestamps bool
}

// shape fetches and parses the DSL and validates the table. It runs on every
// List/Item so a schema change takes effect at the next sweep.
func (d *TableDriver) shape(ctx context.Context) (tableShape, error) {
	src, err := d.dsl(ctx)
	if err != nil {
		return tableShape{}, fmt.Errorf("source %q: fetch schema: %w", d.spec.ID, err)
	}
	sch, err := parser.Parse("schema.dsl", []byte(src))
	if err != nil {
		return tableShape{}, fmt.Errorf("source %q: parse schema: %w", d.spec.ID, err)
	}
	return tableShapeOf(d.spec.ID, d.table, sch)
}

func tableShapeOf(sourceID, name string, sch ir.Schema) (tableShape, error) {
	t, ok := sch.Tables[name]
	if !ok {
		return tableShape{}, fmt.Errorf("source %q: table %q does not exist in the schema; "+
			"fix location.table (group tables are named <handle>_<Table>) or create the table", sourceID, name)
	}
	if !t.Directives.Scoped {
		return tableShape{}, fmt.Errorf("source %q: table %q is not @scoped; only @scoped tables can be indexed "+
			"because row visibility is the row's group", sourceID, name)
	}
	if t.Directives.Personal != "" {
		return tableShape{}, fmt.Errorf("source %q: table %q is @personal; personal rows belong to one user and cannot be indexed — remove the source", sourceID, name)
	}
	if t.Directives.Permissions != nil {
		return tableShape{}, fmt.Errorf("source %q: table %q carries @permissions; its rows have their own access rules, which the index cannot mirror — remove the source", sourceID, name)
	}
	for _, f := range t.Fields {
		if f.ABACTarget {
			return tableShape{}, fmt.Errorf("source %q: table %q has abac column %q; attribute-based rows cannot be indexed — remove the source or the abac modifier", sourceID, name, f.Name)
		}
	}
	if _, ok := t.FieldsByName["group_id"]; !ok {
		return tableShape{}, fmt.Errorf("source %q: table %q has no group_id column; add `group_id uuid ->Groups.id`", sourceID, name)
	}
	sh := tableShape{def: t, timestamps: t.Directives.Timestamps}
	for _, f := range t.Fields {
		if f.Searchable && !f.Hidden && f.Type.Base == "text" {
			sh.columns = append(sh.columns, f)
		}
	}
	if len(sh.columns) == 0 {
		return tableShape{}, fmt.Errorf("source %q: table %q has no searchable text column; mark the columns to index with the `searchable` modifier (and not `hidden`)", sourceID, name)
	}
	if id, ok := t.FieldsByName["id"]; ok {
		sh.idIsText = id.Type.Base == "uuid" || id.Type.Base == "text"
	} else {
		sh.idIsText = true
	}
	return sh, nil
}

// gql turns a snake_case column into its GraphQL field name.
func gql(snake string) string {
	parts := strings.Split(snake, "_")
	out := parts[0]
	for _, p := range parts[1:] {
		if p != "" {
			out += strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return out
}

func lowerFirst(s string) string {
	if s != "" && s[0] >= 'A' && s[0] <= 'Z' {
		return string(s[0]+'a'-'A') + s[1:]
	}
	return s
}

func (sh tableShape) idLiteral(id string) string {
	if sh.idIsText {
		return strconv.Quote(id)
	}
	return id
}

// metaFields is the selection used by listings and single-item lookups.
func (sh tableShape) metaFields() string {
	f := "id groupId"
	if sh.timestamps {
		f += " updatedAt"
	}
	return f
}

// wrapQueryErr maps a server refusal to ErrNotAuthorized.
func wrapQueryErr(sourceID, table string, err error) error {
	if strings.Contains(strings.ToLower(err.Error()), "not authorized") {
		return fmt.Errorf("source %q: %w to read %s (an operator must approve the plugin's read and subscribe grants on %s): %v",
			sourceID, ErrNotAuthorized, table, strings.ToLower(table), err)
	}
	return fmt.Errorf("source %q: query %s: %w", sourceID, table, err)
}

func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}

func (sh tableShape) itemOf(row map[string]any) (Item, bool) {
	id, group := str(row["id"]), str(row["groupId"])
	if id == "" || group == "" {
		return Item{}, false
	}
	it := Item{ID: id, Type: RowType, Principals: []string{"group:" + group}}
	if sh.timestamps {
		it.Version = str(row["updatedAt"])
	}
	return it, true
}

// List pages through the table ordered by id, with keyset paging: each page
// asks for ids greater than the last one seen, so concurrent inserts cannot
// shift rows between pages the way offsets would.
func (d *TableDriver) List(ctx context.Context) ([]Item, error) {
	sh, err := d.shape(ctx)
	if err != nil {
		return nil, err
	}
	var items []Item
	skipped := 0
	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		filter := ""
		if after != "" {
			filter = fmt.Sprintf("filter: {id: {_gt: %s}}, ", sh.idLiteral(after))
		}
		q := fmt.Sprintf("query { %s(%sorderBy: [{field: ID, direction: ASC}], limit: %d) { %s } }",
			d.table, filter, tablePageSize, sh.metaFields())
		var out map[string][]map[string]any
		if err := d.query(ctx, q, nil, &out); err != nil {
			return nil, wrapQueryErr(d.spec.ID, d.table, err)
		}
		rows := out[d.table]
		for _, row := range rows {
			it, ok := sh.itemOf(row)
			if !ok {
				skipped++
				continue
			}
			items = append(items, it)
		}
		if len(rows) < tablePageSize {
			break
		}
		next := str(rows[len(rows)-1]["id"])
		if next == "" || next == after {
			return nil, fmt.Errorf("source %q: paging stalled at id %q", d.spec.ID, after)
		}
		after = next
	}
	if skipped > 0 {
		log.Printf("search: source %s: skipped %d row(s) of %s with no group (never indexed without a restriction)",
			d.spec.ID, skipped, d.table)
	}
	return items, nil
}

// fetchRow reads one row with the given selection; nil when it is gone.
func (d *TableDriver) fetchRow(ctx context.Context, sh tableShape, id, selection string) (map[string]any, error) {
	q := fmt.Sprintf("query { %s(filter: {id: {_eq: %s}}, limit: 1) { %s } }", d.table, sh.idLiteral(id), selection)
	var out map[string][]map[string]any
	if err := d.query(ctx, q, nil, &out); err != nil {
		return nil, wrapQueryErr(d.spec.ID, d.table, err)
	}
	rows := out[d.table]
	if len(rows) == 0 {
		return nil, nil
	}
	return rows[0], nil
}

// Item returns one row's current Item, or ok=false when the row is gone or has
// no group (and so must not be in the index).
func (d *TableDriver) Item(ctx context.Context, id string) (Item, bool, error) {
	sh, err := d.shape(ctx)
	if err != nil {
		return Item{}, false, err
	}
	row, err := d.fetchRow(ctx, sh, id, sh.metaFields())
	if err != nil || row == nil {
		return Item{}, false, err
	}
	it, ok := sh.itemOf(row)
	return it, ok, nil
}

// Read renders one block per indexed column, "<column>: <value>", separated by
// a blank line, skipping empty values. A vanished row returns no content,
// which the sweep treats as "drop it".
func (d *TableDriver) Read(ctx context.Context, id string) ([]byte, error) {
	sh, err := d.shape(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(sh.columns))
	for i, c := range sh.columns {
		names[i] = gql(c.Name)
	}
	row, err := d.fetchRow(ctx, sh, id, strings.Join(names, " "))
	if err != nil || row == nil {
		return nil, err
	}
	var blocks []string
	for i, c := range sh.columns {
		v := strings.TrimSpace(str(row[names[i]]))
		if v == "" {
			continue
		}
		blocks = append(blocks, c.Name+": "+v)
	}
	return []byte(strings.Join(blocks, "\n\n")), nil
}
