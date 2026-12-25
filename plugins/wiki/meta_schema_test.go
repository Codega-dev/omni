package main

import (
	"encoding/json"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"
)

// glimmerSchema mirrors glimmer's editors.MetaSchema JSON shape (copied, not
// imported): decoding into it with unknown fields refused proves every name
// the plugin serves is one glimmer reads.
type glimmerChoice struct {
	Value string `json:"value"`
	Label string `json:"label,omitempty"`
}

type glimmerField struct {
	Key         string            `json:"key"`
	Aliases     []string          `json:"aliases"`
	Label       string            `json:"label"`
	Help        string            `json:"help"`
	ContextHelp map[string]string `json:"context_help"`
	Placeholder string            `json:"placeholder"`
	Type        string            `json:"type"`
	Choices     []glimmerChoice   `json:"choices"`
	Required    bool              `json:"required"`
	ReadOnly    bool              `json:"read_only"`
	YAMLOnly    bool              `json:"yaml_only"`
	AppliesTo   []string          `json:"applies_to"`
	Group       string            `json:"group"`
	DefaultOn   bool              `json:"default_on"`
	Invert      bool              `json:"invert"`
	Wide        bool              `json:"wide"`
	Summary     bool              `json:"summary"`
	Standard    string            `json:"standard"`
	Export      string            `json:"export"`
}

type glimmerSchema struct {
	Fields []glimmerField `json:"fields"`
	// The one extra key the wiki adds; glimmer's decoder ignores it.
	GroupsInUse []string `json:"groups_in_use"`
}

var glimmerTypes = map[string]bool{
	"text": true, "longtext": true, "number": true, "switch": true, "date": true,
	"person": true, "tags": true, "choice": true, "record": true,
}

var glimmerStandards = map[string]bool{
	"title": true, "description": true, "language": true, "authors": true,
	"created": true, "modified": true, "tags": true, "version": true,
}

