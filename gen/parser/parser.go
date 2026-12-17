package parser

import (
	"fmt"
	"strings"

	"example.com/omni/gen/ir"
)

// Parse converts schema DSL source into a validated ir.Schema. On any error it
// returns the zero ir.Schema and an error locating the source file and 1-based
// line number.
func Parse(filename string, src []byte) (ir.Schema, error) {
	p := &parser{filename: filename}
	return p.run(lex(src))
}

// parser holds the state of one Parse call.
type parser struct {
	filename string
	schema   ir.Schema
	fks      []fkSite
	inverses []inverseSite
}

// fkSite records a foreign-key field and its source line, so cross-table
// reference checks (which need the whole schema) can still report a location.
type fkSite struct {
	table string
	field string
	line  int
}

// inverseSite records a field carrying inverse(<name>) and its source
// line, so whole-schema collision checks can report a location.
type inverseSite struct {
	table   string
	field   string
	inverse string
	line    int
}

// errf builds an error prefixed with the source file and line.
func (p *parser) errf(line int, format string, args ...any) error {
	return fmt.Errorf("%s:%d: %s", p.filename, line, fmt.Sprintf(format, args...))
}

func (p *parser) run(lines []srcLine) (ir.Schema, error) {
	p.schema = ir.Schema{Tables: map[string]ir.TableDef{}}

	var (
		inTable bool
		cur     ir.TableDef
		curLine int
		seen    map[string]bool
		// Rename-block state. Rename blocks are top-level like tables
		// but carry match/set/since lines instead of fields; the two
		// states are mutually exclusive.
		inRename      bool
		curRename     ir.RenameDef
		curRenameLine int
		seenSince     bool
		// Channel-block state. A channel block is top-level like a
		// table but carries a single optional `access` line; it is
		// exclusive with the other two states.
		inChannel  bool
		curChannel ir.ChannelDef
		seenAccess bool
	)

	for _, ln := range lines {
		switch ln.kind {
		case lineBlank, lineComment:
			continue

		case lineTableOpen:
			if inRename {
				// A `table <OldName>` line inside a rename block: the
				// lexer classified it as a table header because it
				// starts with "table", but inside a rename it is the
				// block's table-rename line. Reclassify and let
				// parseRenameLine judge it.
				ln.kind = lineField
				ln.tokens = tokenizeField(ln.text)
				if err := p.parseRenameLine(&curRename, &seenSince, ln); err != nil {
					return ir.Schema{}, err
				}
				continue
			}
			if inTable {
				return ir.Schema{}, p.errf(ln.num,
					"a table is opened before table %q is closed with '}'", cur.Name)
			}
			if inChannel {
				return ir.Schema{}, p.errf(ln.num,
					"a table is opened before channel %q is closed with '}'", curChannel.Name)
			}
			name, desc, err := tableName(ln.text)
			if err != nil {
				return ir.Schema{}, p.errf(ln.num, "%s", err)
			}
			if err := checkTableName(name); err != nil {
				return ir.Schema{}, p.errf(ln.num, "%s", err)
			}
			if _, dup := p.schema.Tables[name]; dup {
				return ir.Schema{}, p.errf(ln.num, "duplicate table %q", name)
			}
			cur = ir.TableDef{Name: name, Description: desc}
			curLine = ln.num
			seen = map[string]bool{}
			inTable = true

		case lineSeriesOpen:
			if inTable {
				return ir.Schema{}, p.errf(ln.num,
					"a series is opened before %q is closed with '}'", cur.Name)
			}
			name, desc, err := blockDecl("series", ln.text)
			if err != nil {
				return ir.Schema{}, p.errf(ln.num, "%s", err)
			}
			if err := checkTableName(name); err != nil {
				return ir.Schema{}, p.errf(ln.num, "%s", err)
			}
			if _, dup := p.schema.Tables[name]; dup {
				return ir.Schema{}, p.errf(ln.num, "duplicate table %q", name)
			}
			cur = ir.TableDef{Name: name, Description: desc, Series: &ir.SeriesConfig{}}
			curLine = ln.num
			seen = map[string]bool{}
			inTable = true

		case lineFileOpen:
			if inTable {
				return ir.Schema{}, p.errf(ln.num,
					"a file is opened before %q is closed with '}'", cur.Name)
			}
			name, desc, err := blockDecl("file", ln.text)
			if err != nil {
				return ir.Schema{}, p.errf(ln.num, "%s", err)
			}
			if err := checkTableName(name); err != nil {
				return ir.Schema{}, p.errf(ln.num, "%s", err)
			}
			if _, dup := p.schema.Tables[name]; dup {
				return ir.Schema{}, p.errf(ln.num, "duplicate table %q", name)
			}
			cur = ir.TableDef{Name: name, Description: desc, File: &ir.FileConfig{}}
			curLine = ln.num
			seen = map[string]bool{}
			inTable = true

		case lineTicketOpen:
			if inTable {
				return ir.Schema{}, p.errf(ln.num,
					"a ticket is opened before %q is closed with '}'", cur.Name)
			}
			name, desc, err := blockDecl("ticket", ln.text)
			if err != nil {
				return ir.Schema{}, p.errf(ln.num, "%s", err)
			}
			if err := checkTableName(name); err != nil {
				return ir.Schema{}, p.errf(ln.num, "%s", err)
			}
			if _, dup := p.schema.Tables[name]; dup {
				return ir.Schema{}, p.errf(ln.num, "duplicate table %q", name)
			}
			// The anchor column is injected at open time (unlike the file
			// kind's post-pass) because it is unconditional: validateTable's
			// exactly-one-pk check then sees it, and a user-declared `id`
			// trips the ordinary duplicate-field error.
			cur = ir.TableDef{Name: name, Description: desc, Ticket: &ir.TicketConfig{}, Fields: []ir.FieldDef{ticketAnchorField()}}
			curLine = ln.num
			seen = map[string]bool{"id": true}
			p.fks = append(p.fks, fkSite{table: name, field: "id", line: ln.num})
			inTable = true

		case lineRenameOpen:
			if inTable {
				return ir.Schema{}, p.errf(ln.num,
					"a rename block is opened before table %q is closed with '}'", cur.Name)
			}
			if inRename {
				return ir.Schema{}, p.errf(ln.num,
					"a rename block is opened before the rename on %q is closed with '}'", curRename.Table)
			}
			name, err := renameHeader(ln.text)
			if err != nil {
				return ir.Schema{}, p.errf(ln.num, "%s", err)
			}
			curRename = ir.RenameDef{Table: name, Line: ln.num}
			curRenameLine = ln.num
			seenSince = false
			inRename = true

		case lineChannelOpen:
			if inTable {
				return ir.Schema{}, p.errf(ln.num,
					"a channel is opened before table %q is closed with '}'", cur.Name)
			}
			if inRename {
				return ir.Schema{}, p.errf(ln.num,
					"a channel is opened before the rename on %q is closed with '}'", curRename.Table)
			}
			if inChannel {
				return ir.Schema{}, p.errf(ln.num,
					"a channel is opened before channel %q is closed with '}'", curChannel.Name)
			}
			name, desc, err := channelHeader(ln.text)
			if err != nil {
				return ir.Schema{}, p.errf(ln.num, "%s", err)
			}
			for _, c := range p.schema.Channels {
				if c.Name == name {
					return ir.Schema{}, p.errf(ln.num, "duplicate channel %q", name)
				}
			}
			curChannel = ir.ChannelDef{Name: name, Description: desc, Access: ir.ChannelGranted, Line: ln.num}
			seenAccess = false
			inChannel = true

		case lineTableClose:
			if inChannel {
				p.schema.Channels = append(p.schema.Channels, curChannel)
				inChannel = false
				continue
			}
			if inRename {
				hasColumns := len(curRename.Columns) > 0
				hasTable := curRename.OldTable != ""
				hasMatch := len(curRename.Match) > 0
				hasSet := len(curRename.Set) > 0
				if !hasColumns && !hasTable {
					if !hasMatch {
						return ir.Schema{}, p.errf(curRenameLine,
							"rename on %q has no match line — an unguarded UPDATE would rewrite the whole table", curRename.Table)
					}
					if !hasSet {
						return ir.Schema{}, p.errf(curRenameLine,
							"rename on %q has no set line — nothing would change", curRename.Table)
					}
				} else {
					if hasMatch != hasSet {
						if !hasMatch {
							return ir.Schema{}, p.errf(curRenameLine,
								"rename on %q has no match line — an unguarded UPDATE would rewrite the whole table", curRename.Table)
						}
						return ir.Schema{}, p.errf(curRenameLine,
							"rename on %q has no set line — nothing would change", curRename.Table)
					}
				}
				p.schema.Renames = append(p.schema.Renames, curRename)
				inRename = false
				continue
			}
			if !inTable {
				return ir.Schema{}, p.errf(ln.num, "'}' without an open table")
			}
			cur.FieldsByName = make(map[string]*ir.FieldDef, len(cur.Fields))
			for i := range cur.Fields {
				cur.FieldsByName[cur.Fields[i].Name] = &cur.Fields[i]
			}
			if err := validateTable(cur); err != nil {
				return ir.Schema{}, p.errf(curLine, "%s", err)
			}
			p.schema.Tables[cur.Name] = cur
			inTable = false

		case lineDirective:
			if inRename {
				return ir.Schema{}, p.errf(ln.num, "directive %q is not valid inside a rename block", ln.text)
			}
			if inChannel {
				return ir.Schema{}, p.errf(ln.num, "directive %q is not valid inside a channel block", ln.text)
			}
			if !inTable {
				return ir.Schema{}, p.errf(ln.num, "directive %q outside a table", ln.text)
			}
			if err := applyDirective(&cur, ln.text); err != nil {
				return ir.Schema{}, p.errf(ln.num, "%s", err)
			}

		case lineField:
			if inRename {
				if err := p.parseRenameLine(&curRename, &seenSince, ln); err != nil {
					return ir.Schema{}, err
				}
				continue
			}
			if inChannel {
				if err := p.parseChannelLine(&curChannel, &seenAccess, ln); err != nil {
					return ir.Schema{}, err
				}
				continue
			}
			if !inTable {
				return ir.Schema{}, p.errf(ln.num, "field outside a table")
			}
			f, err := p.parseField(ln)
			if err != nil {
				return ir.Schema{}, err
			}
			if seen[f.Name] {
				return ir.Schema{}, p.errf(ln.num,
					"duplicate field %q in table %q", f.Name, cur.Name)
			}
			seen[f.Name] = true
			cur.Fields = append(cur.Fields, f)
			if f.References != nil {
				p.fks = append(p.fks, fkSite{table: cur.Name, field: f.Name, line: ln.num})
			}
			if f.Inverse != "" {
				p.inverses = append(p.inverses, inverseSite{table: cur.Name, field: f.Name, inverse: f.Inverse, line: ln.num})
			}
		}
	}

	if inTable {
		return ir.Schema{}, p.errf(curLine, "table %q is never closed with '}'", cur.Name)
	}
	if inRename {
		return ir.Schema{}, p.errf(curRenameLine, "rename on %q is never closed with '}'", curRename.Table)
	}
	if inChannel {
		return ir.Schema{}, p.errf(curChannel.Line, "channel %q is never closed with '}'", curChannel.Name)
	}
	p.expandTimestamps()
	p.expandFileKind()
	p.expandFileVersions()
	// Ticket-kind rules run first so a schema with ticket blocks but no
	// anchor gets the "requires a Tickets anchor" explanation rather than a
	// generic unknown-table FK error for the injected column.
	if err := p.validateTicketKinds(); err != nil {
		return ir.Schema{}, err
	}
	if err := p.validateRefs(); err != nil {
		return ir.Schema{}, err
	}
	if err := p.validateInverse(); err != nil {
		return ir.Schema{}, err
	}
	// Rename targets are checked last so a rename naming a table the
	// schema never declares gets the "unknown table" explanation
	// rather than failing mysterious downstream planning.
	if err := p.validateRenames(); err != nil {
		return ir.Schema{}, err
	}
	return p.schema, nil
}

