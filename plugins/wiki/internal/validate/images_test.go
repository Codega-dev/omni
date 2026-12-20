package validate

import (
	"sort"
	"strings"
	"testing"
)

// imgs lists "code:target" of the broken_image findings of a page.
func imgs(fs []Finding) []string {
	var out []string
	for _, f := range fs {
		if f.Code == CodeBrokenImage {
			out = append(out, f.Anchor.Target)
		}
	}
	return out
}

func fixes(f Finding) []string {
	var out []string
	for _, x := range f.Fixes {
		out = append(out, x.Replace)
	}
	return out
}

func firstImage(t *testing.T, fs []Finding) Finding {
	t.Helper()
	for _, f := range fs {
		if f.Code == CodeBrokenImage {
			return f
		}
	}
	t.Fatalf("no broken_image in %v", codes(fs))
	return Finding{}
}

func TestImageResolution(t *testing.T) {
	s := snap(t, map[string]string{
		"guides/_index.md":         page("Guides", "![a](images/a.png) ![b](../shared/b.png)"),
		"guides/images/a.png":      "png",
		"guides/start.md":          page("Start", ""),
		"guides/sub/index.md":      page("Sub", "![c](pic.png)"),
		"guides/sub/pic.png":       "png",
		"shared/b.png":             "png",
		"static/images/logo.png":   "png",
		"static/images/co/x.png":   "png",
		"guides/images/sp ace.png": "png",
		"guides/start/odd.md":      page("Odd", ""),
		"root.md": page("Root", strings.Join([]string{
			"![rooted](/shared/b.png)",
			"![shared](/images/logo.png)",
			"![static](/static/images/logo.png)",
			"![nested](/images/co/x.png)",
			"![enc](guides/images/sp%20ace.png)",
			"![query](shared/b.png?raw=1)",
			"![frag](shared/b.png#x)",
			`![titled](shared/b.png "A title")`,
			"![ref][r]\n\n[r]: shared/b.png",
			"`![code](nope.png)`",
			"```\n![block](nope.png)\n```",
		}, "\n\n")),
	})
	v := plain(s)
	for _, p := range []string{"guides/_index.md", "guides/sub/index.md", "root.md"} {
		eq(t, imgs(v.Findings(p)), nil)
	}
}

func TestImageAddressesThatAreNotFiles(t *testing.T) {
	s := snap(t, map[string]string{"a.md": page("A", strings.Join([]string{
		"![icon](icon:menu)",
		"![icon2](icon:custom/a.svg?color=red)",
		"![web](https://example.test/a.png)",
		"![plain](http://example.test/a.png)",
		"![proto](//example.test/a.png)",
		"![data](data:image/png;base64,AAAA)",
		"![mail](mailto:a@example.test)",
		"![anchor](#top)",
		"![empty]()",
		"![gone](missing.png)",
		"![gone2](images/missing.png)",
		"![up](../../out.png)",
	}, "\n\n"))})
	got := imgs(plain(s).Findings("a.md"))
	eq(t, got, []string{"missing.png", "images/missing.png", "../../out.png"})
}

func TestImageWithoutFileExtensionIsStillChecked(t *testing.T) {
	s := snap(t, map[string]string{"a.md": page("A", "![x](pic)"), "pic.png": "png"})
	eq(t, imgs(plain(s).Findings("a.md")), []string{"pic"})
}

func TestImageFindingShape(t *testing.T) {
	s := snap(t, map[string]string{"a.md": page("A", "text\n\n![x](gone.png) ![y](gone.png)\n")})
	fs := plain(s).Findings("a.md")
	if len(fs) != 2 {
		t.Fatalf("%v", fs)
	}
	f := fs[1]
	if f.Severity != SeverityError || f.Anchor.Kind != AnchorImage || f.Anchor.Target != "gone.png" || f.Anchor.Occurrence != 1 {
		t.Errorf("%+v", f)
	}
	if fs[0].Anchor.Occurrence != 0 || fs[0].Line != 6 || fs[0].Column != 1 {
		t.Errorf("first: %+v", fs[0])
	}
}

func TestImageOccurrencesAreCountedApartFromLinks(t *testing.T) {
	s := snap(t, map[string]string{
		"a.md": page("A", "[l](gone.png) ![i](gone.png) [l2](gone.png) ![i2](gone.png)\n"),
	})
	var im, ln []int
	for _, f := range plain(s).Findings("a.md") {
		switch f.Anchor.Kind {
		case AnchorImage:
			im = append(im, f.Anchor.Occurrence)
		case AnchorLink:
			ln = append(ln, f.Anchor.Occurrence)
		}
	}
	if len(im) != 2 || im[0] != 0 || im[1] != 1 || len(ln) != 2 || ln[0] != 0 || ln[1] != 1 {
		t.Fatalf("images %v links %v", im, ln)
	}
}