func serveSchema(t *testing.T, s *server) glimmerSchema {
	t.Helper()
	raw := callHandler(t, s.metaSchema, map[string]any{})
	var out glimmerSchema
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// checkGlimmer repeats glimmer's MetaSchema.Check.
func checkGlimmer(t *testing.T, sch glimmerSchema) {
	t.Helper()
	seen := map[string]string{}
	for _, f := range sch.Fields {
		if f.Key == "" {
			t.Fatal("a field has no key")
		}
		if !glimmerTypes[f.Type] {
			t.Errorf("%s: unknown type %q", f.Key, f.Type)
		}
		if f.Type == "choice" && len(f.Choices) == 0 {
			t.Errorf("%s: choice with no choices", f.Key)
		}
		if f.Standard != "" && !glimmerStandards[f.Standard] {
			t.Errorf("%s: unknown standard %q", f.Key, f.Standard)
		}
		if f.Export != "" && f.Export != "internal" {
			t.Errorf("%s: unknown export %q", f.Key, f.Export)
		}
		if f.Label == "" {
			t.Errorf("%s: empty label", f.Key)
		}
		for _, k := range append([]string{f.Key}, f.Aliases...) {
			if prev, dup := seen[k]; dup {
				t.Errorf("%q used by both %q and %q", k, prev, f.Key)
			}
			seen[k] = f.Key
		}
	}
}

func TestMetaSchema_RoundTripsIntoGlimmerShape(t *testing.T) {
	s := &server{}
	raw := callHandler(t, s.metaSchema, map[string]any{})
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields() // every served name must be in glimmer's field set
	var sch glimmerSchema
	if err := dec.Decode(&sch); err != nil {
		t.Fatalf("served JSON has a name glimmer does not read: %v", err)
	}
	checkGlimmer(t, sch)

	// Re-encoding what glimmer would read gives the same fields.
	again, err := json.Marshal(struct {
		Fields []glimmerField `json:"fields"`
	}{sch.Fields})
	if err != nil {
		t.Fatal(err)
	}
	var back glimmerSchema
	if err := json.Unmarshal(again, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.Fields) != len(sch.Fields) || len(sch.Fields) != len(wikiMetaFields) {
		t.Errorf("field counts: served %d, round trip %d, defined %d", len(sch.Fields), len(back.Fields), len(wikiMetaFields))
	}
	if sch.GroupsInUse == nil {
		t.Error("groups_in_use must be an array, never null")
	}
}

func TestMetaSchema_CoreAndGroupFields(t *testing.T) {
	sch := serveSchema(t, &server{})
	by := map[string]glimmerField{}
	for _, f := range sch.Fields {
		by[f.Key] = f
	}
	for _, key := range []string{
		"title", "description", "weight", "hidden", "bookCollapseSection", "owner",
		"signatures", "signed", "hide_signatures", "version", "partial", "always_searchable",
	} {
		if _, ok := by[key]; !ok {
			t.Errorf("missing field %q", key)
		}
	}
	if len(by) != 12 {
		t.Errorf("%d fields; only keys the wiki acts on are defined", len(by))
	}
	if !by["title"].Required || by["title"].Standard != "title" || by["title"].ContextHelp["folder"] == "" {
		t.Errorf("title = %+v", by["title"])
	}
	if strings.Join(by["weight"].Aliases, ",") != "order" || strings.Join(by["hidden"].Aliases, ",") != "bookHidden" ||
		strings.Join(by["signatures"].Aliases, ",") != "approvers" {
		t.Error("aliases wrong")
	}
	if g := by["bookCollapseSection"]; !g.DefaultOn || strings.Join(g.AppliesTo, ",") != "folder" {
		t.Errorf("bookCollapseSection = %+v", g)
	}
	if g := by["signed"]; !g.ReadOnly || g.Type != "record" || g.Export != "internal" {
		t.Errorf("signed = %+v", g)
	}
	if !by["hide_signatures"].Invert || !by["always_searchable"].YAMLOnly || by["version"].Type != "text" {
		t.Error("hide_signatures invert / always_searchable yaml_only / version text wrong")
	}
	for _, key := range []string{"signatures", "signed", "hide_signatures", "version"} {
		if by[key].Group != "document-control" {
			t.Errorf("%s group = %q", key, by[key].Group)
		}
	}
	for _, key := range []string{"partial", "always_searchable"} {
		if by[key].Group != "manifests" {
			t.Errorf("%s group = %q", key, by[key].Group)
		}
	}
	for _, key := range []string{"title", "description", "weight", "hidden", "bookCollapseSection", "owner"} {
		if by[key].Group != "" {
			t.Errorf("core key %s has group %q", key, by[key].Group)
		}
	}
}

func TestMetaSchema_GroupsInUse(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"none", map[string]string{"a.md": "---\ntitle: A\nowner: x\ncustom: 1\n---\nb\n"}, ""},
		{"document control by an alias", map[string]string{"a.md": "---\ntitle: A\napprovers: [x@example.com]\n---\nb\n"}, "document-control"},
		{"version", map[string]string{"a.md": "---\nversion: 2\n---\nb\n"}, "document-control"},
		{"manifests", map[string]string{"a.md": "---\npartial: true\n---\nb\n"}, "manifests"},
		{"both", map[string]string{"a.md": "---\nsigned: []\n---\nb\n", "b.md": "---\nalways_searchable: true\n---\nb\n"}, "document-control,manifests"},
		{"wrong case does not count", map[string]string{"a.md": "---\nVersion: 2\nPartial: true\n---\nb\n"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeSource(nil)
			for p, c := range tc.files {
				fs.files[p] = fakeFile{content: c, version: "v-" + p}
			}
			s := &server{src: fs}
			if err := s.reload(); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(serveSchema(t, s).GroupsInUse, ","); got != tc.want {
				t.Errorf("groups_in_use = %q, want %q", got, tc.want)
			}
		})
	}
}

// --- sidebar keys through the handlers ---------------------------------------

