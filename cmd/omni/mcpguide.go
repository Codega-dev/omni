package main

import (
	"context"
	"fmt"
	"strings"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/schemaops"
)

// makeGuide returns the schema_guide implementation. Static pages are served
// by mcpGuide exactly as before; the closure captures readDSL so computed
// pages (tables, table:<Name>) can render from the live schema.
func makeGuide(readDSL func(context.Context, string) (string, *schemaFailure)) func(context.Context, string) (string, error) {
	return func(ctx context.Context, page string) (string, error) {
		if page == "tables" {
			return guideTables(ctx, readDSL)
		}
		if strings.HasPrefix(page, "table:") {
			return guideTable(ctx, readDSL, strings.TrimSpace(strings.TrimPrefix(page, "table:")))
		}
		return mcpGuide(ctx, page)
	}
}

// liveExpandedSchema reads the merged DSL and returns the ticket-expanded
// schema, the same shape describeIR renders and the engine serves.
func liveExpandedSchema(ctx context.Context, readDSL func(context.Context, string) (string, *schemaFailure)) (parsed, expanded ir.Schema, err error) {
	if readDSL == nil {
		return ir.Schema{}, ir.Schema{}, fmt.Errorf("schema endpoints are not available")
	}
	dsl, fail := readDSL(ctx, "")
	if fail != nil {
		return ir.Schema{}, ir.Schema{}, fail.err
	}
	parsed, err = schemaops.Parse([]byte(dsl))
	if err != nil {
		return ir.Schema{}, ir.Schema{}, err
	}
	expanded = parsed
	if exp, _, expErr := engine.ExpandTicketKinds(parsed); expErr == nil {
		expanded = exp
	}
	return parsed, expanded, nil
}

// guideTables renders the "tables" page: one line per table.
func guideTables(ctx context.Context, readDSL func(context.Context, string) (string, *schemaFailure)) (string, error) {
	parsed, expanded, err := liveExpandedSchema(ctx, readDSL)
	if err != nil {
		return "", err
	}
	kinds := map[string]bool{}
	for _, name := range parsed.TableNames() {
		if parsed.Tables[name].Ticket != nil {
			kinds[name] = true
		}
	}
	var b strings.Builder
	b.WriteString("Tables in the live schema. For one table's fields and examples call schema_guide with page \"table:<Name>\".\n")
	for _, name := range expanded.TableNames() {
		t := expanded.Tables[name]
		line := name
		if kinds[name] {
			line += " [ticket kind]"
		}
		if d := oneLine(t.Description); d != "" {
			line += ": " + d
		}
		b.WriteString(line + "\n")
	}
	return b.String(), nil
}

