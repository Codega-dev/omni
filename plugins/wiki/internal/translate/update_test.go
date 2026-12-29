package translate

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// updatePage updates a translation from base, without the fall back to a whole
// translation.
func updatePage(m Model, base Base, source, guidance string) (Result, error) {
	p := Page{Source: source, From: "en_US", To: "es", Guidance: cleanGuidance(guidance), Base: base}
	return update(context.Background(), m, p, ParseRules(p.Guidance, p.To))
}

// partsOf are the "TRANSLATE THIS" texts of a prompt for parts, in order.
func partsOf(prompt string) []string {
	var out []string
	for _, section := range strings.Split(prompt, "\n--- Part ")[1:] {
		i := strings.Index(section, "TRANSLATE THIS")
		if i < 0 {
			continue
		}
		body := section[i:]
		if j := strings.Index(body, ":\n"); j >= 0 {
			body = body[j+2:]
		}
		body = strings.SplitN(body, partSeparator, 2)[0]
		out = append(out, strings.TrimSpace(body))
	}
	return out
}

// lineOf is the number of the first line of text that holds sub, from 1.
func lineOf(text, sub string) int {
	return 1 + strings.Count(text[:max(strings.Index(text, sub), 0)], "\n")
}

// bodyOf is a document without its front matter.
func bodyOf(doc string) string {
	_, body := SplitMatter(doc)
	return body
}

// mustNotAsk is a model that no test case should reach.
func mustNotAsk(t *testing.T, why string) *scripted {
	return newScripted(func(string) string {
		t.Error(why)
		return ""
	})
}

const baseEnglish = `---
title: Berth Handling
description: Mooring boats
weight: 3
owner: quay@example.com
---

# Berth Handling

Tie the boat to the cleat.

Close the gate gently.

| Tide | Time |
| --- | --- |
| High | 5 pm |
`

const baseSpanish = `---
title: Manejo de atraques
description: Amarre de barcos
weight: 3
owner: quay@example.com
---

# Manejo de atraques

Amarre el barco a la cornamusa.

Cierre el portón con cuidado.

| Marea | Hora |
| --- | --- |
| Alta | 5 pm |
`

var harbourBase = Base{Source: baseEnglish, Translation: baseSpanish}

// latched is baseEnglish with one paragraph edited.
var latched = strings.Replace(baseEnglish,
	"Close the gate gently.",
	"Close the gate gently and confirm the latch clicks.", 1)

const latchedSpanish = "Cierre el portón con cuidado y confirme que el pestillo encaje."

func TestUpdate_TranslatesOnlyTheChangedBlock(t *testing.T) {
	m := always(latchedSpanish)
	got, err := updatePage(m, harbourBase, latched, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got.Issues) != 0 {
		t.Errorf("unexpected issues: %v", got.Issues)
	}

	prompts := m.prompts()
	if len(prompts) != 1 {
		t.Fatalf("expected exactly one call, got %d", len(prompts))
	}
	parts := partsOf(prompts[0])
	if len(parts) != 1 || !strings.Contains(parts[0], "confirm the latch clicks") {
		t.Errorf("expected only the edited paragraph to be sent, got %#v", parts)
	}

	if !strings.Contains(got.Text, "confirme que el pestillo encaje") {
		t.Errorf("new translation missing:\n%s", got.Text)
	}
	for _, untouched := range []string{
		"# Manejo de atraques",
		"Amarre el barco a la cornamusa.",
		"| Marea | Hora |",
		"| Alta | 5 pm |",
	} {
		if !strings.Contains(got.Text, untouched) {
			t.Errorf("unchanged block %q was not carried over:\n%s", untouched, got.Text)
		}
	}
	if strings.Contains(got.Text, "Cierre el portón con cuidado.\n") {
		t.Errorf("the superseded translation is still present:\n%s", got.Text)
	}
}