// ticketAnchorField is the parser-injected extension column of a ticket
// block: its primary key, which doubles as the foreign key to the anchor
// row it extends (pk = fk = shared uuid).
func ticketAnchorField() ir.FieldDef {
	return ir.FieldDef{
		Name:       "id",
		Type:       ir.FieldType{Base: "uuid"},
		PrimaryKey: true,
		References: &ir.Reference{Table: ir.TicketAnchorTable, Field: "id"},
	}
}

// validateTicketKinds checks the whole-schema rules for ticket blocks: the
// anchor table must be declared, extension columns must not shadow anchor
// columns (the flattened read view unions both column sets), and a foreign
// key targeting a ticket block may only reference its `id` — a typed
// cross-kind relation. The migration points such an FK's physical constraint
// at the kind's extension table (its `id` is the shared anchor id, so this
// also enforces that the referenced row is of that kind), and the engine
// resolves the relation to the kind's flattened view so the related row's
// typed columns are selectable. Referencing any other ticket column is
// rejected — only `id` is the stable, unique key.
//
// Transitional fold: an extension field whose name matches an anchor field
// with the same base type and nullability is removed from the kind's fields
// (folded into the anchor) instead of rejected. This exists so a plugin
// fragment that still restates an anchor column keeps converging; remove
// it once no fragment restates an anchor column.
func (p *parser) validateTicketKinds() error {
	anchor, anchorOK := p.schema.Tables[ir.TicketAnchorTable]
	for _, name := range p.schema.TableNames() {
		t := p.schema.Tables[name]
		if t.Ticket == nil {
			continue
		}
		if !anchorOK {
			return fmt.Errorf("%s: ticket %q requires a %q anchor table in the schema",
				p.filename, name, ir.TicketAnchorTable)
		}
		// Transitional fold: an extension field that restates an anchor
		// field with the same base type and nullability is not a shadow —
		// it is the same column declared twice (a plugin fragment that
		// still restates `description`, for instance). Drop it from the
		// kind so the anchor's column wins and the flattened view keeps
		// one column. This exists so a plugin fragment that still restates
		// an anchor column keeps converging; remove it once no fragment
		// restates an anchor column.
		var kept []ir.FieldDef
		for i := range t.Fields {
			f := t.Fields[i]
			if f.Name == "id" {
				kept = append(kept, f)
				continue
			}
			af, clash := anchor.FieldsByName[f.Name]
			if !clash {
				kept = append(kept, f)
				continue
			}
			if f.Type.Base == af.Type.Base && f.Nullable == af.Nullable {
				// Folded into the anchor: skip.
				continue
			}
			return fmt.Errorf("%s: ticket %q field %q shadows a %s anchor column — rename it (the flattened view exposes both)",
				p.filename, name, f.Name, ir.TicketAnchorTable)
		}
		t.Fields = kept
		t.FieldsByName = make(map[string]*ir.FieldDef, len(kept))
		for i := range t.Fields {
			t.FieldsByName[t.Fields[i].Name] = &t.Fields[i]
		}
		p.schema.Tables[name] = t
	}
	for _, fk := range p.fks {
		ref := p.schema.Tables[fk.table].FieldsByName[fk.field].References
		target, ok := p.schema.Tables[ref.Table]
		if !ok || target.Ticket == nil {
			continue
		}
		// A ticket-kind FK is a typed cross-kind relation; it must reference
		// the kind's id (the shared anchor id, physically the extension pk).
		if ref.Field != "id" {
			return p.errf(fk.line,
				"foreign key %s.%s targets ticket block %q on %q — reference %s.id (the shared anchor id)",
				fk.table, fk.field, ref.Table, ref.Field, ref.Table)
		}
	}
	return nil
}

