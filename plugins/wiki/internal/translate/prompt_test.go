package translate

import (
	"strings"
	"testing"
)

const markerRuleText = "Repeat every one EXACTLY as it is"

// promptFor is the prompt for a whole page.
func promptFor(content, from, to, guidance string) string {
	return pagePrompt(content, Page{Source: content, From: from, To: to, Guidance: guidance})
}

func TestCleanGuidance_ReadsFreeFormMarkdown(t *testing.T) {
	content := "# Guidance\n\nTranslate for a harbour crew.\nUse the formal \"usted\", never \"tú\".\n\n- moorings -> amarras (never cabos)\n- Tide Board -> tabla de mareas\n"
	got := cleanGuidance(content)
	for _, want := range []string{"harbour crew", `formal "usted"`, "amarras", "tabla de mareas"} {
		if !strings.Contains(got, want) {
			t.Errorf("guidance should contain %q; got:\n%s", want, got)
		}
	}
}

func TestCleanGuidance_TrimsSurroundingWhitespace(t *testing.T) {
	if got := cleanGuidance("\n\n  Use formal register.  \n\n"); got != "Use formal register." {
		t.Errorf("expected trimmed guidance, got %q", got)
	}
}

// A separator or a marker typed into a guidance file would break the reply.
func TestCleanGuidance_StripsPipelineControlTokens(t *testing.T) {
	got := cleanGuidance("Use formal register.\n" + partSeparator + "\nKeep {{NT:0}} intact.\n")
	if strings.Contains(got, partSeparator) {
		t.Errorf("part separator must be stripped from guidance; got:\n%s", got)
	}
	if markerRe.MatchString(got) {
		t.Errorf("{{NT:n}} markers must be stripped from guidance; got:\n%s", got)
	}
	if !strings.Contains(got, "Use formal register.") {
		t.Errorf("real guidance text should survive; got:\n%s", got)
	}
}

// Guidance files are pages, and their front matter would be a second document in
// the prompt.
func TestCleanGuidance_DropsFrontMatter(t *testing.T) {
	body := "# Translator guidance — German (de)\n\nUse the formal \"Sie\".\n"
	got := cleanGuidance("---\ntitle: glossary\ndescription: glossary\n---\n" + body)
	if strings.Contains(got, "title: glossary") || strings.HasPrefix(got, "---") {
		t.Errorf("guidance must not carry its own front matter, got %q", got)
	}
	if !strings.Contains(got, "Use the formal") {
		t.Errorf("guidance prose should survive, got %q", got)
	}
}

func TestCleanGuidance_StripsFramingMarkers(t *testing.T) {
	dirty := "Style notes.\n" + documentOpen + "\n" + documentClose + "\n" + guidanceClose + "\nMore notes.\n"
	got := cleanGuidance(dirty)
	for _, marker := range framing {
		if strings.Contains(got, marker) {
			t.Errorf("%s survived cleanGuidance: %q", marker, got)
		}
	}
	if !strings.Contains(got, "Style notes.") || !strings.Contains(got, "More notes.") {
		t.Errorf("guidance prose should survive, got %q", got)
	}
}

func TestRegression_GuidanceControlTokensAreStripped(t *testing.T) {
	got := cleanGuidance("Use formal register.\n" + partSeparator + "\nKeep {{NT:0}} intact.\n" + documentOpen + "\n")
	for _, token := range []string{partSeparator, documentOpen, "{{NT:0}}"} {
		if strings.Contains(got, token) {
			t.Errorf("guidance still contains the control token %q:\n%s", token, got)
		}
	}
	if !strings.Contains(got, "Use formal register.") {
		t.Errorf("the editor's prose should survive:\n%s", got)
	}
}

func TestPagePrompt_ContainsLanguageNames(t *testing.T) {
	prompt := promptFor("# Hello", "en_US", "de", "")
	if !strings.Contains(prompt, "English") {
		t.Errorf("prompt should mention source language name 'English'; got:\n%s", prompt)
	}
	if !strings.Contains(prompt, "German") {
		t.Errorf("prompt should mention target language name 'German'; got:\n%s", prompt)
	}
}

func TestPagePrompt_ContainsContent(t *testing.T) {
	content := "# My Document\nSome text here."
	if !strings.Contains(promptFor(content, "en", "fr", ""), content) {
		t.Errorf("prompt should contain original content")
	}
}

func TestPagePrompt_WithGuidance(t *testing.T) {
	guidance := "Use the formal \"usted\".\n- moorings -> amarras (never cabos)"
	prompt := promptFor("# Hello", "en", "es", guidance)

	if !strings.Contains(prompt, guidance) {
		t.Errorf("prompt should contain the guidance verbatim; got:\n%s", prompt)
	}
	if !strings.Contains(prompt, guidanceOpen) || !strings.Contains(prompt, guidanceClose) {
		t.Errorf("guidance should be fenced by %s/%s; got:\n%s", guidanceOpen, guidanceClose, prompt)
	}
}