// guideTable renders the "table:<Name>" page for one table.
func guideTable(ctx context.Context, readDSL func(context.Context, string) (string, *schemaFailure), name string) (string, error) {
	parsed, expanded, err := liveExpandedSchema(ctx, readDSL)
	if err != nil {
		return "", err
	}
	var t ir.TableDef
	found := false
	for _, n := range expanded.TableNames() {
		if strings.EqualFold(n, name) {
			t, found = expanded.Tables[n], true
			break
		}
	}
	if !found {
		return "", fmt.Errorf("unknown table %q; tables: %s", name, strings.Join(expanded.TableNames(), ", "))
	}
	if _, err := engine.BuildGraphQLSchema(parsed, engine.NewPgxSource(nil), nil, nil); err != nil {
		return "", fmt.Errorf("table %q: build GraphQL schema: %w", t.Name, err)
	}
	// Every name below follows the engine's own rules (lowerFirst for the
	// list and by-ID queries, create / update / delete plus the table
	// name); confirm each exists in the schema the engine actually built.
	gqlSchema, err := engine.BuildGraphQLSchema(parsed, engine.NewPgxSource(nil), nil, nil)
	if err != nil {
		return "", fmt.Errorf("table %q: build GraphQL schema: %w", t.Name, err)
	}
	for _, q := range []string{guideLowerFirst(t.Name), guideLowerFirst(t.Name) + "ByID"} {
		if _, ok := gqlSchema.QueryType().Fields()[q]; !ok {
			return "", fmt.Errorf("table %q: engine schema has no query %q", t.Name, q)
		}
	}
	mutations := []string{"delete" + t.Name}
	if t.File == nil {
		mutations = append([]string{"create" + t.Name, "update" + t.Name}, mutations...)
	}
	for _, m := range mutations {
		if _, ok := gqlSchema.MutationType().Fields()[m]; !ok {
			return "", fmt.Errorf("table %q: engine schema has no mutation %q", t.Name, m)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Table %s\n", t.Name)
	if d := oneLine(t.Description); d != "" {
		b.WriteString(d + "\n")
	}
	if isTicketKindTable(parsed, t.Name) {
		b.WriteString("A typed ticket kind: reads merge the Tickets anchor with this kind's columns; writes go through the kind's own mutations below.\n")
		b.WriteString("Anchor fields shared by every kind include title and description (the long-form body).\n")
	}
	if t.Directives.Scoped {
		b.WriteString("Directive @scoped: rows belong to one group; the server fills group_id when you belong to exactly one group — send it when you belong to several.\n")
	}
	if t.Directives.Personal != "" {
		fmt.Fprintf(&b, "Directive @personal(%s): the server sets the owner; do not send %s.\n", t.Directives.Personal, guideFieldName(t.Directives.Personal))
	}
	b.WriteString("\nFields (names as GraphQL spells them):\n")
	for i := range t.Fields {
		f := &t.Fields[i]
		if f.Hidden {
			continue
		}
		parts := []string{guideOutputType(*f), guideRequired(t, *f)}
		if f.References != nil {
			parts = append(parts, "-> "+f.References.Table+"."+f.References.Field)
		}
		if f.Filterable {
			parts = append(parts, "filterable")
		}
		if f.Sortable {
			parts = append(parts, "sortable")
		}
		fmt.Fprintf(&b, "- %s: %s", guideFieldName(f.Name), strings.Join(parts, ", "))
		if d := oneLine(f.Description); d != "" {
			b.WriteString(" — " + d)
		}
		if f.Name == "group_id" && t.Directives.Scoped {
			b.WriteString(" — server fills it when you belong to exactly one group; send it when you belong to several")
		}
		b.WriteString("\n")
		if f.References != nil {
			fmt.Fprintf(&b, "  relation field: %s\n", guideRelationName(*f))
		}
	}
	for _, inv := range guideInverses(parsed, expanded, t.Name) {
		fmt.Fprintf(&b, "  inverse field: %s (from %s.%s)\n", inv.name, inv.child, inv.column)
	}
	b.WriteString("\nExamples (copy-ready; replace the placeholder values):\n")
	for _, ex := range guideExamples(t) {
		b.WriteString("\n```graphql\n" + ex + "\n```\n")
	}
	return b.String(), nil
}

// isTicketKindTable reports whether name was declared with the ticket keyword.
func isTicketKindTable(parsed ir.Schema, name string) bool {
	t, ok := parsed.Tables[name]
	return ok && t.Ticket != nil
}

// guideInverse is one inverse list field declared against a table.
type guideInverse struct {
	name   string
	child  string
	column string
}

// guideInverses returns every inverse field declared against target: every
// foreign key elsewhere pointing at it with inverse(<name>), plus — when
// target is a typed ticket kind — every key referencing the Tickets
// anchor id, since a kind's row carries the anchor's id.
func guideInverses(parsed, expanded ir.Schema, target string) []guideInverse {
	var out []guideInverse
	isKind := isTicketKindTable(parsed, target)
	for _, name := range expanded.TableNames() {
		t := expanded.Tables[name]
		for i := range t.Fields {
			f := &t.Fields[i]
			if f.Inverse == "" || f.References == nil {
				continue
			}
			if f.References.Table == target {
				out = append(out, guideInverse{name: f.Inverse, child: t.Name, column: f.Name})
			} else if isKind && f.References.Table == ir.TicketAnchorTable && f.References.Field == "id" {
				out = append(out, guideInverse{name: f.Inverse, child: t.Name, column: f.Name})
			}
		}
	}
	return out
}

// oneLine flattens a description to a single line.
func oneLine(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
}

// guideOutputType spells a field's type as GraphQL does, with enum values inline.
func guideOutputType(f ir.FieldDef) string {
	switch f.Type.Base {
	case "text":
		return "String"
	case "int":
		return "Int"
	case "decimal":
		return "Float"
	case "bool":
		return "Boolean"
	case "date":
		return "Date"
	case "time":
		return "Time"
	case "timestamptz":
		return "DateTime"
	case "jsonb":
		return "JSON"
	case "ltree":
		return "Ltree"
	case "uuid":
		return "UUID"
	case "vector":
		return "[Float]"
	case "enum":
		return "enum(" + strings.Join(f.Type.EnumValues, ", ") + ")"
	}
	return "String"
}

// guideServerStamped mirrors the engine's isServerStampedOnCreate: the
// server stamps owner_user_id (when the owner auto-fill applies) and
// group_id (on a @scoped table) on create.
func guideServerStamped(t ir.TableDef, f ir.FieldDef) bool {
	if f.Name == "owner_user_id" {
		if col, ok := t.FieldsByName["owner_user_id"]; ok && col.References != nil {
			return true
		}
	}
	if f.Name == "group_id" && t.Directives.Scoped {
		return true
	}
	return false
}

// guideRequired reports a field as required or optional under the create-input
// rule (non-nullable with no default must be sent); columns the server fills
// in are optional from the caller's side.
func guideRequired(t ir.TableDef, f ir.FieldDef) string {
	if !guideInCreateInput(t, f) || guideServerStamped(t, f) {
		return "optional (set by the server)"
	}
	if !f.Nullable && f.Default == "" {
		return "required"
	}
	return "optional"
}

// guideInCreateInput mirrors the engine's inputFields exclusion: the primary
// key, hidden columns, the auto-managed ltree path and the engine-stamped
// ticket kind never appear in a create input.
func guideInCreateInput(t ir.TableDef, f ir.FieldDef) bool {
	if (f.PrimaryKey && !f.IsTimeAnchor) || f.Hidden {
		return false
	}
	if guideAutoPath(t, f) || guideStampedKind(t, f) {
		return false
	}
	return true
}

// guideAutoPath mirrors the engine's isAutoManagedLtreePath: the `path` ltree
// the server computes from parent_id.
func guideAutoPath(t ir.TableDef, f ir.FieldDef) bool {
	return f.Name == "path" && f.Type.Base == "ltree" &&
		(guideSelfParent(t) || guideTicketFlat(t))
}

// guideSelfParent mirrors the engine's hasSelfReferencingParent.
func guideSelfParent(t ir.TableDef) bool {
	f, ok := t.FieldsByName["parent_id"]
	if !ok || f.References == nil {
		return false
	}
	return f.References.Table == t.Name
}

// guideTicketFlat mirrors the engine's isTicketFlat: an expanded ticket-kind
// def whose tree lives on the Tickets anchor.
func guideTicketFlat(t ir.TableDef) bool {
	if t.Name == ir.TicketAnchorTable {
		return false
	}
	f, ok := t.FieldsByName["parent_id"]
	if !ok || f.References == nil || f.References.Table != ir.TicketAnchorTable {
		return false
	}
	p, ok := t.FieldsByName["path"]
	return ok && p.Type.Base == "ltree"
}

// guideStampedKind mirrors the engine's isEngineStampedTicketColumn.
func guideStampedKind(t ir.TableDef, f ir.FieldDef) bool {
	return guideTicketFlat(t) && f.Name == "kind"
}

// guideFieldName mirrors the engine's fieldGQLName: snake_case to camelCase.
func guideFieldName(snake string) string {
	parts := strings.Split(snake, "_")
	if len(parts) == 1 {
		return parts[0]
	}
	out := parts[0]
	for _, p := range parts[1:] {
		if p == "" {
			continue
		}
		out += strings.ToUpper(p[:1]) + p[1:]
	}
	return out
}

// guideLowerFirst mirrors the engine's lowerFirst: Users -> users.
func guideLowerFirst(s string) string {
	if s == "" {
		return s
	}
	b := []byte(s)
	if b[0] >= 'A' && b[0] <= 'Z' {
		b[0] += 'a' - 'A'
	}
	return string(b)
}

// guideRelationName mirrors the engine's relationFieldName: the FK's GraphQL
// relation field (role_id -> role).
func guideRelationName(f ir.FieldDef) string {
	base := guideFieldName(strings.TrimSuffix(f.Name, "_id"))
	if base == guideFieldName(f.Name) {
		base += "Related"
	}
	return base
}

// guidePlaceholder is a valid literal for a field's GraphQL input type.
func guidePlaceholder(f ir.FieldDef) string {
	switch f.Type.Base {
	case "int":
		return "1"
	case "decimal":
		return "1.5"
	case "bool":
		return "true"
	case "uuid":
		return `"00000000-0000-0000-0000-000000000001"`
	case "date":
		return `"2026-01-02"`
	case "time":
		return `"15:04:05"`
	case "timestamptz":
		return `"2026-01-02T00:00:00Z"`
	case "jsonb":
		return `{}`
	case "ltree":
		return `"root.example"`
	case "vector":
		return `[0.5]`
	case "enum":
		if len(f.Type.EnumValues) > 0 {
			return f.Type.EnumValues[0]
		}
		return "unknown"
	default: // text and anything else
		return `"example"`
	}
}

// guideFilterOp picks one filter operator and value for a filterable field.
func guideFilterOp(f ir.FieldDef) string {
	switch f.Type.Base {
	case "text":
		return `{_ilike: "%example%"}`
	case "enum":
		if len(f.Type.EnumValues) > 0 {
			return "{_eq: " + f.Type.EnumValues[0] + "}"
		}
		return "{_is_null: false}"
	case "ltree":
		return `{_descendant_of: "root.example"}`
	case "int", "decimal", "bool", "uuid", "date", "time", "timestamptz":
		return "{_eq: " + guidePlaceholder(f) + "}"
	default: // jsonb, vector and anything else
		return "{_is_null: false}"
	}
}

// guideSelectField is the field the examples select: the primary key when
// visible, else the first visible field.
func guideSelectField(t ir.TableDef) string {
	for i := range t.Fields {
		if t.Fields[i].PrimaryKey && !t.Fields[i].Hidden {
			return guideFieldName(t.Fields[i].Name)
		}
	}
	for i := range t.Fields {
		if !t.Fields[i].Hidden {
			return guideFieldName(t.Fields[i].Name)
		}
	}
	return "id"
}

// guideExamples renders the four copy-ready examples. The names follow the
// engine's own rules (lowerFirst for the list and by-ID queries, create /
// update / delete plus the table name for the mutations).
func guideExamples(t ir.TableDef) []string {
	list := guideLowerFirst(t.Name)
	create := "create" + t.Name
	update := "update" + t.Name
	remove := "delete" + t.Name
	sel := guideSelectField(t)
	id := `"00000000-0000-0000-0000-000000000001"`

	var filter, filterField string
	for i := range t.Fields {
		f := &t.Fields[i]
		if f.Hidden || !f.Filterable {
			continue
		}
		switch f.Type.Base {
		case "text", "enum", "int", "decimal", "bool", "uuid", "date", "time", "timestamptz", "ltree":
			filter, filterField = guideFilterOp(*f), guideFieldName(f.Name)
		default:
			if filter == "" {
				filter, filterField = guideFilterOp(*f), guideFieldName(f.Name)
			}
			continue
		}
		break
	}
	listEx := "query {\n  " + list
	if filter != "" {
		listEx += "(filter: {" + filterField + ": " + filter + "}, limit: 5)"
	}
	listEx += " {\n    " + sel + "\n  }\n}"

	// File tables upload instead of creating: they have no create/update
	// mutations, so the page shows list and delete with that pointer.
	if t.File != nil {
		return []string{
			listEx,
			"# file tables have no " + create + ": upload with requestUpload" + t.Name + " then confirmUpload" + t.Name,
			"# file tables have no " + update + ": re-upload to change the content",
			"mutation {\n  " + remove + "(id: " + id + ")\n}",
		}
	}

	var required []string
	for i := range t.Fields {
		f := &t.Fields[i]
		if !guideInCreateInput(t, *f) || guideServerStamped(t, *f) || f.Nullable || f.Default != "" {
			continue
		}
		required = append(required, guideFieldName(f.Name)+": "+guidePlaceholder(*f))
	}
	createInput := "{}"
	if len(required) > 0 {
		createInput = "{ " + strings.Join(required, ", ") + " }"
	}
	createEx := "mutation {\n  " + create + "(input: " + createInput + ") {\n    " + sel + "\n  }\n}"

	patch := "{}"
	for i := range t.Fields {
		f := &t.Fields[i]
		if !guideInCreateInput(t, *f) {
			continue
		}
		patch = "{ " + guideFieldName(f.Name) + ": " + guidePlaceholder(*f) + " }"
		break
	}
	updateEx := "mutation {\n  " + update + "(id: " + id + ", input: " + patch + ") {\n    " + sel + "\n  }\n}"
	deleteEx := "mutation {\n  " + remove + "(id: " + id + ")\n}"
	return []string{listEx, createEx, updateEx, deleteEx}
}
