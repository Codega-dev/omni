package validate

import (
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"example.com/omni-plugin-wiki/internal/frontmatter"
)

// Front-matter finding codes. Each rule has its own code so the
// new-versus-old comparison never mixes two kinds of problem on one key.
const (
	// CodeFrontMatterYAML is the whole-file error for a block that is not
	// valid YAML. It is the only finding such a page gets.
	CodeFrontMatterYAML = "frontmatter_yaml"
	// CodeFrontMatterRequired is a required key that is missing or empty.
	CodeFrontMatterRequired = "frontmatter_required"
	// CodeFrontMatterType is a value of the wrong type.
	CodeFrontMatterType = "frontmatter_type"
	// CodeFrontMatterChoice is a value outside a choice field's list.
	CodeFrontMatterChoice = "frontmatter_choice"
	// CodeFrontMatterCase is a key that differs from a defined key only by
	// letter case (warning).
	CodeFrontMatterCase = "frontmatter_case"
	// CodeFrontMatterBareScalar is a number, boolean or date written bare in
	// a text field (warning).
	CodeFrontMatterBareScalar = "frontmatter_bare_scalar"
)

// Field types of a Schema. They are the names of an editor's metadata schema.
const (
	FieldText     = "text"
	FieldLongText = "longtext"
	FieldNumber   = "number"
	FieldSwitch   = "switch"
	FieldDate     = "date"
	FieldPerson   = "person"
	FieldTags     = "tags"
	FieldChoice   = "choice"
	FieldRecord   = "record"
)

// SchemaField is one front-matter key the wiki defines.
type SchemaField struct {
	Key     string
	Aliases []string
	// Label names the field in messages.
	Label string
	// Type is one of the Field* constants; "" and unknown types are not
	// type-checked.
	Type string
	// Choices are the allowed values of a FieldChoice.
	Choices []string
	// Required keys must be present and non-empty.
	Required bool
	// AppliesTo lists the page contexts (today "folder") the field applies
	// in; empty means every page.
	AppliesTo []string
}

// Schema is the set of defined keys. A key it does not define is never
// reported.
//
// **invariant:** the rules agree with the editor's meta validator on every
// input of testdata/schema_cases.json; a change to one is made to the other.
type Schema struct {
	Fields []SchemaField
}

// ContextFolder is the page context of a folder page (_index.md or index.md).
const ContextFolder = "folder"

func (f SchemaField) appliesIn(ctx string) bool {
	if len(f.AppliesTo) == 0 {
		return true
	}
	for _, a := range f.AppliesTo {
		if a == ctx {
			return true
		}
	}
	return false
}

func (f SchemaField) label() string {
	if f.Label != "" {
		return f.Label
	}
	return f.Key
}

func (s *Schema) field(name string) (SchemaField, bool) {
	for _, f := range s.Fields {
		if f.Key == name {
			return f, true
		}
		for _, a := range f.Aliases {
			if a == name {
				return f, true
			}
		}
	}
	return SchemaField{}, false
}

// caseMatch finds the applying field whose key or alias equals name ignoring
// letter case, and that spelling.
func (s *Schema) caseMatch(name, ctx string) (SchemaField, string, bool) {
	for _, f := range s.Fields {
		if !f.appliesIn(ctx) {
			continue
		}
		for _, n := range append([]string{f.Key}, f.Aliases...) {
			if n != name && strings.EqualFold(n, name) {
				return f, n, true
			}
		}
	}
	return SchemaField{}, "", false
}

// pageContext is the context of the page at path p.
func pageContext(p string) string {
	switch path.Base(p) {
	case "_index.md", "index.md":
		return ContextFolder
	}
	return ""
}

// ---- parsed front matter ---------------------------------------------------

type metaKind uint8

const (
	kindNull metaKind = iota
	kindString
	kindNumber
	kindBool
	kindDate
	kindList
	kindMap
)

type metaVal struct {
	kind  metaKind
	str   string  // string, date
	num   float64 // number
	b     bool
	items []metaVal
	pairs int // map: number of pairs
}

// scalar is the text of a scalar value; ok is false for a list or map.
func (v metaVal) scalar() (string, bool) {
	switch v.kind {
	case kindString, kindDate:
		return v.str, true
	case kindNumber:
		return strconv.FormatFloat(v.num, 'f', -1, 64), true
	case kindBool:
		return strconv.FormatBool(v.b), true
	}
	return "", false
}

