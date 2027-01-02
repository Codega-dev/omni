package translate

import (
	"strconv"
	"strings"
	"testing"
)

// keepItalics are rules under which *italics* are kept from the model.
var keepItalics = Rules{KeepItalics: true}

// roundTrip masks and restores content, as if the model returned it unchanged.
func roundTrip(masked string, spans []string) string {
	out, _ := restore(masked, spans)
	return out
}

func TestMask_NoMaskables(t *testing.T) {
	content := "# Hello\n\nSome plain text with no code, links, or images.\n"
	masked, spans := mask(content, Rules{})
	if masked != content {
		t.Errorf("expected content unchanged, got %q", masked)
	}
	if len(spans) != 0 {
		t.Errorf("expected no spans, got %v", spans)
	}
	if got := roundTrip(masked, spans); got != content {
		t.Errorf("round-trip mismatch: %q", got)
	}
}

func TestMask_RoundTrip(t *testing.T) {
	cases := map[string]string{
		"reference base64 angle": "[image1]: <data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==>\n",
		"reference base64 bare":  "[image2]: data:image/png;base64,abc123==\n",
		"inline base64 image":    "Here is a picture ![alt text](data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJ==) inline.\n",
		"fenced code block":      "Before\n\n```go\nfunc F() { return }\n```\n\nAfter\n",
		"inline code":            "Use the `stripBase64Images` function here.\n",
		"markdown link":          "See [the docs](https://example.com/guide) for details.\n",
		"reference link def":     "Read more[here].\n\n[here]: https://example.com/more\n",
		"bare url":               "Visit https://example.com/path?q=1 today.\n",
		"mixed":                  "# T\n\nText ![x](data:image/gif;base64,R0lGODdh==) and `code` and [link](https://a.example.com/c) and https://d.example.com/f\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			masked, spans := mask(content, Rules{})
			if strings.Contains(masked, "base64,") {
				t.Errorf("masked payload still contains base64 data:\n%s", masked)
			}
			if restored := roundTrip(masked, spans); restored != content {
				t.Errorf("round-trip mismatch.\nwant: %q\n got: %q", content, restored)
			}
		})
	}
}

func TestMask_TranslatesLinkText(t *testing.T) {
	content := "See [the user guide](https://example.com/guide) now.\n"
	masked, _ := mask(content, Rules{})
	if !strings.Contains(masked, "the user guide") {
		t.Errorf("link text should remain unmasked (translatable), got %q", masked)
	}
	if strings.Contains(masked, "example.com") {
		t.Errorf("URL should be masked, got %q", masked)
	}
}

// A link with a title does not have ")" right after its address, and still needs
// both masked.
func TestMask_TitledLink(t *testing.T) {
	cases := map[string]struct{ content, keep string }{
		"relative image with title": {"## ![](images/shot.png \"width=300\")\n", "images/shot.png"},
		"absolute image with title": {"![](https://example.com/a/shot.png \"width=600\")\n", "example.com"},
		"link with title":           {"See [the guide](en_US/cp/index.md \"Guide\") now.\n", "en_US/cp/index.md"},
		"angle destination":         {"![](<images/my shot.png>)\n", "my shot.png"},
		"paren title":               {"![alt](images/x.png (A caption))\n", "images/x.png"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			masked, spans := mask(tc.content, Rules{})
			if strings.Contains(masked, tc.keep) {
				t.Errorf("%q should be masked, got %q", tc.keep, masked)
			}
			if strings.Contains(masked, "width=") || strings.Contains(masked, "A caption") {
				t.Errorf("title should be masked, got %q", masked)
			}
			if restored := roundTrip(masked, spans); restored != tc.content {
				t.Errorf("round-trip mismatch.\nwant: %q\n got: %q", tc.content, restored)
			}
		})
	}
}

func TestMask_TitledLinkKeepsAltText(t *testing.T) {
	content := "![Safety labelling of mooring ropes](images/ce.jpg \"width=50\")\n"
	masked, _ := mask(content, Rules{})
	if !strings.Contains(masked, "Safety labelling of mooring ropes") {
		t.Errorf("alt text should remain unmasked (translatable), got %q", masked)
	}
}

func TestRestore_DroppedPlaceholder(t *testing.T) {
	spans := []string{"data:image/png;base64,AAAA==", "`code`"}
	// The model returned only the second marker.
	got, _ := restore("text {{NT:1}} end", spans)
	if got != "text `code` end" {
		t.Errorf("unexpected restore: %q", got)
	}
}

func TestMask_ItalicsAreProtected(t *testing.T) {
	content := "Open the *Rope Locker* and check the *Berth Editor* panel.\n"
	masked, spans := mask(content, keepItalics)

	for _, term := range []string{"Rope Locker", "Berth Editor"} {
		if strings.Contains(masked, term) {
			t.Errorf("%q should be masked, got %q", term, masked)
		}
	}
	if !strings.Contains(masked, "Open the") || !strings.Contains(masked, "panel") {
		t.Errorf("surrounding prose must stay translatable, got %q", masked)
	}
	if restored := roundTrip(masked, spans); restored != content {
		t.Errorf("round-trip mismatch.\nwant: %q\n got: %q", content, restored)
	}
}

