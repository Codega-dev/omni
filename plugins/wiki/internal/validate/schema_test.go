package validate

import (
	"context"
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"
)

// caseTable is testdata/schema_cases.json, the agreement table shared with the
// editor's meta validator.
type caseTable struct {
	Schema struct {
		Fields []struct {
			Key       string   `json:"key"`
			Aliases   []string `json:"aliases"`
			Label     string   `json:"label"`
			Type      string   `json:"type"`
			Required  bool     `json:"required"`
			AppliesTo []string `json:"applies_to"`
			Choices   []struct {
				Value string `json:"value"`
			} `json:"choices"`
		} `json:"fields"`
	} `json:"schema"`
	Cases []struct {
		Name    string `json:"name"`
		Source  string `json:"source"`
		Context string `json:"context"`
		Expect  []struct {
			Code      string  `json:"code"`
			Severity  string  `json:"severity"`
			Key       string  `json:"key"`
			WholeFile bool    `json:"whole_file"`
			Fix       *string `json:"fix"`
		} `json:"expect"`
	} `json:"cases"`
}

func loadTable(t *testing.T) (caseTable, Schema) {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/schema_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var tab caseTable
	if err := json.Unmarshal(raw, &tab); err != nil {
		t.Fatal(err)
	}
	var sc Schema
	for _, f := range tab.Schema.Fields {
		sf := SchemaField{Key: f.Key, Aliases: f.Aliases, Label: f.Label, Type: f.Type, Required: f.Required, AppliesTo: f.AppliesTo}
		for _, c := range f.Choices {
			sf.Choices = append(sf.Choices, c.Value)
		}
		sc.Fields = append(sc.Fields, sf)
	}
	return tab, sc
}

