package parser

import (
	"fmt"

	"example.com/omni/gen/ir"
)

// reservedTableNames are names the GraphQL and Relay layers of the generator
// use for their own types; a DSL table may not take one of them.
var reservedTableNames = map[string]bool{
	"Query":        true,
	"Mutation":     true,
	"Subscription": true,
	"Schema":       true,
	"PageInfo":     true,
	"Node":         true,
}

// checkTableName rejects malformed and reserved table names.
func checkTableName(name string) error {
	if !isIdent(name) {
		return fmt.Errorf("invalid table name %q", name)
	}
	if reservedTableNames[name] {
		return fmt.Errorf("table name %q is reserved", name)
	}
	return nil
}

// validateTable checks the rules that need a whole table but not the whole
// schema: exactly one primary key, and a group_id foreign key on @scoped
// tables.
func validateTable(t ir.TableDef) error {
	pks := 0
	for i := range t.Fields {
		if t.Fields[i].PrimaryKey {
			pks++
		}
	}
	if pks != 1 {
		return fmt.Errorf("table %q must have exactly one pk field (found %d)", t.Name, pks)
	}
	// Ticket rules run before the generic @scoped check so a @scoped ticket
	// block gets the "inherited from the anchor" explanation, not a
	// misleading complaint about a missing group_id.
	if t.Ticket != nil {
		if err := validateTicket(t); err != nil {
			return err
		}
	}
	if t.Directives.Scoped {
		g, ok := t.FieldsByName["group_id"]
		if !ok || g.References == nil {
			return fmt.Errorf("table %q is @scoped but has no group_id foreign key", t.Name)
		}
	}
	if col := t.Directives.Personal; col != "" {
		f, ok := t.FieldsByName[col]
		if !ok {
			return fmt.Errorf("table %q @personal references missing column %q", t.Name, col)
		}
		if f.Type.Base != "uuid" {
			return fmt.Errorf("table %q @personal column %q must be uuid, got %s", t.Name, col, f.Type.Base)
		}
		if f.References == nil {
			return fmt.Errorf("table %q @personal column %q must reference Users.id", t.Name, col)
		}
		if f.References.Table != "Users" || f.References.Field != "id" {
			return fmt.Errorf("table %q @personal column %q must reference Users.id, got %s.%s", t.Name, col, f.References.Table, f.References.Field)
		}
	}
	for _, cols := range t.Directives.CompositeUniques {
		for _, c := range cols {
			if _, ok := t.FieldsByName[c]; !ok {
				return fmt.Errorf("table %q @unique references unknown column %q", t.Name, c)
			}
		}
	}
	for i := range t.Fields {
		if t.Fields[i].Name == "_access" || parserFieldGQLName(t.Fields[i].Name) == "_access" {
			return fmt.Errorf("table %q: column %q would be named _access, which is reserved for the row-access field", t.Name, t.Fields[i].Name)
		}
		for _, v := range t.Fields[i].Validators {
			if !knownValidateRules[v.Kind] {
				return fmt.Errorf("table %q field %q: unknown validate rule %q", t.Name, t.Fields[i].Name, v.Kind)
			}
		}
		if t.Fields[i].Searchable && t.Fields[i].Type.Base != "text" {
			return fmt.Errorf("table %q field %q: 'searchable' is only valid on text columns", t.Name, t.Fields[i].Name)
		}
		if t.Fields[i].IsTimeAnchor && t.Series == nil {
			return fmt.Errorf("table %q field %q: 'time' modifier is only valid on series fields", t.Name, t.Fields[i].Name)
		}
		if t.Fields[i].IsHierarchical {
			if t.Fields[i].Type.Base != "ltree" {
				return fmt.Errorf("table %q field %q: 'hierarchical' is only valid on ltree columns", t.Name, t.Fields[i].Name)
			}
		}
		if t.Fields[i].IsTimeAnchor && t.Fields[i].Type.Base != "timestamptz" {
			return fmt.Errorf("table %q field %q: 'time' modifier requires a timestamptz column", t.Name, t.Fields[i].Name)
		}
	}
	if t.Series != nil {
		if err := validateSeries(t); err != nil {
			return err
		}
	}
	if t.File != nil {
		if err := validateFile(t); err != nil {
			return err
		}
	}
	return nil
}

