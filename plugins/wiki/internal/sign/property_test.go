package sign

import (
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

// genPage is a generated page, kept as the parts it was built from so a test
// can say exactly what writing `signed:` must produce.
type genPage struct {
	bom, open, closing, eol  string
	before, oldSigned, after string // the block's inner text around the signed key
	rest                     string
}

func (g genPage) page(signed string) string {
	return g.bom + g.open + g.before + signed + g.after + g.closing + g.rest
}

var frontLines = []string{
	"title: A page", "weight: 3", "# a comment", "", "   ", "owner: \"Q: R\" # trailing",
	"description: |\n  first line\n  second line\n\n  after a gap", "tags:\n  - one\n  - two",
	"tags:\n- one\n- two", "signatures: [a@x.test, B@x.test]", "version: 1.10", "list: [a, b]",
	"folded: >-\n  words\n  more words", "# signed: [a comment that names the key]", "x-note: signed",
	"signed_by: someone", "map:\n  signed: inner\n  other: 1",
}

var oldSigneds = []string{
	"signed:\n  - email: old@x.test\n    name: Old\n",
	"signed:\n- email: old@x.test\n  name: Old\n",
	"signed: []\n",
	"signed:\n  - email: old@x.test\n    # why\n    name: Old\n",
	"\"signed\":\n  - {email: old@x.test}\n",
}

var bodies = []string{
	"", "body\n", "\n\n# Heading\n\ntext\n", "![one](img/one.png)\n", "| a | b |\n|---|---|\n| ![t](img/two.png) | x |\n",
	"signed:\n  not front matter\n---\n", "---\nnot: front matter\n---\n", "text without final newline",
	"![a](img/one.png) and ![b](/img/two.png?x=1)\n",
}

func genBlock(rng *rand.Rand) genPage {
	g := genPage{eol: "\n", open: "---\n", closing: "---\n"}
	if rng.Intn(5) == 0 {
		g.eol = "\r\n"
	}
	g.open = "---" + g.eol
	g.closing = "---" + g.eol
	if rng.Intn(4) == 0 {
		g.closing = "---" // file ends at the closing line
	}
	if rng.Intn(8) == 0 {
		g.bom = "\xef\xbb\xbf"
	}
	lines := func(n int) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			b.WriteString(frontLines[rng.Intn(len(frontLines))] + "\n")
		}
		return b.String()
	}
	g.before, g.after = lines(rng.Intn(4)), lines(rng.Intn(4))
	if rng.Intn(3) > 0 {
		g.oldSigned = oldSigneds[rng.Intn(len(oldSigneds))]
	}
	g.rest = ""
	if g.closing != "---" {
		g.rest = bodies[rng.Intn(len(bodies))]
	}
	crlf := func(s string) string { return strings.ReplaceAll(s, "\n", g.eol) }
	g.before, g.after, g.oldSigned = crlf(g.before), crlf(g.after), crlf(g.oldSigned)
	if g.eol == "\r\n" {
		g.rest = strings.ReplaceAll(g.rest, "\n", "\r\n")
	}
	return g
}

var entryText = []string{"", "a@x.test", "Alice", `"q"`, "x: y", "#h", "  pad  ", "日本語", "line\nbreak", "tab\t", "'s'", "- d", "v1:abc"}

func genEntries(rng *rand.Rand) []SignedEntry {
	var out []SignedEntry
	pick := func() string { return entryText[rng.Intn(len(entryText))] }
	for n := 1 + rng.Intn(3); n > 0; n-- {
		e := SignedEntry{Email: pick(), Name: pick(), Title: pick(), SignedAt: pick()}
		if rng.Intn(2) == 0 {
			e.Meaning, e.Fingerprint = "approved", "v1:"+pick()
		}
		out = append(out, e)
	}
	return out
}

var propFiles = map[string]string{"img/one.png": "blob-1", "img/two.png": "blob-2", "/img/two.png": "blob-2"}

func propLookup(p string) (string, bool) {
	b, ok := propFiles[strings.TrimPrefix(p, "/")]
	return b, ok
}

