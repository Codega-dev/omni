package plugin

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
)

// Card and page views: a plugin serves glimmer files the same designer
// edits everywhere else. View files live beside the plugin (cards/ for
// repeatable pure-composition units, pages/ for the at-most-one full
// view, one <kind>.glimmer.go each), opened directly by garnish's folder
// loader where it can read disk, and served over "<name>.views.describe"
// everywhere else (a wasm garnish has no filesystem to read).
//
// A "glimmer file" is compilable Go configuration: the Build() method
// declares the layout tree, models.Dataset / RecordBinding vars declare
// the data half of the bindings, and command wires declare controller
// calls — all parsed with go/ast, never executed. garnish parses dev
// files with goread.Parse and runtime bytes with goread.ParseSource,
// then materializes through the shared GlimmerView renderer: known widget
// types render, unknown types degrade to notes, unknown commands are
// no-ops. A served file can never execute.
//
// The describe envelope carries kind, view, and source per view. Series
// and funnel bindings stay compiled for now (like relation option
// lists): extend both sides together when a plugin genuinely needs to
// serve one, per the SDK rule — never a unilateral shape change.

// View is one entry of a views.describe answer: the kind it renders,
// the typed view to fetch, and the Go source. garnish parses Source with
// go/ast (goread.ParseSource) — it is never compiled or executed, in the
// designer or at runtime.
type View struct {
	Kind string
	View string
	// Source is the raw <kind>.glimmer.go file bytes as text.
	Source string
	// States, when non-empty, holds one served doc per workflow-state
	// name for rows in that state (garnish's StateDocs): the host mounts
	// the matching variant and falls back to Source otherwise. Empty
	// keeps the single-doc behavior byte-identical.
	States []StateView
}

// StateView is one per-state variant doc: the workflow state display
// name it renders plus the raw <state>.glimmer.go bytes.
type StateView struct {
	State  string
	Source string
}

// ServeViewsDescribe returns the "<name>.views.describe" handler body for
// views: the {views: [{kind, view, source, states?}]} envelope garnish
// decodes. Entries without states omit the key. Extracted pure (like the
// config handlers) so tests exercise the exact bytes the handler serves.
func ServeViewsDescribe(views []View) HandleFunc {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		out := make([]map[string]any, 0, len(views))
		for _, entry := range views {
			doc := map[string]any{
				"kind":   entry.Kind,
				"view":   entry.View,
				"source": entry.Source,
			}
			if len(entry.States) > 0 {
				states := make([]map[string]any, 0, len(entry.States))
				for _, st := range entry.States {
					states = append(states, map[string]any{
						"state":  st.State,
						"source": st.Source,
					})
				}
				doc["states"] = states
			}
			out = append(out, doc)
		}
		return json.Marshal(map[string]any{"views": out})
	}
}

// ViewFileKind splits a view filename into its kind slug:
// <kind>.glimmer.go. Anything else is not a view file.
func ViewFileKind(name string) (kind string, ok bool) {
	if k, found := strings.CutSuffix(name, ".glimmer.go"); found && k != "" {
		return k, true
	}
	return "", false
}

// ValidateGoSource checks served Go source without executing it: it must
// parse with the stdlib parser (no Ebiten, no garnish imports —
// headless-safe) and declare a Build method, the editable surface gowrite
// rewrites and goread parses. Nil means the source is servable; garnish
// does the full catalog validation after parsing.
func ValidateGoSource(filename string, src []byte) []string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return []string{"unparseable Go: " + err.Error()}
	}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name == nil || fn.Name.Name != "Build" {
			continue
		}
		if fn.Recv != nil && len(fn.Recv.List) > 0 {
			return nil
		}
	}
	return []string{"no Build() method with receiver — not a .glimmer.go file"}
}

// LoadViewsFromDir reads every view file under dir and returns the
// servable views plus per-file rejection reasons, one View per kind
// carrying its Source. It reads the directory root plus its cards/ and
// pages/ subfolders (later wins on duplicate kinds). Invalid files never
// register. The plugin itself stays headless: this uses stdlib go/parser
// only, never glimmer or garnish imports. A plugin serves its own views
// with ServeShippedViews, which needs no folder at run time.
func LoadViewsFromDir(dir string) (views []View, rejected map[string][]string) {
	if _, err := os.Stat(dir); err != nil {
		return nil, map[string][]string{"": {"unreadable dir: " + err.Error()}}
	}
	return loadViews(os.DirFS(dir))
}

// loadViews is LoadViewsFromDir over any file system, a missing folder being
// one without views.
func loadViews(files fs.FS) (views []View, rejected map[string][]string) {
	rejected = map[string][]string{}
	merged := map[string]View{}
	for _, dir := range []string{".", "cards", "pages"} {
		entries, err := fs.ReadDir(files, dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			kind, ok := ViewFileKind(e.Name())
			if !ok || e.IsDir() {
				continue
			}
			raw, err := fs.ReadFile(files, path.Join(dir, e.Name()))
			if err != nil {
				rejected[kind] = append(rejected[kind], "unreadable file: "+err.Error())
				continue
			}
			if reasons := ValidateGoSource(e.Name(), raw); len(reasons) > 0 {
				rejected[kind] = append(rejected[kind], reasons...)
				continue
			}
			merged[kind] = View{Kind: kind, Source: string(raw)}
		}
	}
	for _, kind := range slices.Sorted(maps.Keys(merged)) {
		views = append(views, merged[kind])
	}
	return views, rejected
}