// validateTicket enforces the table-local rules of a ticket block. The
// cross-schema rules (anchor exists, no column shadowing, no FKs into
// ticket blocks) live in the parser's validateTicketKinds pass, which
// sees the whole schema.
//
//   - @scoped is rejected: scoping is inherited from the anchor row
//     (extension tables carry no group_id; reads go through the
//     anchor⋈extension view, writes through the anchor's scoped hooks).
//   - @audit is rejected for the same reason — the anchor row carries
//     the audited identity.
func validateTicket(t ir.TableDef) error {
	if t.Directives.Scoped {
		return fmt.Errorf("ticket %q must not be @scoped — scoping is inherited from the %s anchor", t.Name, ir.TicketAnchorTable)
	}
	if t.Directives.Audit {
		return fmt.Errorf("ticket %q must not be @audit — the %s anchor carries the audited identity", t.Name, ir.TicketAnchorTable)
	}
	return nil
}

// validateFile enforces the rules a file block must satisfy on top of
// the standard table checks.
//
//   - @storage(<adapter>) is required (parser-level: Adapter must be set).
//   - The block must declare a `storage_key text hidden` field — the
//     engine writes the per-row object key here.
//   - The block must declare a `confirmed_at timestamptz ?` field —
//     populated by confirmUpload, used by GC for orphan detection.
//   - The block must declare a `size_bytes int` field — populated by
//     requestUpload, verified by confirmUpload via Stat.
func validateFile(t ir.TableDef) error {
	if len(t.File.Storages) == 0 {
		return fmt.Errorf("file %q is missing a @storage(<adapter>, ...) directive", t.Name)
	}

	storageKey, ok := t.FieldsByName["storage_key"]
	if !ok {
		return fmt.Errorf("file %q is missing a 'storage_key text hidden' field — the engine needs it to address the stored object", t.Name)
	}
	if storageKey.Type.Base != "text" {
		return fmt.Errorf("file %q field %q: storage_key must be text", t.Name, storageKey.Name)
	}
	if !storageKey.Hidden {
		return fmt.Errorf("file %q field %q: storage_key must carry the 'hidden' modifier — it is a server-managed identifier and must not appear in the public API", t.Name, storageKey.Name)
	}

	confirmedAt, ok := t.FieldsByName["confirmed_at"]
	if !ok {
		return fmt.Errorf("file %q is missing a 'confirmed_at timestamptz ?' field — populated when the upload completes", t.Name)
	}
	if confirmedAt.Type.Base != "timestamptz" {
		return fmt.Errorf("file %q field %q: confirmed_at must be timestamptz", t.Name, confirmedAt.Name)
	}
	if !confirmedAt.Nullable {
		return fmt.Errorf("file %q field %q: confirmed_at must be nullable (it is NULL until confirmUpload runs)", t.Name, confirmedAt.Name)
	}

	sizeBytes, ok := t.FieldsByName["size_bytes"]
	if !ok {
		return fmt.Errorf("file %q is missing a 'size_bytes int' field — captured by requestUpload, verified by confirmUpload", t.Name)
	}
	if sizeBytes.Type.Base != "int" {
		return fmt.Errorf("file %q field %q: size_bytes must be int", t.Name, sizeBytes.Name)
	}

	return nil
}

// validateSeries enforces the rules a series block must satisfy on top
// of the standard table checks. Called from validateTable when Series
// is non-nil.
func validateSeries(t ir.TableDef) error {
	// Exactly one time anchor.
	var anchor string
	for i := range t.Fields {
		if t.Fields[i].IsTimeAnchor {
			if anchor != "" {
				return fmt.Errorf("series %q has more than one field marked 'time' (%q and %q)",
					t.Name, anchor, t.Fields[i].Name)
			}
			anchor = t.Fields[i].Name
		}
	}
	if anchor == "" {
		return fmt.Errorf("series %q is missing a 'time' anchor field — exactly one timestamptz field must carry the 'time' modifier", t.Name)
	}
	t.Series.TimeAnchor = anchor

	// Hypertable PKs must include the time column (TimescaleDB
	// constraint). We can't compose PKs in the IR yet, so require the
	// time column itself to be the only pk. Reject `id uuid pk` on a
	// series so users don't ship a hypertable with a broken constraint.
	for i := range t.Fields {
		if t.Fields[i].PrimaryKey && !t.Fields[i].IsTimeAnchor {
			return fmt.Errorf("series %q field %q: a series primary key must be its time anchor — TimescaleDB hypertables cannot enforce uniqueness on a non-time column across chunks", t.Name, t.Fields[i].Name)
		}
	}

	// @aggregate(from=<tier>) must reference either "raw" or an earlier
	// declared tier's bucket shorthand.
	declared := map[string]bool{"raw": true, "hourly": true, "daily": true, "weekly": true, "monthly": true}
	for _, tier := range t.Series.Aggregates {
		if !declared[tier.From] {
			return fmt.Errorf("series %q @aggregate(from=%q): no such earlier tier", t.Name, tier.From)
		}
		declared[tier.Bucket.Shorthand] = true
	}
	return nil
}

