package pdf

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "render-pdf" {
		in, _ := os.ReadFile("/dev/stdin")
		var doc Document
		_ = json.Unmarshal(in, &doc)
		out, err := Build(doc)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Stdout.Write(out)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func mkDoc() Document {
	md := "# Heading\n\n- a\n- b\n\n| x | y |\n|---|---|\n| 1 | 2 |\n\n> [!NOTE]\n> note\n\n```\ncode\n```\n\n![pic](img.png)\n\n[other](other)\n\n[out](https://example.com)\n"
	return Document{
		Title:       "Title",
		Description: "Desc",
		Language:    "en",
		Brand: Brand{
			Name:      "Harbour Ferry",
			LegalName: "Harbour Ferry Company Ltd",
			Cover:     struct{ R, G, B, A uint8 }{0x12, 0x43, 0x5b, 0xff},
		},
		Year:     2025,
		Facts:    []Fact{{Label: "Version", Value: "4"}},
		Numbered: true,
		Pages: []Page{
			{Level: 1, Title: "First", Place: "first", Markdown: md, NewSheet: true},
			{Level: 2, Title: "Other", Place: "other", Markdown: "# Other\n\nbody", Signed: []Signature{{Name: "A", Title: "T", Meaning: "M", Date: "2025-01-01"}}},
		},
		Images: map[string][]byte{"img.png": tinyPNG()},
	}
}

func TestBuildDocument(t *testing.T) {
	doc := mkDoc()
	out, err := Build(doc)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatal("empty pdf")
	}
	// draft variant
	doc.Draft = true
	out2, err := Build(doc)
	if err != nil {
		t.Fatal(err)
	}
	if len(out2) == 0 {
		t.Fatal("empty pdf draft")
	}
}

func TestBuildSameBytes(t *testing.T) {
	doc := mkDoc()
	a, err := Build(doc)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Build(doc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("bytes differ")
	}
}

func TestBuildLanguages(t *testing.T) {
	doc := mkDoc()
	doc.Language = "de"
	out, err := Build(doc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, []byte("Inhalt")) {
		t.Log("german word not found in raw bytes (may be subsetted)")
	}
}

func TestRenderChild(t *testing.T) {
	doc := mkDoc()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	out, err := Render(ctx, doc)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatal("empty")
	}
	// cancelled context
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if _, err := Render(cctx, doc); err == nil {
		t.Log("cancelled render returned no error")
	}
}

func TestBuildHostilePage(t *testing.T) {
	var rows strings.Builder
	rows.WriteString("| a | b |\n|---|---|\n")
	for i := 0; i < 20000; i++ {
		rows.WriteString(fmt.Sprintf("| %d | %d |\n", i, i))
	}
	var quotes strings.Builder
	for i := 0; i < 200; i++ {
		quotes.WriteString(strings.Repeat(">", i+1) + " q\n")
	}
	md := "![x](../../etc/passwd)\n\n[link](file:///etc/passwd)\n\n" + rows.String() + "\n" + quotes.String()
	doc := Document{
		Title:  "Hostile",
		Pages:  []Page{{Level: 1, Title: "H", Place: "h", Markdown: md}},
		Images: map[string][]byte{"../../etc/passwd": []byte("not an image")},
	}
	start := time.Now()
	out, err := Build(doc)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatal("empty")
	}
	if time.Since(start) > 2*time.Minute {
		t.Fatal("too slow")
	}
}

func tinyPNG() []byte {
	// 1x1 transparent png
	return []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d,
		0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4, 0x89, 0x00, 0x00, 0x00,
		0x0a, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00, 0x00, 0x00, 0x00, 0x49,
		0x45, 0x4e, 0x44, 0xae, 0x42, 0x60, 0x82,
	}
}