// Bold is emphasis on prose, so masking it would leave English in the page.
func TestMask_BoldIsNotItalic(t *testing.T) {
	content := "This is **very important** and __also this__.\n"
	masked, _ := mask(content, keepItalics)
	for _, phrase := range []string{"very important", "also this"} {
		if !strings.Contains(masked, phrase) {
			t.Errorf("bold is prose and must stay translatable, got %q", masked)
		}
	}
}

// A term that the guidance translates has to reach the model although it is in
// italics.
func TestMask_GlossaryOverridesItalics(t *testing.T) {
	rules := ParseRules(spanishGuidance, "es")
	rules.KeepItalics = true
	content := "Open the *Tide Board* from the *Rope Locker*.\n"
	masked, spans := mask(content, rules)

	if !strings.Contains(masked, "Tide Board") {
		t.Errorf("a glossary-translated term must reach the model, got %q", masked)
	}
	if strings.Contains(masked, "Rope Locker") {
		t.Errorf("a term the glossary says nothing about stays masked, got %q", masked)
	}
	if restored := roundTrip(masked, spans); restored != content {
		t.Errorf("round-trip mismatch.\nwant: %q\n got: %q", content, restored)
	}
}

func TestGlossaryTermWithPunctuationIsNotMasked(t *testing.T) {
	rules := ParseRules(plainGuidance, "de")
	rules.KeepItalics = true
	masked, spans := mask("Click *Logbook.* then open *Logbook* here.", rules)
	if len(spans) != 0 {
		t.Fatalf("masked %d span(s), want 0: %q", len(spans), spans)
	}
	if strings.Contains(masked, "{{NT:") {
		t.Errorf("a glossary term was masked: %q", masked)
	}
	if want := "Click *Logbook*. then open *Logbook* here."; masked != want {
		t.Errorf("masked = %q, want %q", masked, want)
	}
}

func TestSplitEmphasisPunctuation(t *testing.T) {
	cases := []struct{ span, core, trailing string }{
		{"*Logbook.*", "*Logbook*", "."},
		{"*Logbook:*", "*Logbook*", ":"},
		{"*Berths.*", "*Berths*", "."},
		{"_My profile._", "_My profile_", "."},
		{"*Views, Charts,*", "*Views, Charts*", ","},
		{"*Logbook*", "*Logbook*", ""}, // nothing to split
		{"*...*", "*...*", ""},         // no letters, left alone
		{"*a.b*", "*a.b*", ""},         // interior punctuation is not trailing
		{"*Logbook.", "*Logbook.", ""}, // not a whole span
	}
	for _, c := range cases {
		core, trailing := splitEmphasisPunctuation(c.span)
		if core != c.core || trailing != c.trailing {
			t.Errorf("splitEmphasisPunctuation(%q) = (%q, %q), want (%q, %q)",
				c.span, core, trailing, c.core, c.trailing)
		}
	}
}

// A full stop inside a marker would be carried into the middle of a sentence.
func TestMaskedSpanLeavesPunctuationOutside(t *testing.T) {
	masked, spans := mask("Filters apply when creating *Berths.*", keepItalics)
	if len(spans) != 1 || spans[0] != "*Berths*" {
		t.Fatalf("spans = %q, want [\"*Berths*\"]", spans)
	}
	if !strings.HasSuffix(masked, "}}.") {
		t.Errorf("punctuation was masked with the span: %q", masked)
	}
}

// The source spelling "*butto*n" must not lose its last letter.
func TestMaskAbsorbsGluedWordCharacters(t *testing.T) {
	masked, spans := mask("click the *butto*n to the right", keepItalics)
	if len(spans) != 1 || spans[0] != "*butto*n" {
		t.Fatalf("spans = %q, want [\"*butto*n\"]", spans)
	}
	if restored := roundTrip(masked, spans); restored != "click the *butto*n to the right" {
		t.Errorf("round trip lost the glued letter: %q", restored)
	}
}

// Long italic sentences are prose, and long italic lists of labels are not.
func TestIsProseSpanFreesSentencesNotLabels(t *testing.T) {
	prose := []string{
		"*Over-tightening may cause the older ropes to fray, while under-tightening may cause the boats to drift from the quay*",
		"*Verify the Tideline buoy’s safety status with the appropriate authority in your country*",
		"*Example: If the average depth is 180 and the standard deviation is 15, then*",
		"*Chart View allows you to view the entire harbour chart. It enables you to zoom in and out of the chart*",
		"*How to set up access roles in the directory that Tideline will use for authorization*",
	}
	labels := []string{
		"*Logbook*",
		"*Adding, editing, and deleting a collection*",
		"*Boat number, Created at, Update at, Boat type, Completed at, Origin,*",
		"*Create point, Draw ruler, Draw rectangle, Draw ellipse, Draw shape, Brush tool,*",
		"*Name, Address, Contact first name, Contact last name, Email, Phone,*",
		"*Harbourmaster review, Crew review, Invalid image review, Manual review,*",
		"*Daily weather report creation and printing for Northern Outer Harbour Berths*",
	}
	for _, s := range prose {
		if !isProseSpan(s) {
			t.Errorf("isProseSpan(%.60q…) = false, want true — this is a sentence", s)
		}
	}
	for _, s := range labels {
		if isProseSpan(s) {
			t.Errorf("isProseSpan(%.60q…) = true, want false — this is a label", s)
		}
	}
}

