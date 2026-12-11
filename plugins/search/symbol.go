package main

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"strings"

	"example.com/omni-plugin-search/internal/glfm"
	"example.com/omni-plugin-search/internal/search"
	"example.com/omni/plugin"
)

// Views search.symbol can render.
const (
	viewStruct = "struct" // the declaration plus its fields, methods, and file neighbours
	viewDecl   = "decl"   // just the declaration
	viewList   = "list"   // name + signature for everything matching a prefix
)

// symbolMatchLimit bounds how many declarations one lookup returns. A
// symbol name is rarely ambiguous across repos; this only guards against a
// prefix listing running away.
const symbolMatchLimit = 50

// symbolField is one struct field in a struct view.
type symbolField struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Doc      string `json:"doc,omitempty"`
	Exported bool   `json:"exported"`
}

// symbolFunc is a method or a neighbouring function.
type symbolFunc struct {
	Name      string `json:"name"`
	Receiver  string `json:"receiver,omitempty"`
	Signature string `json:"signature"`
	Doc       string `json:"doc,omitempty"`
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// symbolMatch is one declaration and everything gathered around it.
type symbolMatch struct {
	RepoID    string `json:"repo_id"`
	Path      string `json:"path"`
	Package   string `json:"package,omitempty"`
	Symbol    string `json:"symbol"`
	Kind      string `json:"kind"`
	Doc       string `json:"doc,omitempty"`
	Decl      string `json:"decl,omitempty"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`

	Fields        []symbolField `json:"fields,omitempty"`
	Methods       []symbolFunc  `json:"methods,omitempty"`
	FuncsSameFile []symbolFunc  `json:"funcs_same_file,omitempty"`

	GLFM string `json:"glfm,omitempty"`
}

// symbol answers "what is this thing" for a named declaration.
//
// The struct view is assembled at query time from two sources that each
// know something the other does not. Indexed metadata knows where every
// method on a receiver lives, including methods declared in other files —
// that is a lookup, not a parse. The document body knows the field list and
// the file's other exported functions, which need an AST. Combining them
// answers "all the public fields and methods of this type, plus the
// functions that come with it" in one round trip.
//
// What it deliberately does not do: cross-file references and
// implementations-of-interface. Both need full type resolution over a
// buildable workspace, and this plugin holds file bodies, not a build.
func (s *server) symbol(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Symbol            string `json:"symbol"`
		RepoID            string `json:"repo_id"`
		View              string `json:"view"`
		IncludeUnexported bool   `json:"include_unexported"`
		GLFM              bool   `json:"glfm"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	req.Symbol = strings.TrimSpace(req.Symbol)
	if req.Symbol == "" {
		return nil, fmt.Errorf("symbol is required")
	}
	if req.View == "" {
		req.View = viewStruct
	}
	// A qualified name ("editors.Editor") addresses the same declaration as
	// its bare form; the index stores symbols unqualified.
	lookup := req.Symbol
	if i := strings.LastIndex(lookup, "."); i >= 0 && req.View != viewDecl {
		if _, isMethod := methodParts(lookup); !isMethod {
			lookup = lookup[i+1:]
		}
	}

	callerID, hasID := plugin.IdentityFromContext(ctx)
	principals := callerPrincipals(callerID, hasID)
	repoIDs, err := s.visibleRepoIDs(ctx, req.RepoID, callerID, hasID)
	if err != nil {
		return nil, err
	}
	if len(repoIDs) == 0 {
		return jsonOK(map[string]any{"matches": []symbolMatch{}})
	}

	if req.View == viewList {
		hits, err := s.pgSearch.SymbolPrefixQuery(ctx, repoIDs, principals, lookup, symbolMatchLimit)
		if err != nil {
			return nil, err
		}
		return jsonOK(map[string]any{"matches": s.listMatches(hits, req.GLFM)})
	}

	hits, err := s.pgSearch.SymbolQuery(ctx, repoIDs, principals, lookup, "", symbolMatchLimit)
	if err != nil {
		return nil, err
	}
	matches := make([]symbolMatch, 0, len(hits))
	for _, h := range hits {
		m := symbolMatch{
			RepoID: h.RepoID, Path: h.Path, Symbol: h.Symbol, Kind: h.Kind,
			StartLine: h.StartLine, EndLine: h.EndLine,
			Package: packageOf(h.SectionParents),
		}
		m.Doc, m.Decl = splitDocAndDecl(h.Content)

		if req.View == viewStruct {
			s.enrichStruct(ctx, &m, h, repoIDs, principals, req.IncludeUnexported)
		}
		if req.GLFM {
			m.GLFM = renderSymbolGLFM(m)
		}
		matches = append(matches, m)
	}
	return jsonOK(map[string]any{"matches": matches})
}

// enrichStruct fills in the parts of a struct view that the declaration
// alone does not carry: methods from anywhere in the visible repos, and
// fields plus sibling functions from the defining file's source.
func (s *server) enrichStruct(ctx context.Context, m *symbolMatch, h search.KNNResult, repoIDs, principals []string, includeUnexported bool) {
	if h.Kind == "type" {
		methods, err := s.pgSearch.ReceiverQuery(ctx, repoIDs, principals, h.Symbol, symbolMatchLimit)
		if err == nil {
			for _, mh := range methods {
				name := mh.Symbol
				if _, after, ok := strings.Cut(mh.Symbol, "."); ok {
					name = after
				}
				if !includeUnexported && !ast.IsExported(name) {
					continue
				}
				doc, decl := splitDocAndDecl(mh.Content)
				m.Methods = append(m.Methods, symbolFunc{
					Name: name, Receiver: mh.Receiver,
					Signature: firstLineOf(decl), Doc: doc,
					Path: mh.Path, StartLine: mh.StartLine, EndLine: mh.EndLine,
				})
			}
		}
	}

	src, err := s.db.GetDocContent(ctx, h.RepoID, h.DocID)
	if err != nil || src == "" {
		return // pre-content document; metadata-only view is still useful
	}
	fields, funcs := parseFileAround(src, h.Symbol, h.Path, includeUnexported)
	m.Fields = fields
	m.FuncsSameFile = funcs
}

// parseFileAround parses one Go file and extracts the named type's fields
// plus the file's other top-level functions. Returns nothing when the file
// does not parse — a struct view without fields still beats an error.
func parseFileAround(src, symbol, docPath string, includeUnexported bool) ([]symbolField, []symbolFunc) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		return nil, nil
	}
	keep := func(name string) bool { return includeUnexported || ast.IsExported(name) }

	var fields []symbolField
	var funcs []symbolFunc
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			if d.Tok != token.TYPE {
				continue
			}
			for _, spec := range d.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || ts.Name.Name != symbol {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok || st.Fields == nil {
					continue
				}
				for _, f := range st.Fields.List {
					typ := exprString(fset, f.Type)
					doc := commentText(f.Doc)
					if len(f.Names) == 0 { // embedded
						name := typ
						if i := strings.LastIndexAny(name, ".*"); i >= 0 {
							name = name[i+1:]
						}
						if keep(name) {
							fields = append(fields, symbolField{Name: name, Type: typ, Doc: doc, Exported: ast.IsExported(name)})
						}
						continue
					}
					for _, n := range f.Names {
						if !keep(n.Name) {
							continue
						}
						fields = append(fields, symbolField{
							Name: n.Name, Type: typ, Doc: doc, Exported: ast.IsExported(n.Name),
						})
					}
				}
			}
		case *ast.FuncDecl:
			// Methods are gathered from the index instead, since they may
			// live in other files; this is the plain-function neighbourhood.
			if d.Recv != nil || !keep(d.Name.Name) {
				continue
			}
			funcs = append(funcs, symbolFunc{
				Name:      d.Name.Name,
				Signature: funcSignatureOf(fset, d),
				Doc:       commentText(d.Doc),
				Path:      docPath,
				StartLine: fset.Position(d.Pos()).Line,
				EndLine:   fset.Position(d.End()).Line,
			})
		}
	}
	return fields, funcs
}

// listMatches renders the lightweight prefix listing.
func (s *server) listMatches(hits []search.KNNResult, wantGLFM bool) []symbolMatch {
	out := make([]symbolMatch, 0, len(hits))
	for _, h := range hits {
		doc, decl := splitDocAndDecl(h.Content)
		m := symbolMatch{
			RepoID: h.RepoID, Path: h.Path, Symbol: h.Symbol, Kind: h.Kind,
			StartLine: h.StartLine, EndLine: h.EndLine,
			Package: packageOf(h.SectionParents),
			Doc:     firstLineOf(doc), Decl: firstLineOf(decl),
		}
		if wantGLFM {
			m.GLFM = fmt.Sprintf("- %s %s — %s\n", m.Kind, m.Symbol,
				glfm.Citation(m.Path, m.StartLine, m.EndLine))
		}
		out = append(out, m)
	}
	return out
}

// renderSymbolGLFM renders a symbol card: the declaration fenced with its
// citation, then its fields, methods, and file neighbours as lists.
func renderSymbolGLFM(m symbolMatch) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "### %s %s\n\n", m.Kind, m.Symbol)
	if m.Doc != "" {
		sb.WriteString(m.Doc + "\n\n")
	}
	if m.Decl != "" {
		sb.WriteString(glfm.DeclBlock("go", m.Decl, m.Path, m.StartLine, m.EndLine))
	}
	writeList := func(heading string, items []symbolFunc) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(&sb, "\n**%s**\n\n", heading)
		for _, f := range items {
			fmt.Fprintf(&sb, "- `%s`", oneLine(f.Signature))
			if d := firstSentence(f.Doc); d != "" {
				fmt.Fprintf(&sb, " — %s", d)
			}
			if cite := glfm.Citation(f.Path, f.StartLine, f.EndLine); cite != "" {
				fmt.Fprintf(&sb, " %s", cite)
			}
			sb.WriteByte('\n')
		}
	}
	if len(m.Fields) > 0 {
		sb.WriteString("\n**Fields**\n\n")
		for _, f := range m.Fields {
			fmt.Fprintf(&sb, "- `%s %s`", f.Name, oneLine(f.Type))
			if d := firstSentence(f.Doc); d != "" {
				fmt.Fprintf(&sb, " — %s", d)
			}
			sb.WriteByte('\n')
		}
	}
	writeList("Methods", m.Methods)
	writeList("Functions in the same file", m.FuncsSameFile)
	return sb.String()
}

// visibleRepoIDs resolves the repo scope: one named repo when given, else
// every repo the caller can see.
func (s *server) visibleRepoIDs(ctx context.Context, repoID string, callerID plugin.Identity, hasID bool) ([]string, error) {
	if repoID != "" {
		r, err := s.db.GetRepo(ctx, repoID)
		if err != nil {
			return nil, fmt.Errorf("unknown repo %q: %w", repoID, err)
		}
		if !callerCanSee(r.AllowedGroups, callerID.GroupIDs, hasID) {
			return nil, fmt.Errorf("unknown repo %q", repoID)
		}
		return []string{repoID}, nil
	}
	all, err := s.db.ListRepos(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, r := range all {
		if callerCanSee(r.AllowedGroups, callerID.GroupIDs, hasID) {
			ids = append(ids, r.RepoID)
		}
	}
	return ids, nil
}

// ---- text helpers -----------------------------------------------------------

// splitDocAndDecl separates a stored declaration's leading doc comment from
// the declaration itself. Chunk content is "doc comment + declaration"
// verbatim, so the split is the first line that is not a comment.
func splitDocAndDecl(content string) (doc, decl string) {
	lines := strings.Split(content, "\n")
	i := 0
	for i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), "//") {
		i++
	}
	doc = strings.TrimSpace(strings.Join(lines[:i], "\n"))
	decl = strings.TrimSpace(strings.Join(lines[i:], "\n"))
	return doc, decl
}

// methodParts splits "Type.Method" into its halves. Reports false when the
// name is not in that form.
func methodParts(symbol string) (recv string, ok bool) {
	before, _, found := strings.Cut(symbol, ".")
	if !found || before == "" {
		return "", false
	}
	// A method symbol's first half names a type, which starts with a letter
	// and holds no dots — distinguishing "Editor.Source" from "pkg.Type".
	return before, ast.IsExported(before) || !strings.Contains(before, ".")
}

// packageOf extracts the package name from a section's ancestor titles,
// which start with "package <name>".
func packageOf(parents []string) string {
	for _, p := range parents {
		if name, ok := strings.CutPrefix(p, "package "); ok {
			return name
		}
	}
	return ""
}

// firstLineOf returns the first non-empty line of s.
func firstLineOf(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}

// firstSentence reduces a doc comment to its opening sentence with the
// comment markers stripped — enough to say what a member is for in a list.
func firstSentence(doc string) string {
	var b strings.Builder
	for _, line := range strings.Split(doc, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "//"))
		if line == "" {
			break
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(line)
		if i := strings.Index(line, ". "); i >= 0 {
			break
		}
		if strings.HasSuffix(line, ".") {
			break
		}
	}
	s := strings.TrimSpace(b.String())
	if i := strings.Index(s, ". "); i >= 0 {
		s = s[:i+1]
	}
	return s
}

// oneLine collapses a multi-line signature or type so it fits a list item —
// a line break inside inline code would end the span.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// exprString renders a type expression as source.
func exprString(fset *token.FileSet, e ast.Expr) string {
	var sb strings.Builder
	if err := printer.Fprint(&sb, fset, e); err != nil {
		return ""
	}
	return sb.String()
}

// funcSignatureOf renders a function's signature without its body.
func funcSignatureOf(fset *token.FileSet, d *ast.FuncDecl) string {
	shallow := *d
	shallow.Body = nil
	shallow.Doc = nil
	var sb strings.Builder
	if err := printer.Fprint(&sb, fset, &shallow); err != nil {
		return "func " + d.Name.Name
	}
	return strings.TrimSpace(sb.String())
}

// commentText renders a doc comment group as text.
func commentText(g *ast.CommentGroup) string {
	if g == nil {
		return ""
	}
	return strings.TrimSpace(g.Text())
}