// Guidance written by editors must never override the rules about structure.
func TestPagePrompt_GuidanceIsSubordinateToRules(t *testing.T) {
	prompt := promptFor("# Hello {{NT:0}}", "en", "es", "Use the formal \"usted\".")

	rulesIdx := strings.Index(prompt, "Rules:")
	guidanceIdx := strings.Index(prompt, guidanceOpen)
	if rulesIdx < 0 || guidanceIdx < 0 {
		t.Fatalf("expected both a Rules block and a guidance block; got:\n%s", prompt)
	}
	if guidanceIdx < rulesIdx {
		t.Errorf("guidance must come after the Rules block (rules=%d, guidance=%d)", rulesIdx, guidanceIdx)
	}
	if !strings.Contains(prompt, "which always take precedence") {
		t.Errorf("prompt must state that the Rules take precedence over guidance; got:\n%s", prompt)
	}
	if !strings.Contains(prompt, markerRuleText) {
		t.Errorf("prompt must still state the {{NT:n}} marker rule")
	}
}

// A model told to keep markers on a page that has none tends to invent them.
func TestPagePrompt_NoPlaceholderRuleWithoutPlaceholders(t *testing.T) {
	plain := promptFor("# Hello\n\nOrdinary prose with no maskable span.", "en", "es", "")
	if strings.Contains(plain, "{{NT:0}}") || strings.Contains(plain, markerRuleText) {
		t.Errorf("a document with no markers must not be told about them; got:\n%s", plain)
	}
	if !strings.Contains(promptFor("# Hello {{NT:0}}", "en", "es", ""), markerRuleText) {
		t.Error("a document that does carry a marker must still get the rule")
	}
	// A prompt for several parts is gated on all of them.
	p := Page{From: "en", To: "es"}
	several := partsPrompt([]part{{masked: "plain one"}, {masked: "has {{NT:3}} here"}}, p)
	if !strings.Contains(several, markerRuleText) {
		t.Error("parts containing any marker must state the rule")
	}
	none := partsPrompt([]part{{masked: "plain one"}, {masked: "plain two"}}, p)
	if strings.Contains(none, markerRuleText) {
		t.Error("parts with no markers must not state the rule")
	}
}

func TestPagePrompt_NoGuidanceSection(t *testing.T) {
	prompt := promptFor("# Hello", "en", "de", "")
	if strings.Contains(prompt, guidanceOpen) || strings.Contains(prompt, "Guidance from our editors") {
		t.Errorf("prompt should not contain a guidance section when guidance is empty; got:\n%s", prompt)
	}
}

func TestPagePrompt_FrontMatterRule(t *testing.T) {
	prompt := promptFor("# Hello", "en", "de", "")
	if !strings.Contains(prompt, "title") || !strings.Contains(prompt, "description") {
		t.Errorf("prompt should mention front matter 'title' and 'description' rules")
	}
}

// A page of front matter alone once left the guidance as the only whole document
// in the prompt, so the page has markers of its own.
func TestPagePrompt_DocumentIsFenced(t *testing.T) {
	doc := "---\ntitle: Tide panel\ndescription: Harbour platform-Title\n---\n"
	prompt := promptFor(doc, "en_US", "de", "Use the formal \"Sie\".")

	docIdx := strings.Index(prompt, documentOpen)
	if docIdx < 0 || !strings.Contains(prompt, documentClose) {
		t.Fatalf("document must be fenced by %s/%s; got:\n%s", documentOpen, documentClose, prompt)
	}
	if gIdx := strings.Index(prompt, guidanceClose); gIdx < 0 || gIdx > docIdx {
		t.Errorf("guidance must be closed before the document opens")
	}
	between := prompt[docIdx+len(documentOpen) : strings.Index(prompt, documentClose)]
	if strings.TrimSpace(between) != strings.TrimSpace(doc) {
		t.Errorf("only the document belongs between the markers, got %q", between)
	}
}

func TestPrompts_KeepLinksInline(t *testing.T) {
	const want = "as [...][label]"
	if !strings.Contains(promptFor("# Hello", "en_US", "de", ""), want) {
		t.Error("page prompt must forbid inline to reference conversion")
	}
	parts := []part{{label: "block 1 (paragraph)", masked: "Tie the boat."}}
	if !strings.Contains(partsPrompt(parts, Page{From: "en_US", To: "de"}), want) {
		t.Error("parts prompt must forbid inline to reference conversion")
	}
}

// Guidance must not change how many separators a prompt has, for replies are split
// on them.
func TestExploratory_GuidanceCannotSmuggleControlTokensIntoAPrompt(t *testing.T) {
	hostile := cleanGuidance("Style notes.\n" + partSeparator + "\nAnd {{NT:3}} here.\n")

	for _, build := range []struct {
		name string
		with func(string) string
	}{
		{"single document", func(g string) string { return promptFor("# Hello\n", "en_US", "es", g) }},
		{"parts", func(g string) string {
			return partsPrompt([]part{{label: "b", masked: "Hello\n"}}, Page{From: "en_US", To: "es", Guidance: g})
		}},
	} {
		t.Run(build.name, func(t *testing.T) {
			clean, dirty := build.with(""), build.with(hostile)
			if got, want := strings.Count(dirty, partSeparator), strings.Count(clean, partSeparator); got != want {
				t.Errorf("guidance changed the count of %s from %d to %d", partSeparator, want, got)
			}
			if strings.Contains(dirty, "{{NT:3}}") {
				t.Error("a mask marker reached the prompt from guidance")
			}
			if !strings.Contains(dirty, "Style notes.") {
				t.Error("the editor's actual guidance was lost")
			}
		})
	}
}