func TestUpdate_SendsSurroundingBlocksAsContext(t *testing.T) {
	edited := strings.Replace(baseEnglish, "Tie the boat to the cleat.", "Tie the boat to the iron cleat.", 1)
	m := always("Amarre el barco a la cornamusa de hierro.")
	if _, err := updatePage(m, harbourBase, edited, ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	prompt := m.prompts()[0]
	if !strings.Contains(prompt, "# Manejo de atraques") {
		t.Errorf("the preceding block's existing translation should be offered as context:\n%s", prompt)
	}
	if !strings.Contains(prompt, "Cierre el portón con cuidado.") {
		t.Errorf("the following block's existing translation should be offered as context:\n%s", prompt)
	}
	if !strings.Contains(prompt, "do not output") {
		t.Errorf("context must be marked as not-for-output:\n%s", prompt)
	}
}

func TestUpdate_CarriesFrontMatterOverAndTranslatesChangedValues(t *testing.T) {
	edited := strings.Replace(baseEnglish, "title: Berth Handling", "title: Berth And Fender Handling", 1)
	m := always("Manejo de atraques y defensas")
	got, err := updatePage(m, harbourBase, edited, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	parts := partsOf(m.prompts()[0])
	if len(parts) != 1 || parts[0] != "Berth And Fender Handling" {
		t.Errorf("only the changed title should be sent, got %#v", parts)
	}
	if !strings.Contains(got.Text, "title: Manejo de atraques y defensas") {
		t.Errorf("new title missing:\n%s", got.Text)
	}
	if !strings.Contains(got.Text, "description: Amarre de barcos") {
		t.Errorf("unchanged description should be carried over untouched:\n%s", got.Text)
	}
	if !strings.Contains(got.Text, "owner: quay@example.com") || !strings.Contains(got.Text, "weight: 3") {
		t.Errorf("non-translatable front matter must come from the new source:\n%s", got.Text)
	}
}

func TestUpdate_NoChangesMakesNoCall(t *testing.T) {
	m := mustNotAsk(t, "the model must not be called when nothing changed")
	got, err := updatePage(m, harbourBase, baseEnglish, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Text != baseSpanish {
		t.Errorf("an unchanged source should reproduce the translation exactly:\ngot:\n%s\nwant:\n%s", got.Text, baseSpanish)
	}
	if len(m.prompts()) != 0 {
		t.Errorf("expected no calls, got %d", len(m.prompts()))
	}
}

func TestUpdate_RemovedBlockDropsItsTranslation(t *testing.T) {
	edited := strings.Replace(baseEnglish, "Close the gate gently.\n\n", "", 1)
	m := mustNotAsk(t, "a pure deletion needs no call")
	got, err := updatePage(m, harbourBase, edited, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(got.Text, "Cierre el portón") {
		t.Errorf("the deleted block's translation should be gone:\n%s", got.Text)
	}
	if !strings.Contains(got.Text, "Amarre el barco") {
		t.Errorf("surviving blocks should remain:\n%s", got.Text)
	}
}

// A translation that merged two paragraphs corresponds to no block for block.
func TestUpdate_FallsBackWhenBaseIsUnaligned(t *testing.T) {
	merged := strings.Replace(baseSpanish,
		"Amarre el barco a la cornamusa.\n\nCierre el portón con cuidado.",
		"Amarre el barco a la cornamusa. Cierre el portón con cuidado.", 1)
	base := Base{Source: baseEnglish, Translation: merged}

	_, err := updatePage(always("irrelevant"), base, baseEnglish+"\nNew paragraph.\n", "")
	if !errors.Is(err, errWhole) {
		t.Fatalf("expected errWhole, got %v", err)
	}
}

func TestUpdate_FallsBackWhenMostOfThePageChanged(t *testing.T) {
	rewritten := `---
title: Berth Handling
description: Mooring boats
weight: 3
owner: quay@example.com
---

# Entirely New Heading

A completely different opening paragraph.

Another new paragraph.

A third new paragraph.
`
	_, err := updatePage(always("irrelevant"), harbourBase, rewritten, "")
	if !errors.Is(err, errWhole) {
		t.Fatalf("expected errWhole, got %v", err)
	}
}

func TestUpdate_FallsBackWhenNeverTranslated(t *testing.T) {
	_, err := updatePage(always("irrelevant"), Base{Source: baseEnglish}, baseEnglish, "")
	if !errors.Is(err, errWhole) {
		t.Fatalf("expected errWhole, got %v", err)
	}
}

// keptInSource checks that the edited paragraph is left in English with one issue
// on its line.
func keptInSource(t *testing.T, got Result) {
	t.Helper()
	const english = "Close the gate gently and confirm the latch clicks."
	if !strings.Contains(got.Text, english) {
		t.Errorf("expected the source text as the visible fallback:\n%s", got.Text)
	}
	if len(got.Issues) != 1 || got.Issues[0].Kind != Untranslated || got.Issues[0].Line != lineOf(got.Text, english) {
		t.Errorf("expected one issue naming the block, got %v", got.Issues)
	}
}

// A reply that copies the context in would put a second heading into the page.
func TestUpdate_RetriesThenKeepsSourceWhenStructureIsWrong(t *testing.T) {
	m := always("# Un encabezado extra\n\n" + latchedSpanish)
	got, err := updatePage(m, harbourBase, latched, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := len(m.prompts()); n != 2 {
		t.Errorf("expected one retry, got %d call(s)", n)
	}
	if strings.Contains(got.Text, "Un encabezado extra") {
		t.Errorf("the malformed part must not be spliced in:\n%s", got.Text)
	}
	keptInSource(t, got)
}

// A marker line and one paragraph are still one paragraph, so the structure check
// alone would let the echoed guidance into the page.
func TestUpdate_RefusesPartEchoingGuidanceMarker(t *testing.T) {
	for name, reply := range map[string]string{
		"marker alone":      guidanceClose + "\n" + latchedSpanish,
		"guidance + marker": "Añada aquí los términos.\n" + guidanceClose + "\n" + latchedSpanish,
		"document marker":   documentOpen + "\n" + latchedSpanish,
	} {
		t.Run(name, func(t *testing.T) {
			m := always(reply)
			got, err := updatePage(m, harbourBase, latched, "Use usted.")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if n := len(m.prompts()); n != 2 {
				t.Errorf("expected one retry, got %d call(s)", n)
			}
			for _, marker := range framing {
				if strings.Contains(got.Text, marker) {
					t.Errorf("framing marker %s was spliced into the page:\n%s", marker, got.Text)
				}
			}
			if strings.Contains(got.Text, "Añada aquí") {
				t.Errorf("echoed guidance was spliced into the page:\n%s", got.Text)
			}
			keptInSource(t, got)
		})
	}
}

// The front matter of an update is the new source's, whatever the model says.
func TestInvariant_UpdateKeepsSourceFrontMatter(t *testing.T) {
	edited := strings.Replace(baseEnglish, "Close the gate gently.", "Close the gate firmly.", 1)
	m := always("---\ntitulo: Pirata\npeso: 99\n---\n\nCierre el portón con firmeza.")
	got, err := updatePage(m, harbourBase, edited, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	fm, _ := SplitMatter(got.Text)
	want := "---\ntitle: Manejo de atraques\ndescription: Amarre de barcos\nweight: 3\nowner: quay@example.com\n---\n"
	if fm != want {
		t.Errorf("front matter = %q, want %q", fm, want)
	}
}

// A page with a history is updated by parts and one without is translated whole.
func TestTranslate_UpdatesOrTranslatesWholeByHistory(t *testing.T) {
	m := newScripted(func(prompt string) string {
		if strings.Contains(prompt, "TRANSLATE THIS") {
			return "Cierre el portón con firmeza."
		}
		return "# Página nueva\n\nContenido nuevo.\n"
	})
	edited := strings.Replace(baseEnglish, "Close the gate gently.", "Close the gate firmly.", 1)

	got, err := Translate(context.Background(), m, Page{Source: edited, From: "en_US", To: "es", Base: harbourBase})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if !strings.Contains(got.Text, "Cierre el portón con firmeza.") {
		t.Errorf("edited block was not updated:\n%s", got.Text)
	}
	if !strings.Contains(got.Text, "Amarre el barco a la cornamusa.") {
		t.Errorf("untouched block lost its existing translation:\n%s", got.Text)
	}

	fresh, err := translatePage(m, "# A New Page\n\nNew content.\n", "es", "")
	if err != nil {
		t.Fatalf("whole: %v", err)
	}
	if !strings.Contains(fresh.Text, "Página nueva") {
		t.Errorf("new page was not translated:\n%s", fresh.Text)
	}
}

// An update that turns an inline image into a definition stuck to its use passes
// the check of the part, and only the check of the whole page sees that the
// address is gone.
func TestUpdateRefusesDamagedUpdate(t *testing.T) {
	const dataURI = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUg=="
	baseSrc := "---\ntitle: Notice\n---\n\n# Notice\n\nTie the boat.\n\n![Diagram](" + dataURI + ")\n"
	baseTrans := "---\ntitle: Hinweis\n---\n\n# Hinweis\n\nMachen Sie das Boot fest.\n\n![Diagramm](" + dataURI + ")\n"
	newSrc := "---\ntitle: Notice\n---\n\n# Notice\n\nTie the boat.\n\n![Diagram updated](" + dataURI + ")\n"
	const reply = "![Diagramm aktualisiert][image1] [image1]: <{{NT:0}}>"
	base := Base{Source: baseSrc, Translation: baseTrans}
	page := Page{Source: newSrc, From: "en_US", To: "de", Base: base}

	_, err := update(context.Background(), always(reply), page, Rules{Lang: "de"})
	if err == nil {
		t.Fatal("a damaged update must be refused, got nil error")
	}
	if !strings.Contains(err.Error(), "image address") {
		t.Errorf("the refusal should carry the damaging image findings, got %v", err)
	}
	got, err := Translate(context.Background(), always(reply), page)
	if err == nil || got.Text != "" {
		t.Errorf("no page may come of a refused update, got %q, %v", got.Text, err)
	}
}

func TestTranslate_UpdateFallsBackToAWholeTranslation(t *testing.T) {
	// The reply keeps every block, so that only the fall back is tested.
	m := always("---\ntitle: Manejo de atraques\n---\n\n# Manejo de atraques\n\nTodo nuevo.\n\n" +
		"Cierre el portón con suavidad.\n\n| Marea | Hora |\n| --- | --- |\n| Alta | 5 pm |\n")
	// A translation with another number of blocks cannot be lined up.
	base := Base{Source: baseEnglish, Translation: "---\ntitle: X\n---\n\nUn solo bloque.\n"}

	got, err := Translate(context.Background(), m, Page{Source: baseEnglish, From: "en_US", To: "es", Base: base})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(got.Text, "Todo nuevo.") {
		t.Errorf("expected the whole-page translation:\n%s", got.Text)
	}
	if !strings.Contains(got.Text, "weight: 3") {
		t.Errorf("front matter should still come from the source:\n%s", got.Text)
	}
}

// Whatever comes back, the page has one block for each of the source's, the
// source's front matter and nothing of the prompt.
func TestExploratory_UpdateSurvivesAnyReply(t *testing.T) {
	edited := strings.Replace(baseEnglish, "Close the gate gently.", "Close the gate firmly.", 1)
	_, wantBlocks := SplitBlocks(bodyOf(edited))

	replies := map[string]string{
		"empty":                  "",
		"whitespace":             "   \n\n  \n",
		"extra delimiters":       "Uno" + partSeparator + "Dos" + partSeparator + "Tres",
		"delimiter only":         partSeparator,
		"echoes the prompt":      "Rules:\n- Output ONLY the translated part\nTRANSLATE THIS:\nCierre el portón con firmeza.",
		"copies the context in":  "# Manejo de atraques\n\nCierre el portón con firmeza.",
		"fenced wrapper":         "```markdown\nCierre el portón con firmeza.\n```",
		"invents front matter":   "---\ntitle: Pirata\n---\n\nCierre el portón con firmeza.",
		"renumbered placeholder": "Cierre el portón {{NT:9}} con firmeza.",
		"invented placeholder":   "Cierre {{NT:0}} el portón con firmeza.",
		"a whole other document": strings.Repeat("Un párrafo inventado.\n\n", 40),
		"single space":           " ",
		"null-ish bytes":         "Cierre el port\x00ón con firmeza.",
		"very long line":         strings.Repeat("palabra ", 5000),
		"markdown table instead": "| A | B |\n| --- | --- |\n| 1 | 2 |",
		"json instead":           `{"translation": "Cierre el portón con firmeza."}`,
	}

	for name, reply := range replies {
		t.Run(name, func(t *testing.T) {
			got, err := updatePage(always(reply), harbourBase, edited, "")
			if err != nil {
				if got.Text != "" {
					t.Errorf("an error must not come with a document: %q", got.Text)
				}
				return
			}
			fm, body := SplitMatter(got.Text)
			if fm != "---\ntitle: Manejo de atraques\ndescription: Amarre de barcos\nweight: 3\nowner: quay@example.com\n---\n" {
				t.Errorf("front matter was not the source's:\n%q", fm)
			}
			_, blocks := SplitBlocks(body)
			if len(blocks) != len(wantBlocks) {
				t.Errorf("block count changed: got %d, want %d\n%s", len(blocks), len(wantBlocks), got.Text)
			}
			if strings.Contains(got.Text, partSeparator) {
				t.Errorf("a part delimiter reached the file:\n%s", got.Text)
			}
			if strings.Contains(got.Text, "TRANSLATE THIS") || strings.Contains(got.Text, "CONTEXT -") {
				t.Errorf("prompt scaffolding reached the file:\n%s", got.Text)
			}
			if !strings.Contains(got.Text, "Amarre el barco a la cornamusa.") {
				t.Errorf("an untouched block lost its translation:\n%s", got.Text)
			}
		})
	}
}

// A block that is all code has nothing to ask a model about.
func TestExploratory_ChangedCodeFenceCostsNoCall(t *testing.T) {
	base := "---\ntitle: T\n---\n\n# T\n\n```go\nold()\n```\n\nTail text here.\n"
	next := strings.Replace(base, "old()", "brandNew()", 1)
	trans := "---\ntitle: T\n---\n\n# T\n\n```go\nold()\n```\n\nTexto final aquí.\n"

	m := mustNotAsk(t, "a block with no prose in it must not be sent to the model")
	got, err := updatePage(m, Base{Source: base, Translation: trans}, next, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(m.prompts()) != 0 {
		t.Errorf("expected no calls, got %d", len(m.prompts()))
	}
	if !strings.Contains(got.Text, "brandNew()") {
		t.Errorf("the new code must be carried through:\n%s", got.Text)
	}
	if strings.Contains(got.Text, "old()") {
		t.Errorf("the superseded code is still there:\n%s", got.Text)
	}
	if !strings.Contains(got.Text, "Texto final aquí.") {
		t.Errorf("the untouched prose lost its translation:\n%s", got.Text)
	}
	if len(got.Issues) != 0 {
		t.Errorf("carrying a code fence through is not worth an issue: %v", got.Issues)
	}
}

// A block with words in it that is skipped would stay in English with nothing
// reported.
func TestExploratory_OnlyBlocksWithNoProseAtAllAreSkipped(t *testing.T) {
	cases := []struct {
		name, block string
		wantSent    bool
	}{
		{"link text is prose", "[Read the setup guide](https://example.com/x)", true},
		{"image alt text is prose", "![A boat at the quay under the crane](/images/a.png)", true},
		{"prose around inline code", "Run `make build` before starting the pump.", true},
		{"bare image", "![](/images/a.png)", false},
		{"code fence", "```go" + "\nfunc F() {}\n" + "```", false},
		{"bare url", "https://example.com/a", false},
		{"reference definition", "[image1]: /images/a.png", false},
		{"icon element only", `<span class="material-icons">edit</span>`, false},
		{"numbers and punctuation", "| 1 | 2 |\n| --- | --- |\n| 3 | 4 |", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := "---\ntitle: T\n---\n\nLead paragraph here.\n\nOriginal block.\n\nTail paragraph here.\n"
			trans := "---\ntitle: T\n---\n\nPárrafo inicial.\n\nBloque original.\n\nPárrafo final.\n"
			next := strings.Replace(base, "Original block.", tc.block, 1)

			var sent int
			m := newScripted(func(prompt string) string {
				sent += len(partsOf(prompt))
				return "Traducción."
			})
			got, err := updatePage(m, Base{Source: base, Translation: trans}, next, "")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if (sent > 0) != tc.wantSent {
				t.Errorf("sent %d part(s), wanted any = %v", sent, tc.wantSent)
			}
			if !tc.wantSent {
				first := strings.SplitN(tc.block, "\n", 2)[0]
				if !strings.Contains(got.Text, first) {
					t.Errorf("a skipped block must be carried through verbatim:\n%s", got.Text)
				}
			}
			if _, blocks := SplitBlocks(bodyOf(got.Text)); len(blocks) != 3 {
				t.Errorf("expected 3 blocks, got %d:\n%s", len(blocks), got.Text)
			}
		})
	}
}

// Many equal blocks are the worst case for a diff by longest common subsequence.
func TestExploratory_IdenticalBlocksDoNotScrambleTheSplice(t *testing.T) {
	base := "---\ntitle: T\n---\n\n" + strings.Repeat("The same paragraph.\n\n", 50)
	trans := "---\ntitle: T\n---\n\n" + strings.Repeat("El mismo párrafo.\n\n", 50)
	next := strings.Replace(base, "The same paragraph.", "A different paragraph.", 1)

	got, err := updatePage(always("Un párrafo diferente."), Base{Source: base, Translation: trans}, next, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	_, blocks := SplitBlocks(bodyOf(got.Text))
	if len(blocks) != 50 {
		t.Fatalf("expected 50 blocks, got %d", len(blocks))
	}
	if n := strings.Count(got.Text, "Un párrafo diferente."); n != 1 {
		t.Errorf("the edit should appear exactly once, got %d", n)
	}
	if n := strings.Count(got.Text, "El mismo párrafo."); n != 49 {
		t.Errorf("expected 49 carried-over blocks, got %d", n)
	}
}

// A move is a removal and an addition to a diff, so it costs one part.
func TestExploratory_MovedBlockIsNotMistranslatedIntoPlace(t *testing.T) {
	base := "---\ntitle: T\n---\n\nAlpha here.\n\nBeta here.\n\nGamma here.\n"
	trans := "---\ntitle: T\n---\n\nAlfa aquí.\n\nBeta aquí.\n\nGama aquí.\n"
	next := "---\ntitle: T\n---\n\nGamma here.\n\nAlpha here.\n\nBeta here.\n"

	m := newScripted(func(prompt string) string {
		out := make([]string, len(partsOf(prompt)))
		for i := range out {
			out[i] = "Gama aquí."
		}
		return strings.Join(out, "\n"+partSeparator+"\n")
	})
	got, err := updatePage(m, Base{Source: base, Translation: trans}, next, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	_, blocks := SplitBlocks(bodyOf(got.Text))
	if len(blocks) != 3 {
		t.Fatalf("expected 3 blocks, got %d:\n%s", len(blocks), got.Text)
	}
	for _, english := range []string{"Alpha here.", "Beta here.", "Gamma here."} {
		if strings.Contains(got.Text, english) {
			t.Errorf("%q survived untranslated:\n%s", english, got.Text)
		}
	}
	for _, carried := range []string{"Alfa aquí.", "Beta aquí."} {
		if !strings.Contains(got.Text, carried) {
			t.Errorf("a moved-but-unedited block lost its translation:\n%s", got.Text)
		}
	}
	if n := len(partsOf(m.prompts()[0])); n != 1 {
		t.Errorf("a three-block reorder should re-translate one block, not %d", n)
	}
}