// expandTimestamps appends created_at and updated_at columns to every
// @timestamps table that does not already declare them. Both carry a
// default(now()) so an INSERT can omit them. Lifting it here means every
// generator sees the timestamp columns as ordinary fields.
func (p *parser) expandTimestamps() {
	for _, name := range p.schema.TableNames() {
		t := p.schema.Tables[name]
		if !t.Directives.Timestamps {
			continue
		}
		added := false
		for _, col := range []string{"created_at", "updated_at"} {
			if _, ok := t.FieldsByName[col]; ok {
				continue
			}
			t.Fields = append(t.Fields, ir.FieldDef{
				Name:    col,
				Type:    ir.FieldType{Base: "timestamptz"},
				Default: "now()",
			})
			added = true
		}
		if added {
			t.FieldsByName = make(map[string]*ir.FieldDef, len(t.Fields))
			for i := range t.Fields {
				t.FieldsByName[t.Fields[i].Name] = &t.Fields[i]
			}
			p.schema.Tables[name] = t
		}
	}
}

// expandFileKind injects a `kind text filterable` column into every
// file block that declares more than one @storage adapter. The engine
// writes the chosen adapter name into this column at requestUpload time
// and reads it back during confirmUpload and downloadURL to dispatch to
// the correct backend. Single-storage blocks are left unchanged.
func (p *parser) expandFileKind() {
	for _, name := range p.schema.TableNames() {
		t := p.schema.Tables[name]
		if t.File == nil || len(t.File.Storages) <= 1 {
			continue
		}
		if _, ok := t.FieldsByName["kind"]; ok {
			continue
		}
		t.Fields = append(t.Fields, ir.FieldDef{
			Name:       "kind",
			Type:       ir.FieldType{Base: "text"},
			Filterable: true,
		})
		t.FieldsByName = make(map[string]*ir.FieldDef, len(t.Fields))
		for i := range t.Fields {
			t.FieldsByName[t.Fields[i].Name] = &t.Fields[i]
		}
		p.schema.Tables[name] = t
	}
}

// expandFileVersions injects a `supersedes_id uuid ? filter` self-FK column
// into every file block. requestUpdate writes the parent row's id here so
// version chains are explicit: a row is superseded iff another row's
// supersedes_id points at it, and the /files/ route plus history queries
// derive "current" from that. Nullable: first versions supersede nothing.
// A DSL-declared supersedes_id is respected and left alone.
func (p *parser) expandFileVersions() {
	for _, name := range p.schema.TableNames() {
		t := p.schema.Tables[name]
		if t.File == nil {
			continue
		}
		if _, ok := t.FieldsByName["supersedes_id"]; ok {
			continue
		}
		t.Fields = append(t.Fields, ir.FieldDef{
			Name:       "supersedes_id",
			Type:       ir.FieldType{Base: "uuid"},
			Nullable:   true,
			References: &ir.Reference{Table: t.Name, Field: "id"},
			Filterable: true,
		})
		t.FieldsByName = make(map[string]*ir.FieldDef, len(t.Fields))
		for i := range t.Fields {
			t.FieldsByName[t.Fields[i].Name] = &t.Fields[i]
		}
		p.schema.Tables[name] = t
	}
}