func (v metaVal) empty() bool {
	switch v.kind {
	case kindNull:
		return true
	case kindString:
		return strings.TrimSpace(v.str) == ""
	case kindList:
		return len(v.items) == 0
	case kindMap:
		return v.pairs == 0
	}
	return false
}

// metaKey is one top-level key of a block.
type metaKey struct {
	name string
	val  metaVal
	// line is the key's 1-based line in the file.
	line int
	// lexeme is the value as written, for a single-line bare scalar.
	lexeme string
	hasLex bool
}

// metaDoc is a page's front matter as the schema rules read it. A page with
// no block has a nil *metaDoc.
type metaDoc struct {
	keys []metaKey
	// err is the parser's message; "" when the block is a valid mapping.
	err string
}

func (m *metaDoc) has(name string) bool {
	for _, k := range m.keys {
		if k.name == name {
			return true
		}
	}
	return false
}

const metaNodeBudget = 1 << 16

// parseMeta reads the front matter of src. nil means the page has no block.
//
// The block is invalid, with one message and no keys, when it is not a single
// YAML mapping in block style whose keys are plain text, unique, and each
// start a line.
func parseMeta(src []byte) *metaDoc {
	parts, ok := frontmatter.Split(src)
	if !ok {
		return nil
	}
	block := parts.Block
	open := strings.IndexByte(block, '\n') + 1
	rest := block[open:]
	closeAt := strings.LastIndexByte(strings.TrimSuffix(rest, "\n"), '\n') + 1
	inner := rest[:closeAt]
	keys, msg := parseInner(inner)
	m := &metaDoc{err: msg}
	if msg == "" {
		// Lines are relative to the inner text, which starts on the file's
		// second line (a BOM is not a line).
		for i := range keys {
			keys[i].line++
		}
		m.keys = keys
	}
	return m
}

func parseInner(inner string) ([]metaKey, string) {
	if hasForeignLineBreak(inner) {
		return nil, "Page settings contain an unsupported line break."
	}
	lines := strings.SplitAfter(inner, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	var doc yaml.Node
	dec := yaml.NewDecoder(strings.NewReader(inner))
	switch err := dec.Decode(&doc); {
	case err == nil:
	case errors.Is(err, io.EOF):
		return nil, ""
	default:
		msg, _, _ := strings.Cut(err.Error(), "\n")
		return nil, strings.TrimPrefix(msg, "yaml: ")
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, "Page settings must be a single YAML document."
	}
	root := &doc
	if root.Kind == yaml.DocumentNode {
		if len(root.Content) == 0 {
			return nil, ""
		}
		root = root.Content[0]
	}
	if root.Kind == yaml.AliasNode {
		root = root.Alias
	}
	if root.Kind != yaml.MappingNode || root.Style&yaml.FlowStyle != 0 {
		return nil, `Page settings must be a list of "key: value" lines.`
	}
	conv := &metaConv{budget: metaNodeBudget}
	var keys []metaKey
	seen := map[string]bool{}
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		if k.Kind != yaml.ScalarNode || k.Value == "" {
			return nil, `Page settings keys must be plain text.`
		}
		if seen[k.Value] {
			return nil, fmt.Sprintf("Duplicate key %q.", k.Value)
		}
		seen[k.Value] = true
		if k.Column != 1 || k.Line < 1 || k.Line > len(lines) ||
			(len(keys) > 0 && k.Line-1 <= keys[len(keys)-1].line-1) {
			return nil, "Page settings keys must each start a line."
		}
		keys = append(keys, metaKey{name: k.Value, val: conv.value(v, 0), line: k.Line})
	}
	if conv.over {
		return nil, "Page settings are too deeply nested."
	}
	// A bare scalar's source text, when its key's value is on one line.
	for i := range keys {
		start := keys[i].line - 1
		limit := len(lines)
		if i+1 < len(keys) {
			limit = keys[i+1].line - 1
		}
		end := start + 1
		for j := start + 1; j < limit; j++ {
			if strings.TrimSpace(lines[j]) != "" && !strings.HasPrefix(lines[j], "#") {
				end = j + 1
			}
		}
		if end == start+1 {
			keys[i].lexeme, keys[i].hasLex = lexeme(keys[i].name, lines[start])
		}
	}
	return keys, ""
}

