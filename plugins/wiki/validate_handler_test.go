package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/validate"
)

// treeSource serves invented trees by worktree name.
type treeSource struct {
	trees map[string]map[string]string
}

func (t treeSource) listing(wt string) validate.Listing {
	var paths []string
	for p := range t.trees[wt] {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	l := validate.Listing{}
	sum := wt
	for _, p := range paths {
		v := backend.BlobVersion([]byte(t.trees[wt][p]))
		l.Files = append(l.Files, validate.File{Path: p, Version: v})
		sum += p + v
	}
	l.Head = backend.BlobVersion([]byte(sum))
	return l
}
func (t treeSource) Head(_ context.Context, wt string) (string, error) { return t.listing(wt).Head, nil }
func (t treeSource) Listing(_ context.Context, wt string) (validate.Listing, error) {
	return t.listing(wt), nil
}
func (t treeSource) Blob(_ context.Context, v string) ([]byte, error) {
	for _, tree := range t.trees {
		for _, c := range tree {
			if backend.BlobVersion([]byte(c)) == v {
				return []byte(c), nil
			}
		}
	}
	return nil, fmt.Errorf("no blob %s", v)
}

// treeGate answers a draft's changes as the paths its tree differs from
// trunk's on (these trees never diverge from a moved trunk). It publishes
// nothing.
type treeGate struct{ treeSource }

func (g treeGate) Changes(_ context.Context, draft string) (backend.Changes, error) {
	trunk, tree := g.trees[""], g.trees[draft]
	out := backend.Changes{Head: g.listing(draft).Head, Trunk: g.listing("").Head}
	for p, c := range tree {
		if old, ok := trunk[p]; !ok || old != c {
			out.Files = append(out.Files, backend.Change{Path: p, Status: "M"})
		}
	}
	for p := range trunk {
		if _, ok := tree[p]; !ok {
			out.Files = append(out.Files, backend.Change{Path: p, Status: "D"})
		}
	}
	return out, nil
}
func (treeGate) Capabilities() []backend.Capability {
	return []backend.Capability{backend.CapReader, backend.CapDrafts, backend.CapPublish, backend.CapDraftFiles}
}
func (treeGate) List(context.Context) ([]backend.FileMeta, error) { return nil, nil }
func (treeGate) Read(_ context.Context, p string) ([]byte, error) {
	return nil, fmt.Errorf("treeGate reads nothing: %s", p)
}
func (treeGate) CreateDraft(context.Context, string) (backend.Draft, error) {
	return backend.Draft{}, fmt.Errorf("treeGate creates nothing")
}
func (treeGate) DiscardDraft(context.Context, string) error {
	return fmt.Errorf("treeGate discards nothing")
}
func (treeGate) Publish(context.Context, backend.PublishRequest) (backend.PublishResult, error) {
	return backend.PublishResult{}, fmt.Errorf("treeGate publishes nothing")
}
func (treeGate) DraftDetails(context.Context, string) (backend.DraftDetails, error) {
	return backend.DraftDetails{}, nil
}
func (treeGate) Drafts(context.Context) ([]backend.DraftRow, error) { return nil, nil }
func (treeGate) ReadMeta(context.Context, string, backend.MetaPick) (backend.MetaState, error) {
	return backend.MetaState{}, nil
}
func (treeGate) WriteMeta(context.Context, string, *string, []backend.MetaOp) (backend.MetaWriteResult, error) {
	return backend.MetaWriteResult{}, fmt.Errorf("treeGate writes nothing")
}

func pg(body string) string { return "---\ntitle: T\n---\n" + body }

func validateServer() *server {
	trunk := map[string]string{
		"guides/install.md": pg("# Steps\n"),
		"guides/start.md":   pg("[i](install.md#steps) [bad](missing.md)\n"),
		"home.md":           pg("[s](guides/start.md)\n"),
	}
	draft := map[string]string{}
	for k, v := range trunk {
		draft[k] = v
	}
	delete(draft, "guides/install.md")
	src := treeSource{map[string]map[string]string{"": trunk, "d1": draft}}
	return &server{val: validate.NewEngine(src, validate.WithSchema(validateSchema())), src: treeGate{src}}
}

type vOut struct {
	Head  string `json:"head"`
	Trunk string `json:"trunk"`
	Files []struct {
		Path     string           `json:"path"`
		Findings []map[string]any `json:"findings"`
	} `json:"files"`
	Counts struct {
		Errors    int `json:"errors"`
		Warnings  int `json:"warnings"`
		NewErrors int `json:"new_errors"`
	} `json:"counts"`
}

func TestValidateOverlayAndNew(t *testing.T) {
	s := validateServer()
	var out vOut
	raw := callHandler(t, s.validate, map[string]any{
		"files": []map[string]string{{"path": "home.md", "source": pg("[s](guides/start.md) [x](nowhere.md) [e]()\n")}},
	})
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.Head == "" || out.Head != out.Trunk {
		t.Errorf("head %q trunk %q", out.Head, out.Trunk)
	}
	if len(out.Files) != 1 || out.Files[0].Path != "home.md" || len(out.Files[0].Findings) != 2 {
		t.Fatalf("%s", raw)
	}
	if out.Counts.Errors != 1 || out.Counts.Warnings != 1 || out.Counts.NewErrors != 1 {
		t.Errorf("%+v", out.Counts)
	}
	f := out.Files[0].Findings[0]
	a := f["anchor"].(map[string]any)
	if f["severity"] != "error" || f["new"] != true || a["kind"] != "link" || a["target"] != "nowhere.md" {
		t.Errorf("%v", f)
	}
}

func TestValidatePreExistingIsNotNew(t *testing.T) {
	s := validateServer()
	var out vOut
	raw := callHandler(t, s.validate, map[string]any{
		"files": []map[string]string{{"path": "guides/start.md", "source": pg("[i](install.md#steps) [bad](missing.md) more\n")}},
	})
	_ = json.Unmarshal(raw, &out)
	if out.Counts.Errors != 1 || out.Counts.NewErrors != 0 {
		t.Fatalf("%s", raw)
	}
}

func TestValidateRemovedBreaksInbound(t *testing.T) {
	s := validateServer()
	var out vOut
	raw := callHandler(t, s.validate, map[string]any{"removed": []string{"guides/install.md"}})
	_ = json.Unmarshal(raw, &out)
	if len(out.Files) != 1 || out.Files[0].Path != "guides/start.md" || out.Counts.NewErrors != 1 {
		t.Fatalf("%s", raw)
	}
}

func TestValidateScopeDraft(t *testing.T) {
	s := validateServer()
	var out vOut
	raw := callHandler(t, s.validate, map[string]any{"draft": "d1", "scope": "draft"})
	_ = json.Unmarshal(raw, &out)
	if out.Head == out.Trunk || len(out.Files) != 1 || out.Files[0].Path != "guides/start.md" || out.Counts.NewErrors != 1 {
		t.Fatalf("%s", raw)
	}
	// The same draft in change scope with nothing changed reports nothing.
	raw = callHandler(t, s.validate, map[string]any{"draft": "d1"})
	_ = json.Unmarshal(raw, &out)
	if len(out.Files) != 0 {
		t.Fatalf("%s", raw)
	}
}

func TestValidateRefusals(t *testing.T) {
	s := validateServer()
	for name, req := range map[string]map[string]any{
		"bad scope": {"scope": "all"},
		"bad path":  {"files": []map[string]string{{"path": "../x.md", "source": "x"}}},
		"both":      {"files": []map[string]string{{"path": "a.md", "source": "x"}}, "removed": []string{"a.md"}},
	} {
		if err := callHandlerErr(t, s.validate, req); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if err := callHandlerErr(t, (&server{}).validate, map[string]any{}); err == nil || !strings.Contains(err.Error(), "git backend") {
		t.Errorf("server backend: %v", err)
	}
	if err := callHandlerErr(t, (&server{}).inbound, map[string]any{"paths": []string{"a.md"}}); err == nil {
		t.Error("inbound on the server backend")
	}
}

func TestInboundHandler(t *testing.T) {
	s := validateServer()
	var out struct {
		Links []map[string]any `json:"links"`
	}
	raw := callHandler(t, s.inbound, map[string]any{"paths": []string{"guides/install.md"}})
	_ = json.Unmarshal(raw, &out)
	if len(out.Links) != 1 || out.Links[0]["from"] != "guides/start.md" || out.Links[0]["target"] != "install.md#steps" ||
		out.Links[0]["text"] != "i" || out.Links[0]["to"] != "guides/install.md" {
		t.Fatalf("%s", raw)
	}
	raw = callHandler(t, s.inbound, map[string]any{"paths": []string{"home.md"}})
	if strings.Contains(string(raw), "null") {
		t.Errorf("empty list must be []: %s", raw)
	}
	raw = callHandler(t, s.inbound, map[string]any{"paths": []string{"guides/install.md"}, "draft": "d1"})
	if !strings.Contains(string(raw), `"links":[]`) {
		t.Errorf("%s", raw)
	}
	if err := callHandlerErr(t, s.inbound, map[string]any{}); err == nil {
		t.Error("empty paths")
	}
}

func TestValidateSchemaAndImageFindings(t *testing.T) {
	s := validateServer()
	var out vOut
	raw := callHandler(t, s.validate, map[string]any{
		"files": []map[string]string{
			{"path": "guides/new.md", "source": "---\nOrder: 2\nversion: 1.10\n---\n![x](images/gone.png)\n"},
			{"path": "guides/bad.md", "source": "---\ntitle: [oops\n---\n"},
			{"path": "guides/_index.md", "source": "---\ntitle: G\nbookCollapseSection: \"x\"\n---\n"},
		},
	})
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, f := range out.Files {
		for _, x := range f.Findings {
			a := x["anchor"].(map[string]any)
			got[f.Path] = append(got[f.Path], x["code"].(string)+":"+x["severity"].(string)+":"+a["kind"].(string))
		}
	}
	want := map[string][]string{
		"guides/new.md": {
			"frontmatter_case:warning:key", "frontmatter_bare_scalar:warning:key",
			"frontmatter_required:error:key", "broken_image:error:image",
		},
		"guides/bad.md":    {"frontmatter_yaml:error:file"},
		"guides/_index.md": {"frontmatter_type:error:key"},
	}
	if len(got) != len(want) {
		t.Fatalf("%s", raw)
	}
	for p, w := range want {
		if strings.Join(got[p], " ") != strings.Join(w, " ") {
			t.Errorf("%s: got %v, want %v", p, got[p], w)
		}
	}
	if out.Counts.Errors != 4 || out.Counts.NewErrors != 4 || out.Counts.Warnings != 2 {
		t.Errorf("%+v", out.Counts)
	}
}

func TestValidateSchemaMirrorsTheMetaSchema(t *testing.T) {
	sc := validateSchema()
	if len(sc.Fields) != len(wikiMetaFields) {
		t.Fatalf("%d fields, want %d", len(sc.Fields), len(wikiMetaFields))
	}
	for i, f := range wikiMetaFields {
		g := sc.Fields[i]
		if g.Key != f.Key || g.Type != f.Type || g.Required != f.Required || strings.Join(g.Aliases, ",") != strings.Join(f.Aliases, ",") ||
			strings.Join(g.AppliesTo, ",") != strings.Join(f.AppliesTo, ",") {
			t.Errorf("field %s differs: %+v", f.Key, g)
		}
	}
}