// parseField builds a FieldDef from a tokenized field line.
func (p *parser) parseField(ln srcLine) (ir.FieldDef, error) {
	toks := ln.tokens
	if len(toks) < 2 {
		return ir.FieldDef{}, p.errf(ln.num, "field line needs at least a name and a type")
	}

	var f ir.FieldDef
	f.Name = toks[0]
	if !isIdent(f.Name) {
		return ir.FieldDef{}, p.errf(ln.num, "invalid field name %q", f.Name)
	}
	ft, err := parseFieldType(toks[1])
	if err != nil {
		return ir.FieldDef{}, p.errf(ln.num, "%s", err)
	}
	f.Type = ft

	gotDesc := false
	for _, tok := range toks[2:] {
		switch {
		case tok == "?":
			f.Nullable = true
		case tok == "pk":
			f.PrimaryKey = true
		case tok == "unique":
			f.Unique = true
		case tok == "filter":
			f.Filterable = true
		case tok == "sort":
			f.Sortable = true
		case tok == "abac":
			f.ABACTarget = true
		case tok == "hidden":
			f.Hidden = true
		case tok == "searchable":
			f.Searchable = true
		case tok == "time":
			f.IsTimeAnchor = true
		case tok == "hierarchical":
			f.IsHierarchical = true
		case strings.HasPrefix(tok, "default("):
			v, err := parenInner("default", tok)
			if err != nil {
				return ir.FieldDef{}, p.errf(ln.num, "%s", err)
			}
			f.Default = v
		case strings.HasPrefix(tok, "check("):
			v, err := parenInner("check", tok)
			if err != nil {
				return ir.FieldDef{}, p.errf(ln.num, "%s", err)
			}
			f.Check = v
		case strings.HasPrefix(tok, "validate("):
			v, err := parenInner("validate", tok)
			if err != nil {
				return ir.FieldDef{}, p.errf(ln.num, "%s", err)
			}
			rules, err := parseValidateRules(v)
			if err != nil {
				return ir.FieldDef{}, p.errf(ln.num, "validate on %q: %s", f.Name, err)
			}
			f.Validators = rules
		case strings.HasPrefix(tok, "->"):
			ref, err := parseReference(tok)
			if err != nil {
				return ir.FieldDef{}, p.errf(ln.num, "%s", err)
			}
			f.References = ref
		case strings.HasPrefix(tok, "inverse("):
			v, err := parenInner("inverse", tok)
			if err != nil {
				return ir.FieldDef{}, p.errf(ln.num, "%s", err)
			}
			v = strings.TrimSpace(v)
			if v == "" {
				return ir.FieldDef{}, p.errf(ln.num, "inverse(...) requires a name, e.g. inverse(things)")
			}
			if f.Inverse != "" {
				return ir.FieldDef{}, p.errf(ln.num, "field %q has more than one inverse(...) modifier", f.Name)
			}
			f.Inverse = v
		case strings.HasPrefix(tok, `"`):
			if gotDesc {
				return ir.FieldDef{}, p.errf(ln.num,
					"field %q has more than one description string", f.Name)
			}
			desc, err := unquote(tok)
			if err != nil {
				return ir.FieldDef{}, p.errf(ln.num, "%s", err)
			}
			f.Description = desc
			gotDesc = true
		default:
			return ir.FieldDef{}, p.errf(ln.num, "unknown token %q on field %q", tok, f.Name)
		}
	}
	return f, nil
}

// baseTypes is the set of non-enum DSL types.
var baseTypes = map[string]bool{
	"uuid":        true,
	"text":        true,
	"int":         true,
	"decimal":     true,
	"bool":        true,
	"date":        true,
	"time":        true,
	"timestamptz": true,
	"jsonb":       true,
	"ltree":       true,
}

// parseFieldType interprets the type token of a field line.
func parseFieldType(tok string) (ir.FieldType, error) {
	if strings.HasPrefix(tok, "enum(") {
		inner, err := parenInner("enum", tok)
		if err != nil {
			return ir.FieldType{}, err
		}
		var vals []string
		seen := map[string]bool{}
		for _, raw := range strings.Split(inner, ",") {
			v := strings.TrimSpace(raw)
			if v == "" {
				return ir.FieldType{}, fmt.Errorf("enum has an empty value")
			}
			if !isIdent(v) {
				return ir.FieldType{}, fmt.Errorf("invalid enum value %q", v)
			}
			if seen[v] {
				return ir.FieldType{}, fmt.Errorf("duplicate enum value %q", v)
			}
			seen[v] = true
			vals = append(vals, v)
		}
		return ir.FieldType{Base: "enum", EnumValues: vals}, nil
	}
	if strings.HasPrefix(tok, "vector(") {
		inner, err := parenInner("vector", tok)
		if err != nil {
			return ir.FieldType{}, err
		}
		dim := 0
		for _, r := range strings.TrimSpace(inner) {
			if r < '0' || r > '9' {
				return ir.FieldType{}, fmt.Errorf("vector dimension %q must be a positive integer", inner)
			}
			dim = dim*10 + int(r-'0')
		}
		if dim <= 0 {
			return ir.FieldType{}, fmt.Errorf("vector dimension must be > 0")
		}
		return ir.FieldType{Base: "vector", VectorDim: dim}, nil
	}
	if !baseTypes[tok] {
		return ir.FieldType{}, fmt.Errorf("unknown type %q", tok)
	}
	return ir.FieldType{Base: tok}, nil
}

