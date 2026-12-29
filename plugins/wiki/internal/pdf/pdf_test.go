package pdf

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

// TestMain lets the test binary be Render's child.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == ChildCommand {
		if len(os.Environ()) != 0 {
			fmt.Fprintln(os.Stderr, "the child has an environment")
			os.Exit(1)
		}
		if err := Child(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const boarding = `# Boarding a ferry

Read this before the first sailing.

## Ramp checks

- lower the ramp
- count the passengers
  1. adults
  2. children

### Night sailings

| Deck | Seats |
| --- | --- |
| Upper | forty |
| ![missing deck plan](plans/deck.png) | ![ramp](ramp.png) |

> [!NOTE]
> The ramp is wet in the morning.

` + "```\nhorn --long 2\n```" + `

![ramp photo](ramp.png)

![missing harbour map](maps/harbour.png)

![cut short photo](short.png) ![unknown glyph](icon:no-such-glyph)

See [the timetable](timetable.md#winter-times), [all times](timetable),
[the tide tables](../elsewhere/tides.md) and [the port office](https://port.example/office).
`

func ferryDoc(t *testing.T) Document {
	t.Helper()
	photo := testPNG(t)
	return Document{
		Title:       "Harbour handbook",
		Description: "How the crew works.",
		Language:    "en",
		Brand: Brand{
			Name:      "Harbour Ferry",
			LegalName: "Harbour Ferry Company Ltd",
			Cover:     color.RGBA{0x12, 0x43, 0x5b, 0xff},
			Mark:      photo,
		},
		Year:  2031,
		Facts: []Fact{{Label: "Version", Value: "4"}},
		Stamp: "Printed for the night crew",
		Pages: []Page{
			{Level: 1, Title: "Boarding a ferry", Place: "crew/boarding.md", Markdown: boarding, NewSheet: true,
				Signed: []Signature{{Name: "Robin *Quay*", Title: "Skipper | relief", Meaning: "Approved", Date: "2031-05-14"}}},
			{Level: 2, Title: "Timetable", Place: "crew/timetable.md", Markdown: "# Winter times\n\nSee [boarding](/crew/boarding)."},
		},
		Images: map[string][]byte{"ramp.png": photo, "short.png": photo[:len(photo)/2]},
	}
}

func TestBuildDocument(t *testing.T) {
	doc := ferryDoc(t)
	got := read(t, build(t, doc))

	for _, want := range []string{
		"Harbour handbook", "Printed for the night crew", "© 2031 Harbour Ferry Company Ltd",
		"lower the ramp", "children", "Upper", "forty",
		"Note", "The ramp is wet in the morning.", "horn --long 2",
		"missing deck plan", "missing harbour map", "cut short photo", "unknown glyph", "the tide tables",
		"Signatures", "Robin *Quay*", "Skipper | relief", "Approved", "2031-05-14",
	} {
		if !strings.Contains(got.text, want) {
			t.Errorf("text lacks %q", want)
		}
	}
	if strings.Contains(got.text, "Draft") {
		t.Error("an approved document says it is a draft")
	}
	// The photo and the mark are one file, stored once.
	if got.images != 1 {
		t.Errorf("pictures = %d, want 1", got.images)
	}

	// Titles head their pages, the repeated "# Boarding a ferry" is gone and
	// the other headings sit below their page's title.
	wantMarks := []string{"Boarding a ferry", "Ramp checks", "Night sailings", "Timetable", "Winter times"}
	if !slices.Equal(got.marks, wantMarks) {
		t.Errorf("bookmarks = %q, want %q", got.marks, wantMarks)
	}
	// The contents list the pages, not the headings in them: a listed one prints twice.
	for heading, times := range map[string]int{"Ramp checks": 1, "Timetable": 2, "Night sailings": 1, "Winter times": 1} {
		if n := strings.Count(got.text, heading); n != times {
			t.Errorf("%q printed %d times, want %d", heading, n, times)
		}
	}

	for _, want := range []string{
		"crew/timetable.md#winter-times", // a heading of another page
		"crew/timetable.md",              // a page named without ".md"
		"crew/boarding.md",               // a page named from the root
	} {
		if !slices.Contains(got.dests, want) {
			t.Errorf("no link to %q in %q", want, got.dests)
		}
		if !slices.Contains(got.places, want) {
			t.Errorf("no block declares %q", want)
		}
	}
	for _, d := range got.dests {
		if strings.Contains(d, "tides") {
			t.Errorf("a page outside the document is linked: %q", d)
		}
	}
	if want := []string{"https://port.example/office"}; !slices.Equal(slices.Compact(got.uris), want) {
		t.Errorf("web links = %q, want %q", got.uris, want)
	}

	doc.Draft = true
	draft := read(t, build(t, doc))
	if !strings.Contains(draft.text, "Draft, not approved") {
		t.Error("the draft line is missing")
	}
	for _, gone := range []string{"Signatures", "Robin", "2031-05-14"} {
		if strings.Contains(draft.text, gone) {
			t.Errorf("a draft prints %q", gone)
		}
	}
}

func TestBuildSameBytes(t *testing.T) {
	doc := ferryDoc(t)
	if !bytes.Equal(build(t, doc), build(t, doc)) {
		t.Fatal("two builds of one document differ")
	}
}

func TestBuildLanguages(t *testing.T) {
	doc := ferryDoc(t)
	doc.Language = "de-AT"
	got := read(t, build(t, doc))
	for _, want := range []string{"Inhalt", "Seite 2 von", "Hinweis", "Unterschriften", "Bedeutung", "Datum"} {
		if !strings.Contains(got.text, want) {
			t.Errorf("German text lacks %q", want)
		}
	}
	doc.Draft = true
	if got := read(t, build(t, doc)); !strings.Contains(got.text, "Entwurf, nicht freigegeben") {
		t.Error("the German draft line is missing")
	}

	// Every language has every word.
	for _, lang := range []string{"en", "de", "fr", "es", "it", "pt"} {
		w := reflect.ValueOf(wordsFor(lang))
		callouts := reflect.ValueOf(wordsFor(lang).Callouts)
		for _, v := range []reflect.Value{w, callouts, reflect.ValueOf(CoverWordsFor(lang))} {
			for i := range v.NumField() {
				if v.Field(i).IsZero() {
					t.Errorf("%s has no %s", lang, v.Type().Field(i).Name)
				}
			}
		}
	}
	if wordsFor("xx") != wordsFor("en") {
		t.Error("an unknown language is not English")
	}
}

func TestRenderChild(t *testing.T) {
	doc := ferryDoc(t)
	out, err := Render(context.Background(), doc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, build(t, doc)) {
		t.Error("the child's document differs from one built here")
	}

	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Render(ended, doc); !errors.Is(err, context.Canceled) {
		t.Errorf("ended context: %v", err)
	}

	// A context that ends while the child draws stops the child.
	long := doc
	long.Pages = []Page{{Level: 1, Title: "Log", Place: "log.md", Markdown: table(20000)}}
	short, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := Render(short, long); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("context ending mid-render: %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("the child ran %s after its context ended", d)
	}

	// A caller waiting its turn leaves when its context ends.
	renderSlot <- struct{}{}
	waiting, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = Render(waiting, doc)
	<-renderSlot
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting caller: %v", err)
	}

	defer func(n int) { maxInput = n }(maxInput)
	maxInput = 16
	if err := Child(strings.NewReader(`{"title":"longer than the limit"}`), io.Discard); !errors.Is(err, errTooLarge) {
		t.Errorf("child, oversized input: %v", err)
	}
	if _, err := Render(context.Background(), doc); !errors.Is(err, errTooLarge) {
		t.Errorf("parent, oversized input: %v", err)
	}
}

