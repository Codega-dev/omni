package sign

import (
	"errors"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/validate"
)

func tree(files map[string]string) BlobLookup {
	return func(p string) (string, bool) { b, ok := files[p]; return b, ok }
}

func mustFP(t *testing.T, pagePath, page string, files map[string]string) string {
	t.Helper()
	fp, err := Fingerprint(pagePath, []byte(page), tree(files))
	if err != nil {
		t.Fatalf("Fingerprint: %v", err)
	}
	return fp
}

func TestFingerprintShape(t *testing.T) {
	fp := mustFP(t, "a.md", "text", nil)
	if !strings.HasPrefix(fp, "v1:") || len(fp) != 3+64 {
		t.Fatalf("unexpected fingerprint %q", fp)
	}
	if fp != mustFP(t, "a.md", "text", nil) {
		t.Fatal("not deterministic")
	}
}

func TestFingerprintCoversPageBytes(t *testing.T) {
	base := "---\ntitle: T\n---\nbody\n"
	fp := mustFP(t, "a.md", base, nil)
	for name, page := range map[string]string{
		"body":         "---\ntitle: T\n---\nbody!\n",
		"front matter": "---\ntitle: U\n---\nbody\n",
		"line ending":  "---\r\ntitle: T\r\n---\r\nbody\r\n",
		"final eol":    "---\ntitle: T\n---\nbody",
		"comment":      "---\ntitle: T # c\n---\nbody\n",
		"key order":    "---\ntitle: T\nweight: 1\n---\nbody\n",
		"bom":          "\xef\xbb\xbf---\ntitle: T\n---\nbody\n",
	} {
		if mustFP(t, "a.md", page, nil) == fp {
			t.Errorf("a change of %s kept the fingerprint", name)
		}
	}
}

func TestFingerprintIgnoresSigned(t *testing.T) {
	plain := "---\ntitle: T\n---\nbody\n"
	signed := "---\ntitle: T\nsigned:\n  - email: a@x.test\n    name: A\n---\nbody\n"
	if mustFP(t, "a.md", plain, nil) != mustFP(t, "a.md", signed, nil) {
		t.Fatal("signed: changed the fingerprint")
	}
	// signed: in the body is body text.
	if mustFP(t, "a.md", plain, nil) == mustFP(t, "a.md", plain+"signed:\n", nil) {
		t.Fatal("body text was ignored")
	}
}

func TestFingerprintImages(t *testing.T) {
	files := map[string]string{
		"docs/a.png":             "blob-a",
		"docs/img/b.png":         "blob-b",
		"top.png":                "blob-top",
		"static/images/logo.png": "blob-logo",
		"docs/sp ace.png":        "blob-sp",
		"docs/c.png":             "blob-c",
	}
	const p = "docs/page.md"
	body := func(md string) string { return "---\ntitle: T\n---\n" + md }
	none := mustFP(t, p, body("no images"), files)

	cases := map[string]string{
		"relative":         "![x](a.png)",
		"nested":           "![x](img/b.png)",
		"dot slash":        "![x](./a.png)",
		"parent":           "![x](../top.png)",
		"absolute":         "![x](/top.png)",
		"shared":           "![x](/images/logo.png)",
		"static":           "![x](/static/images/logo.png)",
		"escaped":          "![x](sp%20ace.png)",
		"with query":       "![x](a.png?raw=1)",
		"with fragment":    "![x](a.png#top)",
		"with title":       `![x](a.png "T")`,
		"reference":        "![x][r]\n\n[r]: a.png",
		"table cell":       "| a |\n|---|\n| ![x](a.png) |\n",
		"inside link text": "[![x](a.png)](https://example.test)",
	}
	seen := map[string]string{}
	for name, md := range cases {
		fp := mustFP(t, p, body(md), files)
		if fp == none {
			t.Errorf("%s: image not covered", name)
		}
		// The same image changing its blob changes the fingerprint.
		changed := map[string]string{}
		for k, v := range files {
			changed[k] = v + "!"
		}
		if mustFP(t, p, body(md), changed) == fp {
			t.Errorf("%s: a changed blob kept the fingerprint", name)
		}
		seen[name] = fp
	}
	// Page text still counts: the spellings differ in the bytes.
	if seen["relative"] == seen["dot slash"] {
		t.Error("different page text, same fingerprint")
	}
	// A different image is a different fingerprint.
	if mustFP(t, p, body("![x](a.png)"), files) == mustFP(t, p, body("![x](c.png)"), files) {
		t.Error("two images, one fingerprint")
	}
	// An unrelated file changing changes nothing.
	files2 := map[string]string{}
	for k, v := range files {
		files2[k] = v
	}
	files2["docs/c.png"] = "other"
	if mustFP(t, p, body("![x](a.png)"), files) != mustFP(t, p, body("![x](a.png)"), files2) {
		t.Error("an image the page does not show changed the fingerprint")
	}
}

