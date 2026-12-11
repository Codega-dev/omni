package pipeline

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"strings"
)

// goDeclMaxBytes bounds the source captured for a single declaration
// section. Whole-declaration retrieval reads the stored document and
// slices it by line range, so this cap only bounds what the chunk itself
// carries — a long body past this point adds little retrieval signal.
const goDeclMaxBytes = 8000

// GoParser extracts sections from Go source files.
//
// The tree it emits mirrors the language's own structure so a query can
// ask about a type and reach its methods:
//
//	L1  package <name>            — the package comment
//	L2  type Editor               — doc + full type declaration (fields included)
//	L3  func Editor.Source        — nested under the type it is declared with
//	L2  func NewEditor            — plain functions stay at the package level
//	L2  const MaxChunkChars …     — const/var blocks
//
// A method whose receiver type is declared in another file still records
// that receiver and names it in Parents, so gathering a type's methods
// across files is a metadata query rather than a parse.
//
// Unexported declarations are indexed alongside exported ones: an
// unexported helper is exactly what a "how does this work" question needs
// to find, and exported-ness stays derivable from the symbol's
// capitalization. Doc comments are preserved verbatim — they carry the
// **invariant:** lines that matter most for retrieval. Input that does
// not parse as Go falls back to the length parser's single flat section.
//
// **invariant:** none — see individual exported symbols.
type GoParser struct{}

func (GoParser) Parse(content []byte) []Section {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", content, parser.ParseComments)
	if err != nil {
		return LengthParser{}.Parse(content)
	}

	src := string(content)
	slice := func(from, to token.Pos) string {
		return src[fset.Position(from).Offset:fset.Position(to).Offset]
	}
	lineOf := func(p token.Pos) int { return fset.Position(p).Line }
	// docStart widens a declaration's start to include its doc comment, so
	// the emitted source is verbatim doc + declaration.
	docStart := func(doc *ast.CommentGroup, declPos token.Pos) token.Pos {
		if doc != nil {
			return doc.Pos()
		}
		return declPos
	}
	docText := func(doc *ast.CommentGroup) string {
		if doc == nil {
			return ""
		}
		return strings.TrimSpace(slice(doc.Pos(), doc.End()))
	}

	pkgTitle := "package " + file.Name.Name

	// typeIndex maps a type name declared in this file to its position in
	// out, so methods can be appended directly after their type.
	var out []Section
	typeIndex := map[string]int{}

	if file.Doc != nil {
		out = append(out, Section{
			Level:     1,
			Title:     pkgTitle,
			Content:   docText(file.Doc),
			StartLine: lineOf(file.Doc.Pos()),
			EndLine:   lineOf(file.Doc.End()),
			Kind:      "package",
			Symbol:    file.Name.Name,
		})
	}

	// Types first so a method declared above its type still nests under it.
	for _, decl := range file.Decls {
		d, ok := decl.(*ast.GenDecl)
		if !ok || d.Tok != token.TYPE {
			continue
		}
		for _, spec := range d.Specs {
			ts := spec.(*ast.TypeSpec)
			var body string
			var doc *ast.CommentGroup
			start := ts.Pos()
			if len(d.Specs) == 1 {
				doc = d.Doc
				start = docStart(d.Doc, d.Pos())
				body = slice(start, d.End())
			} else {
				// Grouped type block: re-attach the keyword so the section
				// reads as a standalone declaration.
				doc = ts.Doc
				start = docStart(ts.Doc, ts.Pos())
				body = "type " + slice(start, ts.End())
			}
			typeIndex[ts.Name.Name] = len(out)
			out = append(out, Section{
				Level:     2,
				Parents:   []string{pkgTitle},
				Title:     "type " + ts.Name.Name,
				Content:   truncateAtLine(body, goDeclMaxBytes),
				StartLine: lineOf(start),
				EndLine:   lineOf(ts.End()),
				Kind:      "type",
				Symbol:    ts.Name.Name,
				EmbedText: joinNonEmpty(docText(doc), "type "+ts.Name.Name),
			})
		}
	}

	// Everything else, inserting methods after their receiver's type.
	insertAfterType := func(recv string, sec Section) {
		idx, ok := typeIndex[recv]
		if !ok {
			out = append(out, sec)
			return
		}
		// Insert after the type and any methods already placed under it.
		at := idx + 1
		for at < len(out) && out[at].Level > 2 {
			at++
		}
		out = append(out, Section{})
		copy(out[at+1:], out[at:])
		out[at] = sec
		// Sections after the insertion point shifted down by one.
		for name, i := range typeIndex {
			if i >= at {
				typeIndex[name] = i + 1
			}
		}
	}

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			recv := recvTypeName(d.Recv)
			title := "func " + d.Name.Name
			kind := "func"
			if recv != "" {
				title = "func " + recv + "." + d.Name.Name
				kind = "method"
			}
			symbol := d.Name.Name
			if recv != "" {
				symbol = recv + "." + d.Name.Name
			}
			start := docStart(d.Doc, d.Pos())
			sec := Section{
				Level:     2,
				Parents:   []string{pkgTitle},
				Title:     title,
				Content:   truncateAtLine(slice(start, d.End()), goDeclMaxBytes),
				StartLine: lineOf(start),
				EndLine:   lineOf(d.End()),
				Kind:      kind,
				Symbol:    symbol,
				Receiver:  recv,
				EmbedText: joinNonEmpty(docText(d.Doc), funcSignature(fset, d)),
			}
			if recv != "" {
				sec.Level = 3
				sec.Parents = []string{pkgTitle, "type " + recv}
				insertAfterType(recv, sec)
				continue
			}
			out = append(out, sec)

		case *ast.GenDecl:
			if d.Tok != token.CONST && d.Tok != token.VAR {
				continue // types handled above; imports carry no retrieval signal
			}
			names := valueNames(d)
			if len(names) == 0 {
				continue
			}
			title := d.Tok.String() + " " + names[0]
			if len(names) > 1 {
				title += " …"
			}
			start := docStart(d.Doc, d.Pos())
			out = append(out, Section{
				Level:     2,
				Parents:   []string{pkgTitle},
				Title:     title,
				Content:   truncateAtLine(slice(start, d.End()), goDeclMaxBytes),
				StartLine: lineOf(start),
				EndLine:   lineOf(d.End()),
				Kind:      d.Tok.String(),
				Symbol:    names[0],
				EmbedText: joinNonEmpty(docText(d.Doc), title),
			})
		}
	}

	if len(out) == 0 {
		// A file with no package comment and no declarations (rare, but a
		// generated stub can be exactly this) still needs one searchable
		// section so the document is not silently absent from the index.
		return []Section{{
			Level: 1, Title: pkgTitle, Content: pkgTitle,
			StartLine: lineOf(file.Package), EndLine: lineOf(file.Package),
			Kind: "package", Symbol: file.Name.Name,
		}}
	}
	return out
}