// knownValidateRules is the closed set of rule kinds the engine
// recognises. The parser refuses to record an unknown name so the
// engine can fail loudly at the registry rather than skipping rules
// silently.
var knownValidateRules = map[string]bool{
	"required":      true,
	"required_if":   true,
	"required_with": true,
	"email":         true,
	"url":           true,
	"uuid":          true,
	"alpha":         true,
	"alphanum":      true,
	"numeric":       true,
	"gt":            true,
	"gte":           true,
	"lt":            true,
	"lte":           true,
	"min":           true,
	"max":           true,
	"len":           true,
	"oneof":         true,
	"regexp":        true,
	"contains":      true,
	"startswith":    true,
	"endswith":      true,
	"eqfield":       true,
	"nefield":       true,
	"gtfield":       true,
	"ltfield":       true,
	// Date / time bounds — apply to date, time, timestamptz columns.
	"before":        true,
	"after":         true,
	"mindate":       true,
	"maxdate":       true,
	"disablepast":   true,
	"disablefuture": true,
	"beforefield":   true,
	"afterfield":    true,
}

// validateRenames checks every rename block against the fully parsed
// schema: the target table must exist, every match/set column must
// exist on it, and the set list must not touch the primary key.
// Renaming a row's identity would break the foreign keys pointing at
// it — that is delete+insert, which the DSL expresses by removing
// the row's owner, not by a rename.
//
// Table renames (`table <OldName>`) are checked too: the old name must
// differ from the new and must not be declared anywhere in the schema
// (a table renamed away is gone), and no two table renames may share
// an old name or rename two tables to the same new name.
//
// Column renames (`column <old> <new>`) are validated separately:
// `new` must be a field of the desired table, `old` must not be,
// `old` and `new` must differ, the renamed column must not be the
// primary key, and no two column lines in a block may share an `old`
// or a `new`.
func (p *parser) validateRenames() error {
	seenTableOld := map[string]int{}
	seenTableNew := map[string]int{}
	for i := range p.schema.Renames {
		r := &p.schema.Renames[i]
		t, ok := p.schema.Tables[r.Table]
		if !ok {
			return p.errf(r.Line, "rename targets unknown table %q", r.Table)
		}
		if r.OldTable != "" {
			if r.OldTable == r.Table {
				return p.errf(r.Line, "rename on %q: table line renames the table to itself — old and new must differ", r.Table)
			}
			if _, stillDeclared := p.schema.Tables[r.OldTable]; stillDeclared {
				return p.errf(r.Line, "rename on %q: table line names %q, which the schema still declares — a table renamed away must not be declared under its old name", r.Table, r.OldTable)
			}
			if first, dup := seenTableOld[r.OldTable]; dup {
				return p.errf(r.Line, "rename on %q: table line names %q, which the rename on %q already renames — one table rename per old name", r.Table, r.OldTable, p.schema.Renames[first].Table)
			}
			if first, dup := seenTableNew[r.Table]; dup {
				return p.errf(r.Line, "rename on %q: table lines rename %q and %q to the same table — one table rename per target", r.Table, p.schema.Renames[first].OldTable, r.OldTable)
			}
			seenTableOld[r.OldTable] = i
			seenTableNew[r.Table] = i
		}
		if err := p.validateRenameColumns(r, t); err != nil {
			return err
		}
		for _, a := range r.Match {
			if _, ok := t.FieldsByName[a.Column]; !ok {
				return p.errf(r.Line, "rename on %q matches unknown column %q", r.Table, a.Column)
			}
		}
		for _, a := range r.Set {
			f, ok := t.FieldsByName[a.Column]
			if !ok {
				return p.errf(r.Line, "rename on %q sets unknown column %q", r.Table, a.Column)
			}
			if f.PrimaryKey {
				return p.errf(r.Line, "rename on %q sets primary key column %q — changing a row's identity is delete+insert, not a rename", r.Table, a.Column)
			}
		}
	}
	return nil
}