func TestImageInsideALinkIsBoth(t *testing.T) {
	s := snap(t, map[string]string{"a.md": page("A", "[![x](gone.png)](other.md)\n")})
	fs := plain(s).Findings("a.md")
	got := codes(fs)
	sort.Strings(got) // both start at the same place; their order is not the point
	eq(t, got, []string{"broken_image:gone.png", "broken_link:other.md"})
}

func TestImageCaseFix(t *testing.T) {
	s := snap(t, map[string]string{
		"guides/start.md":         page("S", "![a](images/Photo.PNG) ![b](/Static/Images/Logo.png) ![c](/images/LOGO.png)"),
		"guides/images/photo.PNG": "png",
		"static/images/logo.png":  "png",
	})
	fs := plain(s).Findings("guides/start.md")
	// /Static/... is a path that exists nowhere but by case.
	var got []string
	for _, f := range fs {
		got = append(got, f.Anchor.Target+" -> "+strings.Join(fixes(f), ","))
	}
	eq(t, got, []string{
		"images/Photo.PNG -> images/photo.PNG",
		"/Static/Images/Logo.png -> /static/images/logo.png,/images/logo.png",
		"/images/LOGO.png -> /images/logo.png",
	})
}

func TestImageAmbiguousCaseHasNoCaseFix(t *testing.T) {
	s := snap(t, map[string]string{
		"a.md":      page("A", "![x](Pic.png)"),
		"pic.png":   "png",
		"PIC.png":   "png",
		"deep/x.md": page("X", ""),
	})
	f := firstImage(t, plain(s).Findings("a.md"))
	// No unique case match, so only the same-name files are offered.
	eq(t, fixes(f), []string{"PIC.png", "pic.png"})
}

func TestImageSameNameSuggestions(t *testing.T) {
	files := map[string]string{
		"guides/setup/_index.md":  page("Setup", "![x](shot.png) ![y](/shot.png)"),
		"guides/shot.png":         "png",
		"guides/setup/a/shot.png": "png",
		"other/shot.png":          "png",
		"static/images/shot.png":  "png",
		"misc/more/shot.png":      "png",
		"misc/shot.png.md":        page("Not an image", ""),
	}
	s := snap(t, files)
	fs := plain(s).Findings("guides/setup/_index.md")
	if len(fs) != 2 {
		t.Fatalf("%v", codes(fs))
	}
	// Relative: nearest first (sub-folder, parent, then alphabetical), at
	// most three, written relative to the page.
	eq(t, fixes(fs[0]), []string{"a/shot.png", "../shot.png", "/images/shot.png"})
	// Absolute: written from the root, the shared one as /images/.
	eq(t, fixes(fs[1]), []string{"/guides/setup/a/shot.png", "/guides/shot.png", "/images/shot.png"})
	if fs[0].Fixes[0].Label != "Change to a/shot.png" {
		t.Errorf("label %q", fs[0].Fixes[0].Label)
	}
}

func TestImageSharedImageReachedByARelativePath(t *testing.T) {
	// The page asks for images/co/x.png beside itself; only the shared folder
	// has it. Riki flags this and the fix points at the shared address.
	s := snap(t, map[string]string{
		"guides/a.md":            page("A", "![x](images/co/x.png)"),
		"static/images/co/x.png": "png",
	})
	f := firstImage(t, plain(s).Findings("guides/a.md"))
	eq(t, fixes(f), []string{"/images/co/x.png"})
	// A folder merely named like images does not count.
	s = snap(t, map[string]string{
		"guides/a.md":         page("A", "![x](dm-images/x.png)"),
		"static/images/x.png": "png",
	})
	f = firstImage(t, plain(s).Findings("guides/a.md"))
	eq(t, fixes(f), []string{"/images/x.png"}) // by name, not by the images/ rule
}

func TestImageFixKeepsQueryAndFragment(t *testing.T) {
	s := snap(t, map[string]string{
		"a.md":    page("A", "![x](Pic.png?raw=1#z)"),
		"pic.png": "png",
	})
	f := firstImage(t, plain(s).Findings("a.md"))
	eq(t, fixes(f), []string{"pic.png?raw=1#z"})
}