// funcSignature renders a declaration's signature without its body — the
// half of a function that describes what it does rather than how.
func funcSignature(fset *token.FileSet, d *ast.FuncDecl) string {
	shallow := *d
	shallow.Body = nil
	shallow.Doc = nil
	var sb strings.Builder
	if err := printer.Fprint(&sb, fset, &shallow); err != nil {
		return "func " + d.Name.Name
	}
	return strings.TrimSpace(sb.String())
}

// joinNonEmpty joins the parts that are non-empty with newlines.
func joinNonEmpty(parts ...string) string {
	kept := parts[:0]
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n")
}

// recvTypeName extracts the base type name from a method receiver, stripping
// pointers and type parameters. Returns "" for plain functions.
func recvTypeName(recv *ast.FieldList) string {
	if recv == nil || len(recv.List) == 0 {
		return ""
	}
	t := recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	switch x := t.(type) {
	case *ast.IndexExpr:
		t = x.X
	case *ast.IndexListExpr:
		t = x.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// valueNames lists the identifiers a const/var declaration binds, skipping
// blank identifiers.
func valueNames(d *ast.GenDecl) []string {
	var names []string
	for _, spec := range d.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for _, n := range vs.Names {
			if n.Name != "_" {
				names = append(names, n.Name)
			}
		}
	}
	return names
}

// truncateAtLine caps src at max bytes, cutting at the last line boundary
// before the limit and appending an ellipsis so readers know the body
// continues in the source file.
func truncateAtLine(src string, max int) string {
	if len(src) <= max {
		return src
	}
	cut := strings.LastIndexByte(src[:max], '\n')
	if cut <= 0 {
		cut = max
	}
	return src[:cut] + "\n…"
}
