package main

import (
	"encoding/json"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"

	"example.com/omni-plugin-wiki/internal/frontmatter"
)

type pageOut struct {
	Title       string `json:"title"`
	Body        string `json:"body"`
	Path        string `json:"path"`
	Source      string `json:"source"`
	FrontMatter string `json:"front_matter"`
}

// exactSource is a fakeSource holding a.md with exactly content (the stock
// constructor generates its own).
func exactSource(content string) *fakeSource {
	fs := newFakeSource(map[string]string{"a.md": "v1"})
	fs.files["a.md"] = fakeFile{content: content, version: "v1"}
	return fs
}

func fmServer(t *testing.T, content string) (*server, *fakeSource) {
	t.Helper()
	fs := exactSource(content)
	s := &server{src: fs}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	return s, fs
}

func getPage(t *testing.T, s *server, req map[string]any) pageOut {
	t.Helper()
	var p pageOut
	if err := json.Unmarshal(callHandler(t, s.page, req), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

const fmBlock = "---\ntitle: A\nowner: bob\nsigners:\n  - x\n---\n"

// TestPage_ReturnsSourceAndFrontMatter covers both read paths.
func TestPage_ReturnsSourceAndFrontMatter(t *testing.T) {
	file := "\xef\xbb\xbf" + "---\r\ntitle: A\r\n---\r\n\r\nhello\r\n"
	s, _ := fmServer(t, file)
	p := getPage(t, s, map[string]any{"slug": "a"})
	if p.Source != file {
		t.Errorf("source = %q, want %q", p.Source, file)
	}
	if p.FrontMatter != "---\r\ntitle: A\r\n---\r\n" {
		t.Errorf("front_matter = %q", p.FrontMatter)
	}
	if p.Title != "A" || p.Body != "hello\r\n" || p.Path != "a.md" {
		t.Errorf("legacy fields changed: %+v", p)
	}
	wt := exactSource(fmBlock + "draft body\n")
	s.gitAt = func(string) (backend.Store, error) { return wt, nil }
	d := getPage(t, s, map[string]any{"slug": "a", "draft": "wt-1"})
	if d.Source != fmBlock+"draft body\n" || d.FrontMatter != fmBlock || d.Body != "draft body\n" {
		t.Errorf("draft page = %+v", d)
	}
	plain, _ := fmServer(t, "# no fm\n")
	if p := getPage(t, plain, map[string]any{"slug": "a"}); p.FrontMatter != "" || p.Source != "# no fm\n" {
		t.Errorf("no-fm page = %+v", p)
	}
}

// TestSave_RoundTripByteIdentical: page then save body unchanged is a no-op
// on the stored bytes, across line endings, BOM, gaps and a missing final
// newline.
func TestSave_RoundTripByteIdentical(t *testing.T) {
	cases := map[string]string{
		"lf":           fmBlock + "# hi\n\ntext\n",
		"crlf":         "---\r\ntitle: A\r\n---\r\n\r\n# hi\r\ntext\r\n",
		"bom":          "\xef\xbb\xbf" + fmBlock + "# hi\n",
		"gap":          fmBlock + "\n\n# hi\n",
		"no-fm":        "# hi\n",
		"bom-no-fm":    "# hi\n", // BOM is dropped by Extract on read; covered by source path
		"no-final-eol": fmBlock + "# hi",
	}
	for name, file := range cases {
		t.Run(name, func(t *testing.T) {
			s, fs := fmServer(t, file)
			p := getPage(t, s, map[string]any{"slug": "a"})
			callHandler(t, s.save, map[string]any{"slug": "a", "body": p.Body})
			if got := fs.files["a.md"].content; got != file {
				t.Errorf("file = %q, want %q", got, file)
			}
		})
	}
}

// TestSave_EditedBodyKeepsFrontMatter: the block survives byte for byte.
func TestSave_EditedBodyKeepsFrontMatter(t *testing.T) {
	file := "\xef\xbb\xbf---\r\ntitle: A\r\nowner: bob # keep\r\n---\r\n\r\nold\r\n"
	s, fs := fmServer(t, file)
	callHandler(t, s.save, map[string]any{"slug": "a", "body": "new body\r\n"})
	want := "\xef\xbb\xbf---\r\ntitle: A\r\nowner: bob # keep\r\n---\r\n\r\nnew body\r\n"
	if got := fs.files["a.md"].content; got != want {
		t.Errorf("file = %q, want %q", got, want)
	}
}

// TestSave_FrontMatterWithoutTrailingNewline: a file that is only a block
// with no newline after the closing --- gets one (in its own style) before
// the body, leaving the block bytes untouched.
func TestSave_FrontMatterWithoutTrailingNewline(t *testing.T) {
	for name, tc := range map[string]struct{ file, want string }{
		"lf":   {"---\ntitle: A\n---", "---\ntitle: A\n---\nbody\n"},
		"crlf": {"---\r\ntitle: A\r\n---", "---\r\ntitle: A\r\n---\r\nbody\n"},
	} {
		t.Run(name, func(t *testing.T) {
			s, fs := fmServer(t, tc.file)
			p := getPage(t, s, map[string]any{"slug": "a"})
			if p.FrontMatter != tc.file || p.Body != "" {
				t.Errorf("page = %+v", p)
			}
			callHandler(t, s.save, map[string]any{"slug": "a", "body": "body\n"})
			if got := fs.files["a.md"].content; got != tc.want {
				t.Errorf("file = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestSave_BodyStartingWithThematicBreak: with no front matter in the file
// the body is written as is (reading it back may see front matter — a known
// ambiguity).
func TestSave_BodyStartingWithThematicBreak(t *testing.T) {
	s, fs := fmServer(t, "# old\n")
	callHandler(t, s.save, map[string]any{"slug": "a", "body": "---\n\nrule above\n"})
	if got := fs.files["a.md"].content; got != "---\n\nrule above\n" {
		t.Errorf("file = %q", got)
	}
}

// TestSave_Source covers whole-file saves and the front-matter guard.
func TestSave_Source(t *testing.T) {
	s, fs := fmServer(t, fmBlock+"old\n")
	err := callHandlerErr(t, s.save, map[string]any{"slug": "a", "source": "no fm\n"})
	if err == nil || !strings.Contains(err.Error(), "remove_front_matter") {
		t.Errorf("guard error = %v", err)
	}
	if fs.files["a.md"].content != fmBlock+"old\n" {
		t.Error("guarded save wrote the file")
	}
	withFM := "---\ntitle: B\n---\nnew\n"
	callHandler(t, s.save, map[string]any{"slug": "a", "source": withFM})
	if fs.files["a.md"].content != withFM {
		t.Errorf("file = %q", fs.files["a.md"].content)
	}
	callHandler(t, s.save, map[string]any{"slug": "a", "source": "bare\n", "remove_front_matter": true})
	if fs.files["a.md"].content != "bare\n" {
		t.Errorf("file = %q", fs.files["a.md"].content)
	}
	// A file without front matter accepts any source.
	callHandler(t, s.save, map[string]any{"slug": "a", "source": "again\n"})
}

func TestSave_BodyXorSource(t *testing.T) {
	s, _ := fmServer(t, "x\n")
	err := callHandlerErr(t, s.save, map[string]any{"slug": "a", "body": "b", "source": "s"})
	if err == nil || !strings.Contains(err.Error(), "not both") {
		t.Errorf("both: %v", err)
	}
	err = callHandlerErr(t, s.save, map[string]any{"slug": "a"})
	if err == nil || !strings.Contains(err.Error(), "body") {
		t.Errorf("neither: %v", err)
	}
	for _, k := range []string{"body", "source"} {
		if err := callHandlerErr(t, s.save, map[string]any{"slug": "a", k: "  \n"}); err == nil {
			t.Errorf("empty %s accepted", k)
		}
	}
}

func TestSave_MissingPage(t *testing.T) {
	s, _ := fmServer(t, "x\n")
	if err := callHandlerErr(t, s.save, map[string]any{"slug": "nope", "body": "b"}); err == nil {
		t.Error("save of a missing page succeeded")
	}
}

// TestSave_DraftUsesWorktreeFrontMatter: the draft's own front matter, not
// the default branch's, is re-attached.
func TestSave_DraftUsesWorktreeFrontMatter(t *testing.T) {
	s, fs := fmServer(t, "---\ntitle: Trunk\n---\ntrunk\n")
	wt := exactSource("---\ntitle: Draft\nowner: me\n---\ndraft\n")
	s.gitAt = func(string) (backend.Store, error) { return wt, nil }
	callHandler(t, s.save, map[string]any{"slug": "a", "body": "edited\n", "draft": "wt-1"})
	if got := fs.files["a.md"].content; got != "---\ntitle: Draft\nowner: me\n---\nedited\n" {
		t.Errorf("file = %q", got)
	}
	// Guard also reads the draft: trunk has no front matter, the draft does.
	s2, _ := fmServer(t, "plain\n")
	s2.gitAt = func(string) (backend.Store, error) { return wt, nil }
	if err := callHandlerErr(t, s2.save, map[string]any{"slug": "a", "source": "plain\n", "draft": "wt-1"}); err == nil {
		t.Error("guard ignored the draft's front matter")
	}
}

// TestSplit_ReassemblesAndMatchesExtract: Split parts concatenate back to
// the input and agree with Extract on the body.
func TestSplit_ReassemblesAndMatchesExtract(t *testing.T) {
	for _, in := range []string{
		"", "x", "---\na: b\n---", "---\na: b\n---\n", "---\r\na: b\r\n---\r\n \r\n\r\nx",
		"\xef\xbb\xbf---\na: b\n---\nx", "---\nunclosed\n", "\xef\xbb\xbfplain",
	} {
		parts, _ := frontmatter.Split([]byte(in))
		if got := parts.BOM + parts.Block + parts.Gap + parts.Body; got != in {
			t.Errorf("Split(%q) reassembles to %q", in, got)
		}
		_, body, _ := frontmatter.Extract([]byte(in))
		if string(body) != parts.Body {
			t.Errorf("Extract body %q != Split body %q for %q", body, parts.Body, in)
		}
	}
}

// TestSave_BodyWithFrontMatterRefused: a whole file posted as body would
// double the block, so it is refused when the file has front matter.
func TestSave_BodyWithFrontMatterRefused(t *testing.T) {
	s, fs := fmServer(t, fmBlock+"old\n")
	err := callHandlerErr(t, s.save, map[string]any{"slug": "a", "body": "---\ntitle: X\n---\nnew\n"})
	if err == nil || !strings.Contains(err.Error(), "starts with front matter") {
		t.Errorf("err = %v", err)
	}
	if fs.files["a.md"].content != fmBlock+"old\n" {
		t.Error("refused save wrote the file")
	}
}