func TestImageInDraftAddedFolderAndRemovedImage(t *testing.T) {
	s := snap(t, map[string]string{
		"a.md":    page("A", "![x](new/pic.png) ![y](old.png)"),
		"old.png": "png",
	})
	// Not in the tree: broken. The draft adds the folder with the image, and
	// removes old.png.
	eq(t, imgs(plain(s).Findings("a.md")), []string{"new/pic.png"})
	v := NewView(s, map[string]string{"new/pic.png": "png"}, []string{"old.png"})
	eq(t, imgs(v.Findings("a.md")), []string{"old.png"})
}

func TestRemovingAnImageBreaksThePagesThatUseIt(t *testing.T) {
	s := snap(t, map[string]string{
		"a.md":         page("A", "![x](images/p.png)"),
		"b.md":         page("B", "no images"),
		"images/p.png": "png",
	})
	before := plain(s)
	after := NewView(s, nil, []string{"images/p.png"})
	res := Validate(before, after, []string{"images/p.png"})
	if len(res.Files) != 1 || res.Files[0].Path != "a.md" || res.Counts.NewErrors != 1 {
		t.Fatalf("%+v", res)
	}
	if f := res.Files[0].Findings[0]; f.Code != CodeBrokenImage || !f.New {
		t.Errorf("%+v", f)
	}
}

func TestAddingAnImageFixesThePagesThatWantIt(t *testing.T) {
	s := snap(t, map[string]string{"a.md": page("A", "![x](pic.png)")})
	before := plain(s)
	after := NewView(s, map[string]string{"pic.png": "png"}, nil)
	res := Validate(before, after, []string{"pic.png"})
	if len(res.Files) != 1 || res.Files[0].Path != "a.md" || res.Counts.Errors != 0 {
		t.Fatalf("%+v", res)
	}
}

func TestMovingAPageBreaksItsRelativeImages(t *testing.T) {
	s := snap(t, map[string]string{
		"a/p.md":    page("P", "![x](pic.png)"),
		"a/pic.png": "png",
	})
	before := plain(s)
	after := NewView(s, map[string]string{"b/p.md": page("P", "![x](pic.png)")}, []string{"a/p.md"})
	res := Validate(before, after, []string{"a/p.md", "b/p.md"})
	if res.Counts.NewErrors != 1 || res.Files[0].Path != "b/p.md" {
		t.Fatalf("%+v", res)
	}
}

func TestInboundExcludesImagesButInboundAllHasThem(t *testing.T) {
	s := snap(t, map[string]string{
		"a.md":  page("A", "![x](p.png) [l](p.png)"),
		"p.png": "png",
	})
	v := plain(s)
	if n := len(v.Inbound("p.png")); n != 1 {
		t.Errorf("Inbound = %d, want the link only", n)
	}
	all := v.InboundAll("p.png")
	if len(all) != 2 || all[0].Img || !all[1].Img {
		t.Errorf("InboundAll = %+v", all)
	}
	if v.Link(all[1]).Text != "x" {
		t.Errorf("image ref reads %+v", v.Link(all[1]))
	}
}

func TestImageFindingFingerprintComparesByTarget(t *testing.T) {
	s := snap(t, map[string]string{"a.md": page("A", "![x](gone.png)\n")})
	before := plain(s)
	// Same broken image kept, a second one added.
	after := NewView(s, map[string]string{"a.md": page("A", "![x](gone.png)\n\n![y](gone2.png)\n")}, nil)
	res := Validate(before, after, []string{"a.md"})
	if res.Counts.Errors != 2 || res.Counts.NewErrors != 1 {
		t.Fatalf("%+v", res.Counts)
	}
}

// TestResolveImage proves the exported resolver gives the rule's answer: the
// file an address leads to, "" for one the tree lacks, and named false for an
// address that is not a repository file.
func TestResolveImage(t *testing.T) {
	tree := map[string]bool{"docs/a.png": true, "top.png": true, "static/images/logo.png": true, "docs/sp ace.png": true}
	for _, tc := range []struct {
		target, file string
		named        bool
	}{
		{"a.png", "docs/a.png", true}, {"./a.png?x=1#y", "docs/a.png", true}, {"../top.png", "top.png", true},
		{"/top.png", "top.png", true}, {"/images/logo.png", "static/images/logo.png", true},
		{"sp%20ace.png", "docs/sp ace.png", true}, {"A.png", "", true}, {"missing.png", "", true}, {"../../x.png", "", true},
		{"https://e.test/a.png", "", false}, {"//h/a.png", "", false}, {"icon:x", "", false}, {"#a", "", false}, {"", "", false},
	} {
		file, named := ResolveImage(func(p string) bool { return tree[p] }, "docs/page.md", tc.target)
		if file != tc.file || named != tc.named {
			t.Errorf("%q = %q, %v; want %q, %v", tc.target, file, named, tc.file, tc.named)
		}
	}
}
