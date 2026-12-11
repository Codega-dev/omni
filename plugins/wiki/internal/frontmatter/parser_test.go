package frontmatter

import (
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