// TestWriteSignedPreservesEveryOtherByte builds pages from known parts and
// requires WriteSigned to change exactly the signed key, and never the
// fingerprint.
func TestWriteSignedPreservesEveryOtherByte(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	for i := 0; i < 3000; i++ {
		g := genBlock(rng)
		entries := genEntries(rng)
		in := g.page(g.oldSigned)

		out, err := WriteSigned([]byte(in), entries)
		if err != nil {
			t.Fatalf("iteration %d: %v\npage %q", i, err, in)
		}
		rendered := withEOL(renderSigned(entries), g.eol)
		var want string
		if g.oldSigned == "" {
			want = g.bom + g.open + g.before + g.after + rendered + g.closing + g.rest
		} else {
			want = g.page(rendered)
		}
		if string(out) != want {
			t.Fatalf("iteration %d: other bytes changed\n in: %q\nout: %q\nwant: %q", i, in, out, want)
		}
		if got, err := ReadSigned(out); err != nil || !reflect.DeepEqual(got, normaliseText(entries)) {
			t.Fatalf("iteration %d: read back %+v (%v), want %+v", i, got, err, entries)
		}
		if string(Strip(out)) != string(Strip([]byte(in))) {
			t.Fatalf("iteration %d: Strip differs", i)
		}
		if string(Strip([]byte(in))) != g.bom+g.open+g.before+g.after+g.closing+g.rest {
			t.Fatalf("iteration %d: Strip is not the page without its key\n in: %q\nstrip: %q", i, in, Strip([]byte(in)))
		}
		fpIn, e1 := Fingerprint("p.md", []byte(in), propLookup)
		fpOut, e2 := Fingerprint("p.md", out, propLookup)
		if (e1 == nil) != (e2 == nil) || fpIn != fpOut {
			t.Fatalf("iteration %d: fingerprint changed: %v %v", i, e1, e2)
		}
		again, err := WriteSigned(out, entries)
		if err != nil || string(again) != string(out) {
			t.Fatalf("iteration %d: not idempotent", i)
		}
		if ch := DiffSigned([]byte(in), out); g.oldSigned == "" && ch != SignedAdded {
			t.Fatalf("iteration %d: DiffSigned = %v, want added", i, ch)
		}
		removed, err := WriteSigned(out, nil)
		if err != nil || string(removed) != string(Strip([]byte(in))) {
			t.Fatalf("iteration %d: removing the key left %q", i, removed)
		}
	}
}

// normaliseText is what an entry reads back as: strings that are not valid
// UTF-8 are repaired on the way out.
func normaliseText(in []SignedEntry) []SignedEntry {
	out := make([]SignedEntry, len(in))
	for i, e := range in {
		out[i] = SignedEntry{
			Email: strings.ToValidUTF8(e.Email, "\uFFFD"), Name: strings.ToValidUTF8(e.Name, "\uFFFD"),
			Title: strings.ToValidUTF8(e.Title, "\uFFFD"), SignedAt: strings.ToValidUTF8(e.SignedAt, "\uFFFD"),
			Meaning: e.Meaning, Fingerprint: e.Fingerprint,
		}
	}
	return out
}

// TestFingerprintStableUnderSignedChanges: any `signed:` content, in any
// style, leaves the fingerprint alone.
func TestFingerprintStableUnderSignedChanges(t *testing.T) {
	rng := rand.New(rand.NewSource(9))
	for i := 0; i < 500; i++ {
		g := genBlock(rng)
		a := g.page(oldSigneds[rng.Intn(len(oldSigneds))])
		b := g.page(withEOL(oldSigneds[rng.Intn(len(oldSigneds))], g.eol))
		fa, _ := Fingerprint("p.md", []byte(a), propLookup)
		fb, _ := Fingerprint("p.md", []byte(b), propLookup)
		if fa != fb {
			t.Fatalf("signed content changed the fingerprint:\n%q\n%q", a, b)
		}
	}
}