// withSchema is snap with the front-matter rules on.
func withSchema(t *testing.T, sc Schema, files map[string]string) *Snapshot {
	t.Helper()
	src := newFake()
	src.set("", files)
	s, err := NewEngine(src, WithSchema(sc)).Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// shape is the part of a finding the two evaluators must agree on.
func shape(sev, key string, whole bool) string {
	w := ""
	if whole {
		w = " (whole file)"
	}
	return sev + " " + key + w
}

// TestSchemaAgreementTable runs omni's rules over every row of the shared
// table. The editor's validator runs the same rows; see the file's header.
func TestSchemaAgreementTable(t *testing.T) {
	tab, sc := loadTable(t)
	if len(tab.Cases) < 20 {
		t.Fatalf("only %d cases", len(tab.Cases))
	}
	for _, c := range tab.Cases {
		t.Run(c.Name, func(t *testing.T) {
			p := "guides/page.md"
			if c.Context == ContextFolder {
				p = "guides/_index.md"
			}
			s := withSchema(t, sc, map[string]string{p: c.Source})
			got := plain(s).Findings(p)

			var gotShape, wantShape []string
			for _, f := range got {
				gotShape = append(gotShape, shape(f.Severity, f.Anchor.Key, f.Anchor.Kind == AnchorFile))
			}
			for _, e := range c.Expect {
				wantShape = append(wantShape, shape(e.Severity, e.Key, e.WholeFile))
			}
			sort.Strings(gotShape)
			sort.Strings(wantShape)
			eq(t, gotShape, wantShape)

			// Codes and fixes, matched by (code, key).
			byCode := map[string]Finding{}
			for _, f := range got {
				byCode[f.Code+"/"+f.Anchor.Key] = f
			}
			for _, e := range c.Expect {
				f, ok := byCode[e.Code+"/"+e.Key]
				if !ok {
					t.Errorf("no %s finding for %q in %v", e.Code, e.Key, codes(got))
					continue
				}
				switch {
				case e.Fix == nil && len(f.Fixes) != 0:
					t.Errorf("%s: unexpected fix %v", e.Code, f.Fixes)
				case e.Fix != nil && (len(f.Fixes) != 1 || f.Fixes[0].Replace != *e.Fix):
					t.Errorf("%s: fixes %v, want one replacing with %s", e.Code, f.Fixes, *e.Fix)
				}
				if e.WholeFile && f.Anchor.Kind != AnchorFile {
					t.Errorf("%s: anchor %+v, want a whole-file one", e.Code, f.Anchor)
				}
				if !e.WholeFile && f.Anchor.Kind != AnchorKey {
					t.Errorf("%s: anchor %+v, want a key anchor", e.Code, f.Anchor)
				}
			}
		})
	}
}

func TestSchemaTableUsesEveryRuleCode(t *testing.T) {
	tab, _ := loadTable(t)
	seen := map[string]bool{}
	for _, c := range tab.Cases {
		for _, e := range c.Expect {
			seen[e.Code] = true
		}
	}
	for _, code := range []string{CodeFrontMatterYAML, CodeFrontMatterRequired, CodeFrontMatterType, CodeFrontMatterChoice, CodeFrontMatterCase, CodeFrontMatterBareScalar} {
		if !seen[code] {
			t.Errorf("no case for %s", code)
		}
	}
}

func schemaPage(t *testing.T, src string) []Finding {
	t.Helper()
	_, sc := loadTable(t)
	s := withSchema(t, sc, map[string]string{"p.md": src})
	return plain(s).Findings("p.md")
}

func TestInvalidYAMLIsOneWholeFileFinding(t *testing.T) {
	fs := schemaPage(t, "---\ntitle: [unclosed\nweight: heavy\n---\n[x](gone.md)\n")
	var fm []Finding
	for _, f := range fs {
		if strings.HasPrefix(f.Code, "frontmatter_") {
			fm = append(fm, f)
		}
	}
	if len(fm) != 1 {
		t.Fatalf("%v", codes(fs))
	}
	f := fm[0]
	if f.Code != CodeFrontMatterYAML || f.Severity != SeverityError || f.Anchor.Kind != AnchorFile || f.Anchor.Key != "" {
		t.Errorf("%+v", f)
	}
	if !strings.Contains(f.Message, "valid YAML") || len(f.Message) < 30 {
		t.Errorf("the parser's message is part of it: %q", f.Message)
	}
	// The body is still checked.
	eq(t, codes(fs), []string{"frontmatter_yaml:", "broken_link:gone.md"})
}

func TestSchemaOffWithoutASchema(t *testing.T) {
	s := snap(t, map[string]string{"p.md": "no front matter\n"})
	eq(t, codes(plain(s).Findings("p.md")), nil)
}

func TestSchemaFindingsComeFirstAndBodyInDocumentOrder(t *testing.T) {
	fs := schemaPage(t, "---\nweight: heavy\n---\n![i](gone.png)\n\n[l](gone.md)\n")
	eq(t, codes(fs), []string{"frontmatter_type:", "frontmatter_required:", "broken_image:gone.png", "broken_link:gone.md"})
}

func TestSchemaFindingJSONShape(t *testing.T) {
	fs := schemaPage(t, "---\ntitle: Guide\nOrder: 3\nversion: 1.10\n---\n")
	b, _ := json.Marshal(fs)
	want := []string{
		`"anchor":{"kind":"key","key":"weight"},"fixes":[{"label":"Rename to \"order\"","replace":"order"}]`,
		`"anchor":{"kind":"key","key":"version"},"fixes":[{"label":"Quote as \"1.10\"","replace":"\"1.10\""}]`,
		`"line":3`, `"line":4`,
	}
	for _, w := range want {
		if !strings.Contains(string(b), w) {
			t.Errorf("%s\nmissing %s", b, w)
		}
	}
	b, _ = json.Marshal(schemaPage(t, "---\n---\n")[0])
	if !strings.Contains(string(b), `"anchor":{"kind":"key","key":"title"}`) || strings.Contains(string(b), "line") {
		t.Errorf("%s", b)
	}
	b, _ = json.Marshal(schemaPage(t, "---\ntitle: [x\n---\n")[0])
	if !strings.Contains(string(b), `"anchor":{"kind":"file"}`) {
		t.Errorf("%s", b)
	}
}

func TestFrontMatterAfterABOMAndWithCRLF(t *testing.T) {
	fs := schemaPage(t, "\xef\xbb\xbf---\r\ntitle: Guide\r\nversion: 1.10\r\n---\r\nbody\r\n")
	eq(t, codes(fs), []string{"frontmatter_bare_scalar:"})
	if fs[0].Line != 3 || fs[0].Fixes[0].Replace != `"1.10"` {
		t.Errorf("%+v", fs[0])
	}
}

func TestFolderKeyOnlyOnFolderPages(t *testing.T) {
	_, sc := loadTable(t)
	src := "---\ntitle: Guide\nbookCollapseSection: maybe\n---\n"
	s := withSchema(t, sc, map[string]string{"a/page.md": src, "a/_index.md": src, "b/index.md": src})
	v := plain(s)
	eq(t, codes(v.Findings("a/page.md")), nil)
	eq(t, codes(v.Findings("a/_index.md")), []string{"frontmatter_type:"})
	eq(t, codes(v.Findings("b/index.md")), []string{"frontmatter_type:"})
}

// TestSchemaFindingsCountInNewVersusOld: schema errors count in the same
// comparison as links and images.
func TestSchemaFindingsCountInNewVersusOld(t *testing.T) {
	_, sc := loadTable(t)
	s := withSchema(t, sc, map[string]string{
		"old.md":  "---\nweight: heavy\n---\n",           // already has two errors
		"good.md": "---\ntitle: Good\n---\n",             //
		"warn.md": "---\ntitle: W\nversion: 1.10\n---\n", // a warning
	})
	before := plain(s)

	// Editing old.md and leaving its errors alone adds nothing new.
	after := NewView(s, map[string]string{"old.md": "---\nweight: heavy\n---\nmore text\n"}, nil)
	res := Validate(before, after, []string{"old.md"})
	if res.Counts.Errors != 2 || res.Counts.NewErrors != 0 {
		t.Fatalf("%+v", res.Counts)
	}

	// Breaking good.md adds a missing title and a wrong type.
	after = NewView(s, map[string]string{"good.md": "---\nhidden: soon\n---\n"}, nil)
	res = Validate(before, after, []string{"good.md"})
	if res.Counts.Errors != 2 || res.Counts.NewErrors != 2 {
		t.Fatalf("%+v", res.Counts)
	}
	for _, f := range res.Files[0].Findings {
		if !f.New {
			t.Errorf("%s should be new", f.Code)
		}
	}

	// Invalid YAML replacing valid text is one new whole-file error; staying
	// invalid is not new again.
	bad := "---\ntitle: [x\n---\n"
	after = NewView(s, map[string]string{"good.md": bad}, nil)
	res = Validate(before, after, []string{"good.md"})
	if res.Counts.Errors != 1 || res.Counts.NewErrors != 1 {
		t.Fatalf("%+v", res.Counts)
	}
	s2 := withSchema(t, sc, map[string]string{"good.md": bad})
	res = Validate(plain(s2), NewView(s2, map[string]string{"good.md": bad + "text\n"}, nil), []string{"good.md"})
	if res.Counts.Errors != 1 || res.Counts.NewErrors != 0 {
		t.Fatalf("%+v", res.Counts)
	}

	// Warnings are reported and counted, never new.
	after = NewView(s, map[string]string{"warn.md": "---\nTitle: W\nversion: 1.10\n---\n"}, nil)
	res = Validate(before, after, []string{"warn.md"})
	if res.Counts.Errors != 0 || res.Counts.Warnings != 2 || res.Counts.NewErrors != 0 {
		t.Fatalf("%+v", res.Counts)
	}

	// A new page with no front matter has a new missing-title error.
	after = NewView(s, map[string]string{"fresh.md": "text only\n"}, nil)
	res = Validate(before, after, []string{"fresh.md"})
	if res.Counts.NewErrors != 1 || res.Files[0].Findings[0].Code != CodeFrontMatterRequired {
		t.Fatalf("%+v", res)
	}
}

func TestSchemaScopeDraft(t *testing.T) {
	_, sc := loadTable(t)
	src := newFake()
	src.set("", map[string]string{"a.md": "---\ntitle: A\n---\n", "b.md": "---\nweight: x\n---\n"})
	src.set("d1", map[string]string{"a.md": "---\ntitle: A\n---\n![i](gone.png)\n", "b.md": "---\nweight: x\n---\n", "c.md": "---\n---\n"})
	e := NewEngine(src, WithSchema(sc))
	ctx := context.Background()
	trunk, _ := e.Snapshot(ctx, "")
	draft, _ := e.Snapshot(ctx, "d1")
	res := Validate(plain(trunk), plain(draft), diff(trunk, draft))
	// b.md is unchanged, so its old errors are not the draft's business.
	var paths []string
	for _, f := range res.Files {
		paths = append(paths, f.Path)
	}
	eq(t, paths, []string{"a.md", "c.md"})
	if res.Counts.NewErrors != 2 {
		t.Fatalf("%+v", res.Counts)
	}
}