func treeSlugs(t *testing.T, s *server, req map[string]any) []string {
	t.Helper()
	var out struct {
		Nodes []struct {
			Slug      string `json:"slug"`
			Hidden    bool   `json:"hidden"`
			Collapsed bool   `json:"collapsed"`
			Children  []struct {
				Slug   string `json:"slug"`
				Hidden bool   `json:"hidden"`
			} `json:"children"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(callHandler(t, s.tree, req), &out); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, n := range out.Nodes {
		tag := n.Slug
		if n.Hidden {
			tag += "!hidden"
		}
		if n.Collapsed {
			tag += "!collapsed"
		}
		got = append(got, tag)
		for _, c := range n.Children {
			ct := "  " + c.Slug
			if c.Hidden {
				ct += "!hidden"
			}
			got = append(got, ct)
		}
	}
	return got
}

func sidebarServer(t *testing.T) (*server, *fakeSource) {
	t.Helper()
	files := map[string]string{
		"open.md":         "---\ntitle: Open\n---\nb\n",
		"secret.md":       "---\ntitle: Secret\nhidden: true\n---\nb\n",
		"alias.md":        "---\ntitle: Alias\nbookHidden: true\n---\nb\n",
		"quoted.md":       "---\ntitle: Quoted\nhidden: \"true\"\n---\nb\n",
		"capital.md":      "---\ntitle: Capital\nHidden: true\n---\nb\n",
		"fold/_index.md":  "---\ntitle: Fold\nbookCollapseSection: false\n---\nb\n",
		"fold/in.md":      "---\ntitle: In\n---\nb\n",
		"shut/_index.md":  "---\ntitle: Shut\n---\nb\n",
		"shut/in.md":      "---\ntitle: In2\n---\nb\n",
		"shut/private.md": "---\ntitle: Private\nhidden: true\n---\nb\n",
		"order/_index.md": "---\ntitle: Ordered\norder: 1\n---\nb\n",
		"order/child.md":  "---\ntitle: Child\n---\nb\n",
	}
	fs := newFakeSource(nil)
	for p, c := range files {
		fs.files[p] = fakeFile{content: c, version: "v-" + p}
	}
	s := &server{src: fs}
	s.gitAt = func(string) (backend.Store, error) { return fs, nil }
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	return s, fs
}

func TestTree_HiddenPagesLeaveTheServedTree(t *testing.T) {
	s, _ := sidebarServer(t)
	got := strings.Join(treeSlugs(t, s, map[string]any{}), "|")
	for _, gone := range []string{"secret", "alias", "private"} {
		if strings.Contains(got, gone) {
			t.Errorf("served tree contains hidden %q: %s", gone, got)
		}
	}
	for _, kept := range []string{"quoted", "capital", "open"} { // quoted boolean and Hidden do not hide
		if !strings.Contains(got, kept) {
			t.Errorf("served tree lost %q: %s", kept, got)
		}
	}
}

func TestTree_HiddenPagesStayReadable(t *testing.T) {
	s, _ := sidebarServer(t)
	for _, slug := range []string{"secret", "alias", "shut/private"} {
		p := getPage(t, s, map[string]any{"slug": slug})
		if p.Path != slug+".md" {
			t.Errorf("wiki.page %s = %+v", slug, p)
		}
	}
	var withMeta struct {
		Hidden bool `json:"hidden"`
	}
	if err := json.Unmarshal(callHandler(t, s.page, map[string]any{"slug": "secret"}), &withMeta); err != nil || !withMeta.Hidden {
		t.Errorf("page.hidden = %v (%v)", withMeta.Hidden, err)
	}
}

func TestTree_EditorViewIncludesHiddenMarked(t *testing.T) {
	s, _ := sidebarServer(t)
	for name, req := range map[string]map[string]any{
		"flag":  {"include_hidden": true},
		"draft": {"draft": "wt-1"},
	} {
		got := strings.Join(treeSlugs(t, s, req), "|")
		for _, want := range []string{"secret!hidden", "alias!hidden", "shut/private!hidden"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s view lacks %q: %s", name, want, got)
			}
		}
	}
}

func TestTree_CollapsedFolders(t *testing.T) {
	s, _ := sidebarServer(t)
	got := strings.Join(treeSlugs(t, s, map[string]any{}), "|")
	if !strings.Contains(got, "shut/_index!collapsed") {
		t.Errorf("folder default must be collapsed: %s", got)
	}
	if !strings.Contains(got, "fold/_index") || strings.Contains(got, "fold/_index!collapsed") {
		t.Errorf("bookCollapseSection: false folder must start open: %s", got)
	}
}

func TestTree_OrderAliasSorts(t *testing.T) {
	s, _ := sidebarServer(t)
	got := treeSlugs(t, s, map[string]any{})
	// "order: 1" gives the Ordered folder weight 1, so it sorts first.
	if len(got) == 0 || !strings.HasPrefix(got[0], "order/_index") {
		t.Errorf("order alias ignored: %v", got)
	}
}

func TestPage_OwnerAndDocVersion(t *testing.T) {
	s, _ := fmServer(t, "---\ntitle: A\nowner: ann\nversion: 1.10\n---\nbody\n")
	var out struct {
		Owner      string `json:"owner"`
		DocVersion string `json:"doc_version"`
		Version    string `json:"version"`
	}
	if err := json.Unmarshal(callHandler(t, s.page, map[string]any{"slug": "a"}), &out); err != nil {
		t.Fatal(err)
	}
	if out.Owner != "ann" || out.DocVersion != "1.10" || out.Version == "" || out.Version == "1.10" {
		t.Errorf("page = %+v (version must stay the blob id)", out)
	}
}

// Reading the sidebar keys never changes how files are written: a body-only
// save keeps odd front matter byte for byte.
func TestSave_OddFrontMatterUntouchedByNewReads(t *testing.T) {
	block := "---\r\ntitle: \"a \\\"b\\\"\"\r\nHidden: true\r\nhidden: \"true\"\r\nbookCollapseSection: no\r\norder: 3\r\nx: [1,\r\n  2]\r\n---\r\n\r\n"
	s, fs := fmServer(t, block+"old\r\n")
	callHandler(t, s.save, map[string]any{"slug": "a", "body": "new\r\n"})
	if len(fs.writes) != 1 {
		t.Fatalf("writes = %+v", fs.writes)
	}
	got := fs.files["a.md"].content
	if got != block+"new\r\n" {
		t.Errorf("saved = %q, want the block kept byte for byte", got)
	}
}
