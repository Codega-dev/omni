package frontmatter

import (
	"strings"
	"testing"
)

func TestExtract_NoFrontMatter(t *testing.T) {
	src := []byte("# Hello\nworld")
	meta, body, err := Extract(src)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Title != "" || meta.Weight != 0 {
		t.Errorf("want zero meta, got %+v", meta)
	}
	if string(body) != string(src) {
		t.Errorf("want body == src, got %q", body)
	}
}

func TestExtract_BasicFields(t *testing.T) {
	src := []byte("---\ntitle: My Page\nweight: 10\ndescription: A page\n---\n\n# Body")
	meta, body, err := Extract(src)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Title != "My Page" {
		t.Errorf("title: got %q", meta.Title)
	}
	if meta.Weight != 10 {
		t.Errorf("weight: got %v", meta.Weight)
	}
	if meta.Description != "A page" {
		t.Errorf("description: got %q", meta.Description)
	}
	if string(body) != "# Body" {
		t.Errorf("body: got %q", body)
	}
}

func TestExtract_OrderAlias(t *testing.T) {
	src := []byte("---\norder: 5.5\n---\ncontent")
	meta, _, err := Extract(src)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Weight != 5.5 {
		t.Errorf("order alias: want 5.5, got %v", meta.Weight)
	}
}

func TestExtract_FloatWeight(t *testing.T) {
	src := []byte("---\nweight: 1.5\n---\ncontent")
	meta, _, err := Extract(src)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Weight != 1.5 {
		t.Errorf("float weight: want 1.5, got %v", meta.Weight)
	}
}

func TestExtract_QuotedStrings(t *testing.T) {
	src := []byte("---\ntitle: \"Quoted Title\"\ndescription: 'single quoted'\n---\nbody")
	meta, _, err := Extract(src)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Title != "Quoted Title" {
		t.Errorf("double-quoted: got %q", meta.Title)
	}
	if meta.Description != "single quoted" {
		t.Errorf("single-quoted: got %q", meta.Description)
	}
}

func TestExtract_BOM(t *testing.T) {
	src := []byte("\xef\xbb\xbf---\ntitle: BOM Page\n---\nbody")
	meta, _, err := Extract(src)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Title != "BOM Page" {
		t.Errorf("BOM: got %q", meta.Title)
	}
}

func TestExtract_MissingClosingDelim(t *testing.T) {
	src := []byte("---\ntitle: Open\ncontent")
	meta, body, err := Extract(src)
	if err != nil {
		t.Fatal(err)
	}
	// No closing --- → treated as no front matter
	if meta.Title != "" {
		t.Errorf("no close: want empty meta, got %+v", meta)
	}
	if string(body) != string(src) {
		t.Errorf("no close: want body == src")
	}
}

func TestExtract_WindowsLineEndings(t *testing.T) {
	src := []byte("---\r\ntitle: Win\r\nweight: 2\r\n---\r\nbody")
	meta, _, err := Extract(src)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Title != "Win" {
		t.Errorf("CRLF title: got %q", meta.Title)
	}
	if meta.Weight != 2 {
		t.Errorf("CRLF weight: got %v", meta.Weight)
	}
}

func TestExtract_UnknownKeysIgnored(t *testing.T) {
	src := []byte("---\nlayout: post\ntags: [a, b]\ntitle: Known\n---\nbody")
	meta, _, err := Extract(src)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Title != "Known" {
		t.Errorf("unknown keys: got %+v", meta)
	}
}

func extractMeta(t *testing.T, block string) Meta {
	t.Helper()
	meta, _, err := Extract([]byte("---\n" + block + "---\nbody"))
	if err != nil {
		t.Fatal(err)
	}
	return meta
}

func TestExtract_EscapedQuotesUnescape(t *testing.T) {
	if got := extractMeta(t, "title: \"a \\\"b\\\"\"\n").Title; got != `a "b"` {
		t.Errorf("title = %q", got)
	}
	if got := extractMeta(t, "title: 'it''s'\n").Title; got != "it's" {
		t.Errorf("title = %q", got)
	}
}

func TestExtract_InvalidYAMLFallsBackToLines(t *testing.T) {
	// A tab-indented, unterminated flow mapping is invalid YAML.
	m := extractMeta(t, "title: Kept\nweight: 3\nhidden: true\nbroken: [a, b\n\t: :\n")
	if m.Title != "Kept" || m.Weight != 3 || !m.Hidden {
		t.Errorf("fallback = %+v", m)
	}
	if len(m.Keys) != 0 {
		t.Errorf("fallback Keys = %v, want none", m.Keys)
	}
}

func TestExtract_Aliases(t *testing.T) {
	if got := extractMeta(t, "order: 4\n").Weight; got != 4 {
		t.Errorf("order alias weight = %v", got)
	}
	if got := extractMeta(t, "order: 4\nweight: 2\n").Weight; got != 2 {
		t.Errorf("weight must beat order, got %v", got)
	}
	if !extractMeta(t, "bookHidden: true\n").Hidden || !extractMeta(t, "hidden: true\n").Hidden {
		t.Error("hidden and bookHidden must both hide")
	}
}

func TestExtract_OddBooleans(t *testing.T) {
	for _, tc := range []struct {
		block  string
		hidden bool
	}{
		{"hidden: true\n", true},
		{"hidden: \"true\"\n", false}, // quoted: a string
		{"hidden: 'true'\n", false},
		{"hidden: false\n", false},
		{"Hidden: true\n", false}, // keys are case-sensitive
		{"bookhidden: true\n", false},
		{"hidden: yes\n", false}, // YAML 1.2: not a boolean
		{"hidden:\n", false},
	} {
		if got := extractMeta(t, tc.block).Hidden; got != tc.hidden {
			t.Errorf("%q: Hidden = %v, want %v", tc.block, got, tc.hidden)
		}
	}
}

func TestExtract_CollapsedDefaultsToCollapsed(t *testing.T) {
	for block, expanded := range map[string]bool{
		"":                                 false,
		"bookCollapseSection: true\n":      false,
		"bookCollapseSection: false\n":     true,
		"bookCollapseSection: \"false\"\n": false,
		"BookCollapseSection: false\n":     false,
	} {
		if got := extractMeta(t, block).Expanded; got != expanded {
			t.Errorf("%q: Expanded = %v, want %v", block, got, expanded)
		}
	}
}

func TestExtract_OwnerVersionKeys(t *testing.T) {
	m := extractMeta(t, "owner: [ann, bo]\nversion: 1.10\nx_custom: 1\n")
	if m.Owner != "ann, bo" || m.Version != "1.10" {
		t.Errorf("owner/version = %q / %q", m.Owner, m.Version)
	}
	if strings.Join(m.Keys, ",") != "owner,version,x_custom" {
		t.Errorf("Keys = %v", m.Keys)
	}
}

func TestExtract_EmptyBlockAndNonMappingRoot(t *testing.T) {
	if m := extractMeta(t, ""); m.Title != "" || m.Expanded {
		t.Errorf("empty block = %+v", m)
	}
	// A list root is not front matter we can read; the line reader sees nothing.
	if m := extractMeta(t, "- a\n- b\n"); m.Title != "" {
		t.Errorf("list root = %+v", m)
	}
}