// validateRenameColumns checks the `column` lines of one rename block.
func (p *parser) validateRenameColumns(r *ir.RenameDef, t ir.TableDef) error {
	seenOld := map[string]bool{}
	seenNew := map[string]bool{}
	// Find the primary-key column name, if any, so a rename of the pk
	// reports the pk reason rather than a generic old/new complaint.
	pkName := ""
	for i := range t.Fields {
		if t.Fields[i].PrimaryKey {
			pkName = t.Fields[i].Name
			break
		}
	}
	for _, c := range r.Columns {
		if c.From == c.To {
			return p.errf(r.Line, "rename on %q: column %q renames to itself — old and new must differ", r.Table, c.From)
		}
		if seenOld[c.From] {
			return p.errf(r.Line, "rename on %q: duplicate column old name %q — no two column lines may share an old", r.Table, c.From)
		}
		if seenNew[c.To] {
			return p.errf(r.Line, "rename on %q: duplicate column new name %q — no two column lines may share a new", r.Table, c.To)
		}
		seenOld[c.From] = true
		seenNew[c.To] = true
		if c.From == pkName || c.To == pkName {
			pkCol := c.From
			if c.To == pkName {
				pkCol = c.To
			}
			return p.errf(r.Line, "rename on %q: column %q is the primary key — renaming a row's identity is delete+insert, not a rename", r.Table, pkCol)
		}
		if _, ok := t.FieldsByName[c.To]; !ok {
			return p.errf(r.Line, "rename on %q: column %q renames to unknown column %q — new must be a field of the table", r.Table, c.From, c.To)
		}
		if _, ok := t.FieldsByName[c.From]; ok {
			return p.errf(r.Line, "rename on %q: column %q is still a field of the table — old must not be (rename the field in the table first)", r.Table, c.From)
		}
	}
	return nil
}

// validateRefs checks every foreign key against the fully parsed schema: the
// target table and field must exist and share the referencing field's base
// type.
func (p *parser) validateRefs() error {
	for _, fk := range p.fks {
		src := p.schema.Tables[fk.table].FieldsByName[fk.field]
		ref := src.References
		target, ok := p.schema.Tables[ref.Table]
		if !ok {
			return p.errf(fk.line, "foreign key %s.%s references unknown table %q",
				fk.table, fk.field, ref.Table)
		}
		tf, ok := target.FieldsByName[ref.Field]
		if !ok {
			return p.errf(fk.line, "foreign key %s.%s references unknown field %q on table %q",
				fk.table, fk.field, ref.Field, ref.Table)
		}
		if src.Type.Base != tf.Type.Base {
			return p.errf(fk.line, "foreign key %s.%s is type %s but %s.%s is type %s",
				fk.table, fk.field, src.Type.Base, ref.Table, ref.Field, tf.Type.Base)
		}
	}
	return nil
}

