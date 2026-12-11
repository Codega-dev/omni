package pipeline

import (
	"strings"
	"testing"
)

// Cases drawn from the observed misses: split-word queries that BM25
// ('simple' dict, no camel splitting) could never match.
func TestCodeKeywords_SplitsObservedSymbols(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"Inspector.sizingRows", []string{"inspector", "sizing", "rows", "sizingrows"}},
		{"SizeHints", []string{"size", "hints", "sizehints"}},
		{"buildSizeSection", []string{"build", "size", "section", "buildsizesection"}},
		{"applyHintsProps", []string{"apply", "hints", "props", "applyhintsprops"}},
		{"canvasNodeMinSize", []string{"canvas", "node", "min", "size", "canvasnodeminsize"}},
		{"MaxChunkChars", []string{"max", "chunk", "chars", "maxchunkchars"}},
		{"EmbedInput", []string{"embed", "input", "embedinput"}},
	}
	for _, c := range cases {
		got := CodeKeywords(c.in)
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("CodeKeywords(%q) = %q, missing %q", c.in, got, w)
			}
		}
		t.Logf("CodeKeywords(%q) = %q", c.in, got)
	}
}

func TestCodeKeywords_QueryWordsNowMatch(t *testing.T) {
	// The failing query's words must all appear as keyword tokens for the
	// section whose title carries the symbol.
	kw := " " + CodeKeywords("func Inspector.sizingRows", "Inspector.sizingRows", "Inspector") + " "
	for _, word := range []string{"sizing", "rows", "inspector"} {
		if !strings.Contains(kw, " "+word+" ") {
			t.Errorf("keywords %q missing query word %q", kw, word)
		}
	}
}

func TestCodeKeywords_DedupsAndSkipsNoise(t *testing.T) {
	got := CodeKeywords("Inspector", "Inspector.sizingRows", "Inspector")
	if strings.Count(got, "inspector") != 1 {
		t.Errorf("keywords %q should hold inspector once", got)
	}
	if strings.Contains(got, " h ") || strings.HasSuffix(got, " h") {
		t.Errorf("keywords %q should drop single letters", got)
	}
	if got == "" {
		t.Error("empty input edge: non-empty parts must produce keywords")
	}
	if CodeKeywords("") != "" || CodeKeywords("!!!") != "" {
		t.Error("empty/noise input must yield empty keywords")
	}
}

// simpleTokens approximates Postgres' 'simple' dictionary: lowercase,
// split on non-alphanumerics, no stemming, no camel splitting.
func simpleTokens(s string) map[string]bool {
	out := map[string]bool{}
	for _, tok := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')
	}) {
		out[tok] = true
	}
	return out
}

// Before/after measurement for migration 8: with the old FTS text
// (title + content) a split-word query can never match; with keywords
// folded in, every query word is a token. websearch_to_tsquery ANDs the
// words, so one missing word drops the hit.
func TestCodeKeywords_BeforeAfterFTSMatch(t *testing.T) {
	title := "func Inspector.sizingRows"
	content := "func (in *Inspector) sizingRows() []data.Row { if in.node == nil { return nil } }"
	queryWords := []string{"sizing", "rows"}

	oldFTS := simpleTokens(title + " " + content)
	for _, w := range queryWords {
		if oldFTS[w] {
			t.Fatalf("old FTS text unexpectedly matches %q — fixture invalid", w)
		}
	}
	t.Logf("before: query words %v absent from old FTS tokens (hit impossible)", queryWords)

	kw := CodeKeywords(title, "Inspector.sizingRows", "Inspector")
	newFTS := simpleTokens(title + " " + content + " " + kw)
	for _, w := range queryWords {
		if !newFTS[w] {
			t.Errorf("after: query word %q still missing from FTS tokens %q", w, kw)
		}
	}
	t.Logf("after: keywords %q supply every query word", kw)
}