// lexeme is the single-line bare scalar value of a "key: value" line, without
// a trailing comment.
func lexeme(key, raw string) (string, bool) {
	line := strings.TrimRight(raw, "\r\n")
	colon := -1
	for _, q := range []string{key, `"` + key + `"`, "'" + key + "'"} {
		if strings.HasPrefix(line, q+":") {
			colon = len(q)
			break
		}
	}
	if colon < 0 {
		return "", false
	}
	a := colon + 1
	for a < len(line) && (line[a] == ' ' || line[a] == '\t') {
		a++
	}
	z := len(line)
	if c := strings.Index(line[a:], " #"); c >= 0 {
		z = a + c
	}
	for z > a && (line[z-1] == ' ' || line[z-1] == '\t') {
		z--
	}
	if a >= z || strings.ContainsRune(`"'|>[{&*!`, rune(line[a])) {
		return "", false
	}
	return line[a:z], true
}

func hasForeignLineBreak(s string) bool {
	for _, r := range s {
		if r == '\u0085' || r == '\u2028' || r == '\u2029' {
			return true
		}
	}
	for i := strings.IndexByte(s, '\r'); i >= 0; {
		if i+1 >= len(s) || s[i+1] != '\n' {
			return true
		}
		j := strings.IndexByte(s[i+1:], '\r')
		if j < 0 {
			break
		}
		i += 1 + j
	}
	return false
}

type metaConv struct {
	budget int
	over   bool
}

func (c *metaConv) value(n *yaml.Node, depth int) metaVal {
	c.budget--
	if c.budget < 0 || depth > 64 {
		c.over = true
		return metaVal{}
	}
	switch n.Kind {
	case yaml.AliasNode:
		if n.Alias == nil {
			return metaVal{}
		}
		return c.value(n.Alias, depth+1)
	case yaml.SequenceNode:
		v := metaVal{kind: kindList}
		for _, it := range n.Content {
			v.items = append(v.items, c.value(it, depth+1))
		}
		return v
	case yaml.MappingNode:
		v := metaVal{kind: kindMap, pairs: len(n.Content) / 2}
		for i := 1; i < len(n.Content); i += 2 {
			c.value(n.Content[i], depth+1) // counts toward the budget
		}
		return v
	case yaml.ScalarNode:
		switch n.ShortTag() {
		case "!!null":
			return metaVal{}
		case "!!bool":
			var b bool
			if n.Decode(&b) == nil {
				return metaVal{kind: kindBool, b: b}
			}
		case "!!int", "!!float":
			var f float64
			if n.Decode(&f) == nil {
				return metaVal{kind: kindNumber, num: f}
			}
		case "!!timestamp":
			return metaVal{kind: kindDate, str: n.Value}
		}
		return metaVal{kind: kindString, str: n.Value}
	}
	return metaVal{}
}

// ---- rules ----------------------------------------------------------------

// findings runs the schema rules over a page's front matter.
//
// **Requires:** m is the page's parse, nil when it has no block; p its path.
// **Ensures:** invalid YAML gives exactly one whole-file error; otherwise one
// finding per problem, keys in file order and then missing required keys in
// schema order; a key the schema does not define is never reported.
func (s *Schema) findings(m *metaDoc, p string) []Finding {
	ctx := pageContext(p)
	if m != nil && m.err != "" {
		return []Finding{{
			Severity: SeverityError, Code: CodeFrontMatterYAML,
			Message: "The page settings aren't valid YAML: " + m.err,
			Anchor:  Anchor{Kind: AnchorFile},
		}}
	}
	var out []Finding
	present := map[string]bool{}
	var keys []metaKey
	if m != nil {
		keys = m.keys
	}
	for _, k := range keys {
		f, ok := s.field(k.name)
		if ok && !f.appliesIn(ctx) {
			continue
		}
		if !ok {
			var spelling string
			f, spelling, ok = s.caseMatch(k.name, ctx)
			if !ok {
				continue
			}
			out = append(out, caseFinding(f, k, spelling, m))
		}
		if !k.val.empty() {
			present[f.Key] = true
		}
		if isTextType(f.Type) && (k.val.kind == kindNumber || k.val.kind == kindBool || k.val.kind == kindDate) {
			out = append(out, bareScalarFinding(f, k))
		} else if code, msg := checkValue(f, k.val); msg != "" {
			out = append(out, keyFinding(f.Key, SeverityError, code, fmt.Sprintf("%s: %s", f.label(), msg), k.line))
		}
	}
	for _, f := range s.Fields {
		if f.Required && f.appliesIn(ctx) && !present[f.Key] {
			out = append(out, keyFinding(f.Key, SeverityError, CodeFrontMatterRequired, fmt.Sprintf("%s is required.", f.label()), 0))
		}
	}
	return out
}