// parseValidateRules interprets the inner text of a `validate(...)`
// modifier into a slice of named rules. The body is a comma-separated
// list; each entry is either `name` (no args) or `name=arg` /
// `name=arg1 arg2 ...` (space-separated arg list after the `=`). The
// rule name vocabulary is closed and lives in
// internal/engine/validate — the parser only checks shape.
func parseValidateRules(body string) ([]ir.ValidateRule, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return nil, fmt.Errorf("empty validate(...) — list at least one rule")
	}
	var rules []ir.ValidateRule
	for _, raw := range strings.Split(body, ",") {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			return nil, fmt.Errorf("empty rule entry")
		}
		eq := strings.IndexByte(entry, '=')
		var rule ir.ValidateRule
		if eq < 0 {
			rule.Kind = entry
		} else {
			rule.Kind = strings.TrimSpace(entry[:eq])
			argText := strings.TrimSpace(entry[eq+1:])
			if argText != "" {
				for _, a := range strings.Fields(argText) {
					rule.Args = append(rule.Args, a)
				}
			}
		}
		if !isIdent(rule.Kind) {
			return nil, fmt.Errorf("invalid rule name %q", rule.Kind)
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

// parenInner returns the text inside keyword(...) for a token already known to
// start with keyword + "(".
func parenInner(keyword, tok string) (string, error) {
	if !strings.HasSuffix(tok, ")") {
		return "", fmt.Errorf("%s(...) token %q is missing its closing ')'", keyword, tok)
	}
	return tok[len(keyword)+1 : len(tok)-1], nil
}

// parseReference interprets a `->Table.field` token.
func parseReference(tok string) (*ir.Reference, error) {
	body := strings.TrimPrefix(tok, "->")
	dot := strings.IndexByte(body, '.')
	if dot < 0 {
		return nil, fmt.Errorf("foreign key %q must be written ->Table.field", tok)
	}
	table, field := body[:dot], body[dot+1:]
	if !isIdent(table) || !isIdent(field) {
		return nil, fmt.Errorf("foreign key %q must be written ->Table.field", tok)
	}
	return &ir.Reference{Table: table, Field: field}, nil
}

// unquote strips the surrounding double quotes from a description token.
func unquote(tok string) (string, error) {
	if len(tok) < 2 || !strings.HasPrefix(tok, `"`) || !strings.HasSuffix(tok, `"`) {
		return "", fmt.Errorf("unterminated description string %s", tok)
	}
	return tok[1 : len(tok)-1], nil
}

// tableName extracts the table name and optional description from a
// `table NAME ["DESCRIPTION"] {` header line.
func tableName(text string) (string, string, error) { return blockDecl("table", text) }

// blockDecl extracts the identifier and optional description from a block
// header like `table Foo {` or `series Foo "one line on what it holds" {`.
// keyword is the literal opening word. The description follows the name as a
// quoted string, mirroring the trailing description on a field line.
func blockDecl(keyword, text string) (name, desc string, err error) {
	if !strings.HasSuffix(text, "{") {
		return "", "", fmt.Errorf("%s header must end with '{'", keyword)
	}
	mid := strings.TrimSpace(text[len(keyword) : len(text)-1])
	if mid == "" {
		return "", "", fmt.Errorf("%s header is missing a name", keyword)
	}
	tokens := tokenizeField(mid)
	name, rest := tokens[0], tokens[1:]
	for _, tok := range rest {
		if !strings.HasPrefix(tok, `"`) {
			return "", "", fmt.Errorf("%s name %q must be a single identifier", keyword, mid)
		}
	}
	if len(rest) > 1 {
		return "", "", fmt.Errorf("%s %q has more than one description string", keyword, name)
	}
	if len(rest) == 1 {
		if desc, err = unquote(rest[0]); err != nil {
			return "", "", fmt.Errorf("%s %q: %s", keyword, name, err)
		}
	}
	return name, desc, nil
}

// channelHeader extracts the channel name and optional description from
// a `channel NAME ["DESCRIPTION"] {` header. Unlike a table name, a
// channel name is dot-separated and may end in `.*` to configure a whole
// family (`chat.*` covers `chat.room42`); it is lower-cased because event
// types match case-insensitively on the bus.
func channelHeader(text string) (name, desc string, err error) {
	if !strings.HasSuffix(text, "{") {
		return "", "", fmt.Errorf("channel header must end with '{'")
	}
	mid := strings.TrimSpace(text[len("channel") : len(text)-1])
	if mid == "" {
		return "", "", fmt.Errorf("channel header is missing a name")
	}
	tokens := tokenizeField(mid)
	name, rest := strings.ToLower(tokens[0]), tokens[1:]
	if err := checkChannelName(name); err != nil {
		return "", "", err
	}
	for _, tok := range rest {
		if !strings.HasPrefix(tok, `"`) {
			return "", "", fmt.Errorf("channel name %q must be a single dotted name, optionally ending in .*", mid)
		}
	}
	if len(rest) > 1 {
		return "", "", fmt.Errorf("channel %q has more than one description string", name)
	}
	if len(rest) == 1 {
		if desc, err = unquote(rest[0]); err != nil {
			return "", "", fmt.Errorf("channel %q: %s", name, err)
		}
	}
	return name, desc, nil
}

// checkChannelName enforces the channel-name shape: one or more
// dot-separated segments of [a-z0-9_], where only the LAST segment may
// be `*` (a family pattern), and a bare `*` is refused — "every channel"
// is not a configuration, it is the absence of one.
func checkChannelName(name string) error {
	segs := strings.Split(name, ".")
	for i, seg := range segs {
		if seg == "*" {
			if i != len(segs)-1 || len(segs) == 1 {
				return fmt.Errorf("invalid channel name %q: '*' may only be the last segment of a dotted name", name)
			}
			continue
		}
		if !isIdent(seg) {
			return fmt.Errorf("invalid channel name %q: segment %q must be an identifier", name, seg)
		}
	}
	return nil
}

// parseChannelLine handles the one line a channel block may carry:
// `access open|granted|scoped`. Anything else is an error, and a second
// access line is a duplicate.
func (p *parser) parseChannelLine(c *ir.ChannelDef, seenAccess *bool, ln srcLine) error {
	if len(ln.tokens) == 0 || ln.tokens[0] != "access" {
		return p.errf(ln.num, "channel %q: unknown line %q (a channel block holds only `access open|granted|scoped`)", c.Name, ln.text)
	}
	if len(ln.tokens) != 2 {
		return p.errf(ln.num, "channel %q: access takes exactly one of open, granted, scoped", c.Name)
	}
	if *seenAccess {
		return p.errf(ln.num, "channel %q has more than one access line", c.Name)
	}
	mode := ir.ChannelAccess(strings.ToLower(ln.tokens[1]))
	if !ir.ChannelAccessModes[mode] {
		return p.errf(ln.num, "channel %q: unknown access mode %q (want open, granted, or scoped)", c.Name, ln.tokens[1])
	}
	c.Access = mode
	*seenAccess = true
	return nil
}

// renameHeader extracts the table name from a `rename Table {` header
// line. Unlike table headers, rename headers take no description — a
// history entry needs no blurb, and the `since` line inside carries
// the release annotation.
func renameHeader(text string) (string, error) {
	if !strings.HasSuffix(text, "{") {
		return "", fmt.Errorf("rename header must end with '{'")
	}
	mid := strings.TrimSpace(text[len("rename") : len(text)-1])
	if mid == "" {
		return "", fmt.Errorf("rename header is missing a table name")
	}
	tokens := tokenizeField(mid)
	if len(tokens) != 1 {
		return "", fmt.Errorf("rename header must be `rename Table {` — got %q", text)
	}
	if !isIdent(tokens[0]) {
		return "", fmt.Errorf("invalid table name %q in rename header", tokens[0])
	}
	return tokens[0], nil
}

// parseRenameLine interprets one line inside a rename block: a `match`
// or `set` column-value list, a `column <old> <new>` column rename, a
// `table <OldName>` table rename, or the single `since` annotation.
// seenSince tracks whether the block already had its `since` line so a
// second one is a parse error rather than a silent overwrite.
func (p *parser) parseRenameLine(r *ir.RenameDef, seenSince *bool, ln srcLine) error {
	toks := ln.tokens
	if len(toks) == 0 {
		return p.errf(ln.num, "empty line in rename block on %q", r.Table)
	}
	switch toks[0] {
	case "match", "set":
		pairs, err := parseRenamePairs(toks[0], toks[1:])
		if err != nil {
			return p.errf(ln.num, "rename on %q: %s", r.Table, err)
		}
		if toks[0] == "match" {
			r.Match = append(r.Match, pairs...)
		} else {
			r.Set = append(r.Set, pairs...)
		}
		return nil
	case "table":
		if r.OldTable != "" {
			return p.errf(ln.num, "rename on %q has more than one table line", r.Table)
		}
		if len(toks) != 2 {
			return p.errf(ln.num, "rename on %q: table takes exactly one identifier, e.g. table OldName", r.Table)
		}
		if !isIdent(toks[1]) {
			return p.errf(ln.num, "rename on %q: invalid table name %q in table line", r.Table, toks[1])
		}
		r.OldTable = toks[1]
		return nil
	case "column":
		if len(toks) != 3 {
			return p.errf(ln.num, "rename on %q: column takes exactly two identifiers, e.g. column old_name new_name", r.Table)
		}
		old, new := toks[1], toks[2]
		if !isIdent(old) {
			return p.errf(ln.num, "rename on %q: invalid column name %q in column line", r.Table, old)
		}
		if !isIdent(new) {
			return p.errf(ln.num, "rename on %q: invalid column name %q in column line", r.Table, new)
		}
		r.Columns = append(r.Columns, ir.ColumnRename{From: old, To: new})
		return nil
	case "since":
		if *seenSince {
			return p.errf(ln.num, "rename on %q has more than one since line", r.Table)
		}
		if len(toks) != 2 {
			return p.errf(ln.num, "rename on %q: since takes exactly one value, e.g. since \"1.1\"", r.Table)
		}
		v, err := renameValue(toks[1])
		if err != nil {
			return p.errf(ln.num, "rename on %q: %s", r.Table, err)
		}
		if v == "" {
			return p.errf(ln.num, "rename on %q: since value must not be empty", r.Table)
		}
		r.Since = v
		*seenSince = true
		return nil
	default:
		return p.errf(ln.num, "unknown rename line %q — want match, set, column, table, or since", toks[0])
	}
}

// parseRenamePairs interprets the column-value pairs after a `match`
// or `set` keyword: an even-length token list alternating column
// (bare identifier) and value (bare identifier or "quoted string").
// Pairs accumulate across repeated lines and are ANDed in the
// UPDATE's WHERE (match) or comma-joined in its SET (set).
func parseRenamePairs(kind string, toks []string) ([]ir.RenameAssign, error) {
	if len(toks) == 0 {
		return nil, fmt.Errorf("%s needs at least one column value pair", kind)
	}
	if len(toks)%2 != 0 {
		return nil, fmt.Errorf("%s pairs must be column value column value — %q has no value", kind, toks[len(toks)-1])
	}
	var out []ir.RenameAssign
	for i := 0; i < len(toks); i += 2 {
		col, raw := toks[i], toks[i+1]
		if !isIdent(col) {
			return nil, fmt.Errorf("invalid column name %q in %s", col, kind)
		}
		v, err := renameValue(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %s", kind, err)
		}
		out = append(out, ir.RenameAssign{Column: col, Value: v})
	}
	return out, nil
}

// renameValue interprets one match/set value: a bare identifier or a
// "quoted string" (for values with spaces, dots, or quotes). The raw
// text is stored; the planner emits it as a SQL string literal, which
// Postgres coerces to the column's type.
func renameValue(tok string) (string, error) {
	if strings.HasPrefix(tok, `"`) {
		v, err := unquote(tok)
		if err != nil {
			return "", err
		}
		return v, nil
	}
	if !isIdent(tok) {
		return "", fmt.Errorf("invalid value %q — want an identifier or a \"quoted string\"", tok)
	}
	return tok, nil
}

// applyDirective interprets one `@` directive line. Series-only
// directives (@retain, @aggregate) are rejected on plain tables; the
// others are accepted on both.
func applyDirective(t *ir.TableDef, text string) error {
	d := &t.Directives
	switch {
	case text == "@timestamps":
		d.Timestamps = true
	case text == "@scoped":
		d.Scoped = true
	case text == "@audit":
		d.Audit = true
	case text == "@audited":
		d.Audited = true
	case strings.HasPrefix(text, "@personal"):
		col, err := parsePersonalDirective(text)
		if err != nil {
			return err
		}
		d.Personal = col
	case strings.HasPrefix(text, "@permissions"):
		perms, err := parsePermissions(text)
		if err != nil {
			return err
		}
		d.Permissions = perms
	case strings.HasPrefix(text, "@unique"):
		cols, err := parseCompositeUnique(text)
		if err != nil {
			return err
		}
		d.CompositeUniques = append(d.CompositeUniques, cols)
	case strings.HasPrefix(text, "@retain"):
		if t.Series == nil {
			return fmt.Errorf("@retain is only valid on a series block")
		}
		iv, err := parseRetainDirective(text)
		if err != nil {
			return err
		}
		t.Series.Retain = iv
	case strings.HasPrefix(text, "@aggregate"):
		if t.Series == nil {
			return fmt.Errorf("@aggregate is only valid on a series block")
		}
		tier, err := parseAggregateDirective(text)
		if err != nil {
			return err
		}
		t.Series.Aggregates = append(t.Series.Aggregates, tier)
	case strings.HasPrefix(text, "@storage"):
		if t.File == nil {
			return fmt.Errorf("@storage is only valid on a file block")
		}
		adapter, cfg, err := parseStorageDirective(text)
		if err != nil {
			return err
		}
		for _, s := range t.File.Storages {
			if s.Adapter == adapter {
				return fmt.Errorf("@storage adapter %q is declared more than once on this file block", adapter)
			}
		}
		t.File.Storages = append(t.File.Storages, ir.StorageConfig{Adapter: adapter, Config: cfg})
	case strings.HasPrefix(text, "@maxsize"):
		if t.File == nil {
			return fmt.Errorf("@maxsize is only valid on a file block")
		}
		size, err := parseMaxSizeDirective(text)
		if err != nil {
			return err
		}
		t.File.MaxSizeBytes = size
	case strings.HasPrefix(text, "@mimetypes"):
		if t.File == nil {
			return fmt.Errorf("@mimetypes is only valid on a file block")
		}
		types, err := parseMimetypesDirective(text)
		if err != nil {
			return err
		}
		t.File.Mimetypes = types
	default:
		return fmt.Errorf("unknown directive %q", text)
	}
	return nil
}

// parseStorageDirective interprets `@storage(<adapter>, key=value, ...)`.
// The first positional token is the adapter name; the rest are key=value
// pairs passed through to the adapter's factory.
func parseStorageDirective(text string) (string, map[string]string, error) {
	inner, err := parenInner("@storage", text)
	if err != nil {
		return "", nil, fmt.Errorf("@storage must be @storage(<adapter>, key=value, ...): %s", err)
	}
	parts := strings.Split(inner, ",")
	if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
		return "", nil, fmt.Errorf("@storage requires an adapter name as its first argument")
	}
	adapter := strings.TrimSpace(parts[0])
	if !isIdent(adapter) && !strings.ContainsAny(adapter, "-_") {
		return "", nil, fmt.Errorf("@storage adapter %q is not a valid identifier", adapter)
	}
	cfg := map[string]string{}
	for _, raw := range parts[1:] {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		eq := strings.IndexByte(raw, '=')
		if eq < 0 {
			return "", nil, fmt.Errorf("@storage entry %q must be key=value", raw)
		}
		key := strings.TrimSpace(raw[:eq])
		val := strings.TrimSpace(raw[eq+1:])
		if key == "" {
			return "", nil, fmt.Errorf("@storage entry %q has an empty key", raw)
		}
		cfg[key] = val
	}
	return adapter, cfg, nil
}