func TestFingerprintExternalAddressesCoveredByText(t *testing.T) {
	for _, addr := range []string{
		"https://img.example.test/a.png", "//img.example.test/a.png", "data:image/png;base64,AAAA",
		"icon:star", "#frag", "",
	} {
		page := "![x](" + addr + ")"
		if _, err := Fingerprint("p.md", []byte(page), tree(nil)); err != nil {
			t.Errorf("%q: %v", addr, err)
		}
	}
	a := mustFP(t, "p.md", "![x](https://a.example.test/i.png)", nil)
	b := mustFP(t, "p.md", "![x](https://b.example.test/i.png)", nil)
	if a == b {
		t.Error("an external address is covered by the page text")
	}
}

func TestFingerprintMissingImage(t *testing.T) {
	for _, md := range []string{
		"![x](nope.png)", "![x](../../escape.png)", "| a |\n|---|\n| ![x](gone.png) |\n", "![x](/nope.png)",
	} {
		_, err := Fingerprint("docs/p.md", []byte(md), tree(map[string]string{"docs/here.png": "b"}))
		var miss *MissingImageError
		if !errors.As(err, &miss) {
			t.Errorf("%q: want MissingImageError, got %v", md, err)
			continue
		}
		if miss.Page != "docs/p.md" || miss.Error() == "" {
			t.Errorf("%q: %+v", md, miss)
		}
	}
	// A nil lookup holds nothing; an empty blob id is no blob.
	if _, err := Fingerprint("p.md", []byte("![x](a.png)"), nil); err == nil {
		t.Error("nil lookup must fail for a page with an image")
	}
	if _, err := Fingerprint("p.md", []byte("![x](a.png)"), tree(map[string]string{"a.png": ""})); err == nil {
		t.Error("an empty blob id must count as missing")
	}
	if _, err := Fingerprint("p.md", []byte("no images"), nil); err != nil {
		t.Error(err)
	}
}

func TestFingerprintImagesInCodeAreNotShown(t *testing.T) {
	page := "```\n![x](nope.png)\n```\n\n`![y](nope.png)`\n"
	if _, err := Fingerprint("p.md", []byte(page), nil); err != nil {
		t.Fatalf("code is not an image: %v", err)
	}
}

// TestFingerprintEncodingUnambiguous moves bytes across the field boundaries
// and requires different digests.
func TestFingerprintEncodingUnambiguous(t *testing.T) {
	a := mustFP(t, "p.md", "![x](a.png)\n", map[string]string{"a.png": "bc"})
	b := mustFP(t, "p.md", "![x](a.png)\n", map[string]string{"a.png": "b"})
	if a == b {
		t.Fatal("blob id is not covered")
	}
	f1 := mustFP(t, "p.md", "![x](ab.png) ![x](c.png)", map[string]string{"ab.png": "x", "c.png": "y"})
	f2 := mustFP(t, "p.md", "![x](ab.png) ![x](c.png)", map[string]string{"ab.png": "xc.png", "c.png": "y"})
	if f1 == f2 {
		t.Fatal("blob ids ran into paths")
	}
}

// TestImageResolutionMatchesValidate checks that this package resolves an image
// address to the same file validate's broken-image rule does.
func TestImageResolutionMatchesValidate(t *testing.T) {
	files := map[string]string{
		"docs/_index.md":         "---\ntitle: T\n---\n",
		"docs/page.md":           "---\ntitle: T\n---\n",
		"docs/a.png":             "1",
		"docs/img/b.png":         "2",
		"top.png":                "3",
		"static/images/logo.png": "4",
		"images/direct.png":      "5",
		"docs/sp ace.png":        "6",
		"docs/dir.d/x.png":       "7",
	}
	targets := []string{
		"a.png", "./a.png", "img/b.png", "../top.png", "/top.png", "/images/logo.png",
		"/static/images/logo.png", "images/logo.png", "/images/direct.png", "sp%20ace.png", "sp ace.png",
		"a.png?x=1", "a.png#y", "missing.png", "../../x.png", "/../x.png", "A.png", "dir.d/x.png",
		"%zz.png", "img/", "https://e.test/a.png", "icon:x", "#a", "//h/a.png",
	}
	var md strings.Builder
	for _, tg := range targets {
		md.WriteString("![x](<" + tg + ">)\n\n")
	}
	pg := "---\ntitle: T\n---\n" + md.String()
	files["docs/page.md"] = pg

	e := validate.NewEngine(memSource(files))
	snap, err := e.Snapshot(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	broken := map[string]bool{}
	for _, f := range validate.NewView(snap, nil, nil).Findings("docs/page.md") {
		if f.Code == validate.CodeBrokenImage {
			broken[f.Anchor.Target] = true
		}
	}
	blobs := tree(files)
	for _, tg := range targets {
		_, _, named, found := resolveImage("docs/page.md", tg, blobs)
		if got := named && !found; got != broken[tg] {
			t.Errorf("%q: sign says broken=%v, validate says %v", tg, got, broken[tg])
		}
	}
}

// TestFingerprintEmptyLinkInEmphasis: an input that once crashed the link
// finder is fingerprinted like any other page.
func TestFingerprintEmptyLinkInEmphasis(t *testing.T) {
	if _, err := Fingerprint("p.md", []byte("*[]()*"), nil); err != nil {
		t.Fatal(err)
	}
}