func keyFinding(key, sev, code, msg string, line int) Finding {
	return Finding{Severity: sev, Code: code, Message: msg, Anchor: Anchor{Kind: AnchorKey, Key: key}, Line: line}
}

func isTextType(t string) bool {
	return t == FieldText || t == FieldLongText || t == FieldPerson
}

func kindName(k metaKind) string {
	switch k {
	case kindNumber:
		return "a number"
	case kindBool:
		return "true or false"
	case kindDate:
		return "a date"
	case kindList:
		return "list"
	case kindMap:
		return "group of settings"
	}
	return "a value"
}

// checkValue returns the code and message when v does not fit f's type.
func checkValue(f SchemaField, v metaVal) (code, msg string) {
	if v.kind == kindNull || f.Type == FieldRecord {
		return "", ""
	}
	switch f.Type {
	case FieldText, FieldLongText, FieldPerson:
		switch v.kind {
		case kindString, kindNumber, kindBool, kindDate: // bare scalars are warned about by the caller
		default:
			return CodeFrontMatterType, "should be text, not a " + kindName(v.kind) + "."
		}
	case FieldNumber:
		if v.kind != kindNumber {
			return CodeFrontMatterType, "should be a number."
		}
	case FieldSwitch:
		if v.kind != kindBool {
			return CodeFrontMatterType, "should be true or false."
		}
	case FieldDate:
		if v.kind != kindDate {
			return CodeFrontMatterType, "should be a date such as 2026-03-01."
		}
	case FieldTags:
		if v.kind == kindString {
			return "", ""
		}
		if v.kind != kindList {
			return CodeFrontMatterType, "should be a list."
		}
		for _, it := range v.items {
			if _, ok := it.scalar(); !ok {
				return CodeFrontMatterType, "should be a flat list of words or names."
			}
		}
	case FieldChoice:
		s, ok := v.scalar()
		if !ok {
			return CodeFrontMatterChoice, "should be one of the listed choices."
		}
		for _, c := range f.Choices {
			if c == s {
				return "", ""
			}
		}
		return CodeFrontMatterChoice, fmt.Sprintf("%q isn't one of the choices (%s).", s, strings.Join(f.Choices, ", "))
	}
	return "", ""
}

// caseFinding is the warning for a key that differs from its defined spelling
// only by letter case. Its fix replaces the key name; it is offered only when
// the defined spelling is not already a key of the page.
func caseFinding(f SchemaField, k metaKey, spelling string, m *metaDoc) Finding {
	d := keyFinding(f.Key, SeverityWarning, CodeFrontMatterCase,
		fmt.Sprintf("%q should be written %q. Keys are case sensitive, so this one may be ignored.", k.name, spelling), k.line)
	if !m.has(spelling) {
		d.Fixes = []Fix{{Label: fmt.Sprintf("Rename to %q", spelling), Replace: spelling}}
	}
	return d
}

// bareScalarFinding warns that a text field was written as a bare number,
// boolean or date, which YAML reads as that type (1.10 reads as 1.1). The fix
// replaces the value with its source text in double quotes.
func bareScalarFinding(f SchemaField, k metaKey) Finding {
	lex, ok := k.lexeme, k.hasLex
	if !ok {
		lex, _ = k.val.scalar()
	}
	msg := fmt.Sprintf("%s: unquoted, %s is read as %s, not text.", f.label(), lex, kindName(k.val.kind))
	if k.val.kind == kindNumber {
		if s, _ := k.val.scalar(); s != lex {
			msg = fmt.Sprintf("%s: unquoted, %s reads as %s, not as the text you wrote.", f.label(), lex, s)
		}
	}
	d := keyFinding(f.Key, SeverityWarning, CodeFrontMatterBareScalar, msg, k.line)
	if ok {
		q := quoteYAML(lex)
		d.Fixes = []Fix{{Label: "Quote as " + q, Replace: q}}
	}
	return d
}

// quoteYAML writes s as a double-quoted YAML scalar.
func quoteYAML(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == '"':
			b.WriteString(`\"`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f || r == 0x85 || r == 0x2028 || r == 0x2029:
			b.WriteString(`\u`)
			h := strings.ToUpper(strconv.FormatInt(int64(r), 16))
			b.WriteString(strings.Repeat("0", 4-len(h)) + h)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