// parseMaxSizeDirective interprets `@maxsize(<size>)` where size is a
// shorthand: <count><unit> with unit in b, kb, mb, gb (1024-based,
// matching Postgres' byte conventions).
func parseMaxSizeDirective(text string) (int64, error) {
	inner, err := parenInner("@maxsize", text)
	if err != nil {
		return 0, fmt.Errorf("@maxsize must be @maxsize(<size>): %s", err)
	}
	return parseByteSize(strings.TrimSpace(inner))
}

// parseMimetypesDirective interprets `@mimetypes(type/subtype, type/*, ...)`.
func parseMimetypesDirective(text string) ([]string, error) {
	inner, err := parenInner("@mimetypes", text)
	if err != nil {
		return nil, fmt.Errorf("@mimetypes must be @mimetypes(type/subtype, ...): %s", err)
	}
	var out []string
	for _, raw := range strings.Split(inner, ",") {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		if !strings.Contains(t, "/") {
			return nil, fmt.Errorf("@mimetypes entry %q must be type/subtype", t)
		}
		out = append(out, t)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("@mimetypes requires at least one type")
	}
	return out, nil
}

// parseByteSize converts shorthand like "10mb" / "1gb" / "500kb" /
// "1024b" to bytes. 1024-based units (consistent with most "size of
// my file" intuition; we're explicit about the base for clarity).
func parseByteSize(s string) (int64, error) {
	if s == "" {
		return 0, fmt.Errorf("size is empty")
	}
	suffixes := []struct {
		s    string
		mult int64
	}{
		{"gb", 1024 * 1024 * 1024},
		{"mb", 1024 * 1024},
		{"kb", 1024},
		{"b", 1},
	}
	low := strings.ToLower(s)
	for _, suf := range suffixes {
		if strings.HasSuffix(low, suf.s) {
			numStr := low[:len(low)-len(suf.s)]
			if numStr == "" {
				return 0, fmt.Errorf("size %q has no count before the unit", s)
			}
			for _, r := range numStr {
				if r < '0' || r > '9' {
					return 0, fmt.Errorf("size %q: count must be digits", s)
				}
			}
			var n int64
			for _, r := range numStr {
				n = n*10 + int64(r-'0')
			}
			if n == 0 {
				return 0, fmt.Errorf("size %q: count must be positive", s)
			}
			return n * suf.mult, nil
		}
	}
	return 0, fmt.Errorf("size %q has no recognised unit (b/kb/mb/gb)", s)
}