// validateInverse checks every inverse(<name>) declaration against the fully
// merged schema: the modifier requires a foreign key, may not sit on a hidden
// column, must name a lower-camel GraphQL identifier, and must not collide on
// the target type with a column field, a forward relation field or another
// inverse name (including one declared in another fragment).
func (p *parser) validateInverse() error {
	for _, inv := range p.inverses {
		src := p.schema.Tables[inv.table].FieldsByName[inv.field]
		if src.References == nil {
			return p.errf(inv.line, "field %s.%s has inverse(%s) but is not a foreign key — inverse requires ->Table.field",
				inv.table, inv.field, inv.inverse)
		}
		if src.Hidden {
			return p.errf(inv.line, "field %s.%s is hidden and cannot declare inverse(%s)",
				inv.table, inv.field, inv.inverse)
		}
		if !isLowerCamel(inv.inverse) {
			return p.errf(inv.line, "inverse name %q on %s.%s is not a lower-camel GraphQL identifier",
				inv.inverse, inv.table, inv.field)
		}
	}
	// Occupied names per target type: column GraphQL names + forward
	// relation names.
	occupied := map[string]map[string]string{}
	for _, name := range p.schema.TableNames() {
		t := p.schema.Tables[name]
		set := map[string]string{}
		for i := range t.Fields {
			f := &t.Fields[i]
			if f.Hidden {
				continue
			}
			set[parserFieldGQLName(f.Name)] = f.Name
		}
		for i := range t.Fields {
			f := &t.Fields[i]
			if f.References == nil || f.Hidden {
				continue
			}
			set[parserRelationFieldName(*f)] = f.Name
		}
		occupied[name] = set
	}
	// Ticket kinds share the anchor's id: an inverse declared against
	// Tickets.id also lands on every typed kind's type, so it must not
	// collide there either.
	var ticketKinds []string
	for _, name := range p.schema.TableNames() {
		if p.schema.Tables[name].Ticket != nil {
			ticketKinds = append(ticketKinds, name)
		}
	}
	seen := map[string]map[string]inverseSite{}
	for _, inv := range p.inverses {
		src := p.schema.Tables[inv.table].FieldsByName[inv.field]
		if src.References == nil {
			continue
		}
		target := src.References.Table
		if _, ok := p.schema.Tables[target]; !ok {
			continue
		}
		if occupied[target][inv.inverse] != "" {
			return p.errf(inv.line, "inverse name %q on %s.%s collides on %q with field %q",
				inv.inverse, inv.table, inv.field, target, occupied[target][inv.inverse])
		}
		if seen[target] == nil {
			seen[target] = map[string]inverseSite{}
		}
		if prev, dup := seen[target][inv.inverse]; dup {
			return p.errf(inv.line, "inverse name %q on %s.%s collides on %q with %s.%s (declared at %s:%d)",
				inv.inverse, inv.table, inv.field, target, prev.table, prev.field, p.filename, prev.line)
		}
		seen[target][inv.inverse] = inv
		// Anchor inverses land on every kind: check occupied + duplicate there too.
		if target == ir.TicketAnchorTable {
			for _, kind := range ticketKinds {
				if occupied[kind][inv.inverse] != "" {
					return p.errf(inv.line, "inverse name %q on %s.%s collides on ticket kind %q with field %q",
						inv.inverse, inv.table, inv.field, kind, occupied[kind][inv.inverse])
				}
				key := "kind:" + kind
				if seen[key] == nil {
					seen[key] = map[string]inverseSite{}
				}
				// Direct inverses on the kind share the kind's namespace
				// with anchor inverses, so seed direct ones first? They are
				// visited in site order; a duplicate in either direction
				// reports here.
				if prev, dup := seen[key][inv.inverse]; dup {
					return p.errf(inv.line, "inverse name %q on %s.%s collides on ticket kind %q with %s.%s",
						inv.inverse, inv.table, inv.field, kind, prev.table, prev.field)
				}
				seen[key][inv.inverse] = inv
			}
		}
	}
	// Direct inverses on a ticket kind collide with anchor inverses on that
	// kind's namespace: check each kind-targeted inverse against the anchor
	// set already collected.
	for _, inv := range p.inverses {
		src := p.schema.Tables[inv.table].FieldsByName[inv.field]
		if src.References == nil {
			continue
		}
		target := src.References.Table
		if _, ok := p.schema.Tables[target]; !ok {
			continue
		}
		if p.schema.Tables[target].Ticket == nil {
			continue
		}
		key := "kind:" + target
		if seen[key] == nil {
			continue
		}
		if prev, dup := seen[key][inv.inverse]; dup && !(prev.table == inv.table && prev.field == inv.field) {
			return p.errf(inv.line, "inverse name %q on %s.%s collides on ticket kind %q with %s.%s",
				inv.inverse, inv.table, inv.field, target, prev.table, prev.field)
		}
	}
	return nil
}

// isLowerCamel reports whether s is a lower-camel GraphQL identifier:
// starts with a lower-case letter, continues with ASCII letters or digits,
// no underscores — the shape GraphQL list-field names take.
func isLowerCamel(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' {
			return false
		}
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if c < 'a' || c > 'z' {
				return false
			}
			continue
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

// parserFieldGQLName mirrors the engine's fieldGQLName: snake_case to
// camelCase for the GraphQL surface.
func parserFieldGQLName(snake string) string {
	parts := splitSnake(snake)
	if len(parts) == 1 {
		return parts[0]
	}
	out := parts[0]
	for _, q := range parts[1:] {
		if q == "" {
			continue
		}
		out += upperFirst(q)
	}
	return out
}

// parserRelationFieldName mirrors the engine's relationFieldName.
func parserRelationFieldName(f ir.FieldDef) string {
	base := parserFieldGQLName(trimIDSuffix(f.Name))
	if base == parserFieldGQLName(f.Name) {
		base += "Related"
	}
	return base
}

func splitSnake(s string) []string {
	var out []string
	cur := ""
	for i := 0; i < len(s); i++ {
		if s[i] == '_' {
			out = append(out, cur)
			cur = ""
			continue
		}
		cur += string(s[i])
	}
	out = append(out, cur)
	return out
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	b := []byte(s)
	if b[0] >= 'a' && b[0] <= 'z' {
		b[0] = b[0] - 'a' + 'A'
	}
	return string(b)
}

func trimIDSuffix(s string) string {
	if len(s) > 3 && s[len(s)-3:] == "_id" {
		return s[:len(s)-3]
	}
	return s
}