func TestBuildHostilePage(t *testing.T) {
	// A real picture on disk: it would show if any address were opened.
	secret := filepath.Join(t.TempDir(), "secret.png")
	if err := os.WriteFile(secret, testPNG(t), 0o600); err != nil {
		t.Fatal(err)
	}
	var md strings.Builder
	for i, address := range []string{secret, "file://" + secret, "../../etc/passwd", "file:///etc/passwd"} {
		fmt.Fprintf(&md, "![picture %d](%s) [link %d](%s)\n\n", i, address, i, address)
	}
	md.WriteString(table(20000))
	md.WriteString("\n" + strings.Repeat("> ", 200) + "deepest words\n")

	// Render holds the time and memory limits. The race detector draws several
	// times slower than the wiki does, so it alone is given longer.
	if raceBuild() {
		defer func(d time.Duration) { renderTimeout = d }(renderTimeout)
		renderTimeout = 10 * time.Minute
	}
	start := time.Now()
	out, err := Render(context.Background(), Document{
		Title: "Hostile",
		Pages: []Page{{Level: 1, Title: "Traps", Place: "traps.md", Markdown: md.String()}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("drawn in %s, %d bytes", time.Since(start), len(out))

	got := read(t, out)
	for _, want := range []string{"picture 0", "picture 3", "link 3", "row 19999"} {
		if !strings.Contains(got.text, want) {
			t.Errorf("text lacks %q", want)
		}
	}
	if got.images != 0 {
		t.Errorf("%d pictures were read from disk", got.images)
	}
	if len(got.uris) != 0 {
		t.Errorf("web links = %q, want none", got.uris)
	}
	for _, d := range got.dests {
		if strings.Contains(d, "passwd") || strings.Contains(d, "secret") {
			t.Errorf("link to %q", d)
		}
	}
}

func raceBuild() bool {
	info, _ := debug.ReadBuildInfo()
	return info != nil && slices.Contains(info.Settings, debug.BuildSetting{Key: "-race", Value: "true"})
}

func table(rows int) string {
	var b strings.Builder
	b.WriteString("| entry | note |\n| --- | --- |\n")
	for i := range rows {
		fmt.Fprintf(&b, "| row %d | calm |\n", i)
	}
	return b.String()
}

func build(t *testing.T, doc Document) []byte {
	t.Helper()
	out, err := Build(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func testPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 60, 60))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	for i := range 60 {
		img.Set(i, i, color.RGBA{A: 0xff})
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// readPDF is what a PDF says, read back from the file.
type readPDF struct {
	text   string   // every sheet's text runs, one space apart
	marks  []string // bookmark titles, in order
	dests  []string // the places links lead to
	places []string // the places declared
	uris   []string // the web addresses links lead to
	images int      // picture objects, masks apart
}

var (
	objectStart = regexp.MustCompile(`(?m)^(\d+) 0 obj\n`)
	streamLen   = regexp.MustCompile(`/Length (\d+) >>\nstream\n$`)
	pageRef     = regexp.MustCompile(`(\d+) 0 R`)
	fontRef     = regexp.MustCompile(`/(F\d+) (\d+) 0 R`)
	unicodeRef  = regexp.MustCompile(`/ToUnicode (\d+) 0 R`)
	mapLine     = regexp.MustCompile(`(?m)^<(....)> <(\w+)>$`)
	contentRef  = regexp.MustCompile(`/Contents (\d+) 0 R`)
	destLink    = regexp.MustCompile(`/Rect \[[^\]]*\] /Dest <([0-9A-F]+)>`)
	uriLink     = regexp.MustCompile(`/URI /URI (\([^)]*\)|<[0-9A-F]+>)`)
	namedDest   = regexp.MustCompile(`<([0-9A-F]+)> \[\d+ 0 R /XYZ`)
	outlineMark = regexp.MustCompile(`/Title (\(.*\)|<[0-9A-F]+>) /Parent`)
)

// read parses the file glimmer's vector writer makes: plain objects with
// Flate streams, and text as glyph numbers mapped by each font's ToUnicode.
func read(t *testing.T, raw []byte) readPDF {
	t.Helper()
	objects, streams := map[int]string{}, map[int]string{}
	at := objectStart.FindIndex(raw)
	if at == nil {
		t.Fatal("not a PDF")
	}
	for rest := raw[at[0]:]; ; {
		head := objectStart.FindSubmatchIndex(rest)
		if head == nil || head[0] != 0 {
			break
		}
		id, _ := strconv.Atoi(string(rest[head[2]:head[3]]))
		rest = rest[head[1]:]
		end := bytes.Index(rest, []byte("endobj\n"))
		if s := bytes.Index(rest, []byte("stream\n")); s >= 0 && s < end {
			s += len("stream\n")
			n := streamLen.FindSubmatch(rest[:s])
			if n == nil {
				t.Fatalf("object %d: stream without a length", id)
			}
			size, _ := strconv.Atoi(string(n[1]))
			data := rest[s : s+size]
			if z, err := zlib.NewReader(bytes.NewReader(data)); err == nil {
				if plain, err := io.ReadAll(z); err == nil {
					data = plain
				}
			}
			objects[id], streams[id] = string(rest[:s]), string(data)
			end = s + size + bytes.Index(rest[s+size:], []byte("endobj\n"))
		} else {
			objects[id] = string(rest[:end])
		}
		rest = rest[end+len("endobj\n"):]
	}

	var out readPDF
	var runs []string
	number := func(s string) int { n, _ := strconv.Atoi(s); return n }
	for _, ref := range pageRef.FindAllStringSubmatch(objects[2], -1) {
		page := objects[number(ref[1])]
		fonts := map[string]map[string]string{}
		for _, f := range fontRef.FindAllStringSubmatch(page, -1) {
			cmap := unicodeRef.FindStringSubmatch(objects[number(f[2])])
			if cmap == nil {
				continue
			}
			glyphs := map[string]string{}
			for _, g := range mapLine.FindAllStringSubmatch(streams[number(cmap[1])], -1) {
				glyphs[g[1]] = fromUTF16(g[2])
			}
			fonts[f[1]] = glyphs
		}
		font := ""
		content := contentRef.FindStringSubmatch(page)
		for _, line := range strings.Split(streams[number(content[1])], "\n") {
			f := strings.Fields(line)
			switch {
			case len(f) == 0:
			case f[len(f)-1] == "Tf":
				font = f[0][1:]
			case f[len(f)-1] == "TJ":
				var run strings.Builder
				for _, part := range strings.Split(line, "<")[1:] {
					for hex := part[:strings.Index(part, ">")]; len(hex) >= 4; hex = hex[4:] {
						run.WriteString(fonts[font][hex[:4]])
					}
				}
				runs = append(runs, run.String())
			}
		}
	}
	out.text = strings.Join(strings.Fields(strings.Join(runs, " ")), " ")

	unhex := func(s string) string {
		var b []byte
		fmt.Sscanf(s, "%X", &b)
		return string(b)
	}
	for id := 1; id <= len(objects); id++ { // the outline is written as it reads
		o := objects[id]
		for _, m := range destLink.FindAllStringSubmatch(o, -1) {
			out.dests = append(out.dests, unhex(m[1]))
		}
		for _, m := range namedDest.FindAllStringSubmatch(o, -1) {
			out.places = append(out.places, unhex(m[1]))
		}
		for _, m := range uriLink.FindAllStringSubmatch(o, -1) {
			out.uris = append(out.uris, pdfString(m[1]))
		}
		if m := outlineMark.FindStringSubmatch(o); m != nil {
			out.marks = append(out.marks, pdfString(m[1]))
		}
		if strings.Contains(o, "/Subtype /Image") && !strings.Contains(o, "/DeviceGray") {
			out.images++
		}
	}
	return out
}

// pdfString reads a PDF text string in either of the forms it is written in.
func pdfString(s string) string {
	if hex, ok := strings.CutPrefix(s, "<FEFF"); ok {
		return fromUTF16(strings.TrimSuffix(hex, ">"))
	}
	return strings.Trim(s, "()")
}

func fromUTF16(hex string) string {
	var units []uint16
	for ; len(hex) >= 4; hex = hex[4:] {
		u, _ := strconv.ParseUint(hex[:4], 16, 16)
		units = append(units, uint16(u))
	}
	return string(utf16.Decode(units))
}