// parseRetainDirective interprets `@retain(<interval>)`.
func parseRetainDirective(text string) (ir.Interval, error) {
	inner, err := parenInner("@retain", text)
	if err != nil {
		return ir.Interval{}, fmt.Errorf("@retain must be @retain(<interval>): %s", err)
	}
	iv, err := parseInterval(inner)
	if err != nil {
		return ir.Interval{}, fmt.Errorf("@retain: %s", err)
	}
	return iv, nil
}

// parseAggregateDirective interprets `@aggregate(bucket=<interval>,
// retain=<interval>, from=<tier>)`. `bucket` is required; `retain` and
// `from` are optional (defaults: no retention, from=raw).
func parseAggregateDirective(text string) (ir.AggregateTier, error) {
	inner, err := parenInner("@aggregate", text)
	if err != nil {
		return ir.AggregateTier{}, fmt.Errorf("@aggregate must be @aggregate(bucket=<interval>, ...): %s", err)
	}
	var tier ir.AggregateTier
	tier.From = "raw"
	gotBucket := false
	for _, pair := range strings.Split(inner, ",") {
		kv := strings.SplitN(pair, "=", 2)
		if len(kv) != 2 {
			return ir.AggregateTier{}, fmt.Errorf("@aggregate entry %q must be key=value", strings.TrimSpace(pair))
		}
		key := strings.TrimSpace(kv[0])
		val := strings.TrimSpace(kv[1])
		if val == "" {
			return ir.AggregateTier{}, fmt.Errorf("@aggregate %q has an empty value", key)
		}
		switch key {
		case "bucket":
			iv, err := parseInterval(val)
			if err != nil {
				return ir.AggregateTier{}, fmt.Errorf("@aggregate bucket: %s", err)
			}
			tier.Bucket = iv
			gotBucket = true
		case "retain":
			iv, err := parseInterval(val)
			if err != nil {
				return ir.AggregateTier{}, fmt.Errorf("@aggregate retain: %s", err)
			}
			tier.Retain = iv
		case "from":
			if val != "raw" && val != "hourly" && val != "daily" && val != "weekly" && val != "monthly" {
				// Accept either the named tier ("hourly") or a bucket shorthand
				// ("1h") matching an earlier @aggregate. Validation that the
				// referenced tier actually exists happens at validateSeries time.
			}
			tier.From = val
		default:
			return ir.AggregateTier{}, fmt.Errorf("unknown @aggregate key %q (want bucket, retain, or from)", key)
		}
	}
	if !gotBucket {
		return ir.AggregateTier{}, fmt.Errorf("@aggregate requires a bucket=<interval>")
	}
	return tier, nil
}