func TestProseSpanIsNotMasked(t *testing.T) {
	src := "**Note:** *Verify the Tideline buoy’s safety status with the appropriate authority in your country.*"
	masked, spans := mask(src, keepItalics)
	if len(spans) != 0 {
		t.Errorf("a sentence in italics was masked: %q", spans)
	}
	if strings.Contains(masked, "{{NT:") {
		t.Errorf("masked = %q, want the sentence left in place", masked)
	}
	// A short label is still masked.
	masked, spans = mask("Click *Logbook* now.", keepItalics)
	if len(spans) != 1 || spans[0] != "*Logbook*" {
		t.Errorf("a UI label must still be masked, got %q (%q)", spans, masked)
	}
}

func TestDroppedSpanIssuesAreDamaging(t *testing.T) {
	restored, lost := restore("Ver [Vista](https://invented.example.com/) aquí.", []string{"/real/target/", "`code`"})
	if len(lost) != 2 {
		t.Fatalf("lost = %q, want both spans reported", lost)
	}
	if strings.Contains(restored, "{{NT:") {
		t.Errorf("restored text should carry no markers: %q", restored)
	}
	issues := lostSpans(lost, 0)
	if len(issues) != 2 {
		t.Fatalf("got %d issue(s), want 2", len(issues))
	}
	for _, i := range issues {
		if !i.Kind.Damaging() {
			t.Errorf("a dropped span must be damaging, got %s", i.Kind)
		}
	}
	if _, lost := restore("Ver {{NT:0}} y {{NT:1}}.", []string{"/a/", "/b/"}); len(lost) != 0 {
		t.Errorf("no span was dropped, got %q", lost)
	}
	// The preview never carries a whole data URI.
	big := "data:image/png;base64," + strings.Repeat("A", 4000)
	for _, i := range lostSpans([]string{big}, 0) {
		if len(i.Message) > 300 {
			t.Errorf("finding carries %d chars, want a bounded preview", len(i.Message))
		}
	}
}

// A new pattern renumbers the markers after it, so what has to hold is the round
// trip and that every span has its marker.
func TestRegression_MaskingRoundTripsEveryOriginalKind(t *testing.T) {
	cases := map[string]string{
		"fenced code":      "Before\n\n```go\nfunc F() { return }\n```\n\nAfter\n",
		"inline code":      "Use the `stripBase64Images` helper here.\n",
		"inline base64":    "A picture ![alt](data:image/png;base64,iVBORw0KGgoAAA==) inline.\n",
		"reference base64": "[image1]: <data:image/png;base64,iVBORw0KGgoAAA==>\n",
		"markdown link":    "See [the docs](https://example.com/guide) for details.\n",
		"reference def":    "Read more[here].\n\n[here]: https://example.com/more\n",
		"bare url":         "Visit https://example.com/x for details.\n",
		"everything at once": "# H\n\nSee [docs](https://example.com/a) and `code`.\n\n```\nfenced\n```\n\n" +
			"![img](data:image/png;base64,AAAA)\n\nBare https://example.com/b here.\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			masked, spans := mask(content, Rules{})
			if got := roundTrip(masked, spans); got != content {
				t.Errorf("round trip changed the document:\n got %q\nwant %q", got, content)
			}
			for i := range spans {
				if !strings.Contains(masked, "{{NT:"+strconv.Itoa(i)+"}}") {
					t.Errorf("span %d has no marker in the masked text: %q", i, masked)
				}
			}
		})
	}
}

// Only an element with an icon class is kept whole; other spans hold prose.
func TestRegression_MaskingLeavesOrdinaryHTMLTranslatable(t *testing.T) {
	content := `Click <span class="highlight">the button</span> to continue.` + "\n"
	masked, spans := mask(content, Rules{})
	if len(spans) != 0 {
		t.Errorf("nothing here should be masked, got %v", spans)
	}
	if !strings.Contains(masked, "the button") {
		t.Errorf("ordinary span text must stay translatable: %q", masked)
	}

	icon := `Click <span class="material-icons">edit</span> to continue.` + "\n"
	maskedIcon, iconSpans := mask(icon, Rules{})
	if len(iconSpans) != 1 {
		t.Fatalf("the icon element should be masked whole, got %v", iconSpans)
	}
	if strings.Contains(maskedIcon, "edit") {
		t.Errorf("the icon's name must not reach the model: %q", maskedIcon)
	}
	if roundTrip(maskedIcon, iconSpans) != icon {
		t.Error("icon masking must round trip")
	}
}