// parseCompositeUnique interprets `@unique(col_a, col_b, ...)`. At
// least two columns are required — single-column uniqueness already
// has a field-level modifier, and accepting a degenerate one-column
// form here would invite drift between the two spellings.
func parseCompositeUnique(text string) ([]string, error) {
	rest := strings.TrimPrefix(text, "@unique")
	if !strings.HasPrefix(rest, "(") || !strings.HasSuffix(rest, ")") {
		return nil, fmt.Errorf("@unique must be @unique(col_a, col_b, ...)")
	}
	inner := rest[1 : len(rest)-1]
	var cols []string
	seen := map[string]bool{}
	for _, raw := range strings.Split(inner, ",") {
		c := strings.TrimSpace(raw)
		if c == "" {
			return nil, fmt.Errorf("@unique has an empty column")
		}
		if !isIdent(c) {
			return nil, fmt.Errorf("@unique column %q is not a valid identifier", c)
		}
		if seen[c] {
			return nil, fmt.Errorf("@unique column %q is repeated", c)
		}
		seen[c] = true
		cols = append(cols, c)
	}
	if len(cols) < 2 {
		return nil, fmt.Errorf("@unique requires at least two columns; use the field-level 'unique' modifier for a single column")
	}
	return cols, nil
}

// parsePermissions interprets `@permissions(read: ROLE, write: ROLE)`.
func parsePermissions(text string) (*ir.PermissionDefaults, error) {
	rest := strings.TrimPrefix(text, "@permissions")
	if !strings.HasPrefix(rest, "(") || !strings.HasSuffix(rest, ")") {
		return nil, fmt.Errorf("@permissions must be @permissions(read: ROLE, write: ROLE)")
	}
	var perms ir.PermissionDefaults
	gotRead, gotWrite := false, false
	for _, pair := range strings.Split(rest[1:len(rest)-1], ",") {
		kv := strings.SplitN(pair, ":", 2)
		if len(kv) != 2 {
			return nil, fmt.Errorf("@permissions entry %q must be 'key: value'", strings.TrimSpace(pair))
		}
		key := strings.TrimSpace(kv[0])
		val := strings.TrimSpace(kv[1])
		if val == "" {
			return nil, fmt.Errorf("@permissions %q has an empty role", key)
		}
		switch key {
		case "read":
			perms.Read, gotRead = val, true
		case "write":
			perms.Write, gotWrite = val, true
		default:
			return nil, fmt.Errorf("unknown @permissions key %q (want read or write)", key)
		}
	}
	if !gotRead || !gotWrite {
		return nil, fmt.Errorf("@permissions must set both read and write")
	}
	return &perms, nil
}

// parsePersonalDirective interprets `@personal(column)`: the recipient
// column a personal table's rows belong to.
func parsePersonalDirective(text string) (string, error) {
	rest := strings.TrimPrefix(text, "@personal")
	if !strings.HasPrefix(rest, "(") || !strings.HasSuffix(rest, ")") {
		return "", fmt.Errorf("@personal must be @personal(column)")
	}
	inner := strings.TrimSpace(rest[1 : len(rest)-1])
	if inner == "" {
		return "", fmt.Errorf("@personal requires a column, e.g. @personal(recipient_id)")
	}
	if strings.Contains(inner, ",") {
		return "", fmt.Errorf("@personal takes exactly one column, got %q", inner)
	}
	if !isIdent(inner) {
		return "", fmt.Errorf("@personal column %q is not a valid identifier", inner)
	}
	return inner, nil
}

// isIdent reports whether s is a valid identifier: a letter or underscore
// followed by letters, digits, or underscores.
func isIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			continue
		}
		if i > 0 && c >= '0' && c <= '9' {
			continue
		}
		return false
	}
	return true
}
