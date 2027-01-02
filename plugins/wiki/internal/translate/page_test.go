package translate

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
)

// scripted is a model that answers each prompt with reply(prompt) and keeps the
// prompts it was sent.
type scripted struct {
	reply func(prompt string) string
	mu    sync.Mutex
	sent  []string
}

func newScripted(reply func(string) string) *scripted { return &scripted{reply: reply} }

// always is a model that gives the same answer to every prompt.
func always(reply string) *scripted {
	return newScripted(func(string) string { return reply })
}

func (s *scripted) Ask(_ context.Context, prompt string) (string, error) {
	s.mu.Lock()
	s.sent = append(s.sent, prompt)
	s.mu.Unlock()
	return s.reply(prompt), nil
}

func (s *scripted) prompts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.sent...)
}

// translatePage translates a whole page.
func translatePage(m Model, source, to, guidance string) (Result, error) {
	return Translate(context.Background(), m, Page{Source: source, From: "en_US", To: to, Guidance: guidance})
}

func TestStripFence_NoFence(t *testing.T) {
	input := "# Hallo\nEin Text."
	if got := stripFence(input); got != input {
		t.Errorf("expected %q unchanged, got %q", input, got)
	}
}

func TestStripFence_MarkdownFence(t *testing.T) {
	input := "```markdown\n# Hallo\nEin Text.\n```"
	want := "# Hallo\nEin Text."
	if got := stripFence(input); got != want {
		t.Errorf("expected %q, got %q", want, got)
	}
}

func TestStripFence_MdFence(t *testing.T) {
	if got := stripFence("```md\n# Hallo\n```"); got != "# Hallo" {
		t.Errorf("expected %q, got %q", "# Hallo", got)
	}
}

func TestStripFence_PlainFence(t *testing.T) {
	if got := stripFence("```\n# Hallo\n```"); got != "# Hallo" {
		t.Errorf("expected %q, got %q", "# Hallo", got)
	}
}

func TestRepairMarkdown_DetachesGluedRefDef(t *testing.T) {
	in := "Some paragraph text\n[image1]: <data:image/png;base64,AAAA>\n[image2]: <data:image/png;base64,BBBB>\n"
	want := "Some paragraph text\n\n[image1]: <data:image/png;base64,AAAA>\n[image2]: <data:image/png;base64,BBBB>\n"
	if got := repairMarkdown(in); got != want {
		t.Errorf("got:\n%q\nwant:\n%q", got, want)
	}
}

func TestRepairMarkdown_LeavesDetachedRefDef(t *testing.T) {
	in := "Some paragraph text\n\n[image1]: <data:image/png;base64,AAAA>\n"
	if got := repairMarkdown(in); got != in {
		t.Errorf("content changed unexpectedly:\n%q", got)
	}
}

func TestRepairMarkdown_SkipsCodeFences(t *testing.T) {
	in := "```\nnot a paragraph\n[image1]: <data:foo>\n* item  \n* item2\n```\n"
	if got := repairMarkdown(in); got != in {
		t.Errorf("fenced content was modified:\n%q", got)
	}
}

func TestRepairMarkdown_StripsTerminalListHardBreaks(t *testing.T) {
	in := "* Tideline Buoy One  \n* Quay Lamp S360  \n* Harbour Bell P250  \n\nAfter list.\n"
	want := "* Tideline Buoy One\n* Quay Lamp S360\n* Harbour Bell P250\n\nAfter list.\n"
	if got := repairMarkdown(in); got != want {
		t.Errorf("got:\n%q\nwant:\n%q", got, want)
	}
}

// A break followed by more of the same item is meant.
func TestRepairMarkdown_KeepsIntraItemHardBreak(t *testing.T) {
	in := "* First line of item  \n  continuation of the same item\n"
	if got := repairMarkdown(in); got != in {
		t.Errorf("intra-item hard break was stripped:\n%q", got)
	}
}

// Damaged bold is not something to rewrite by guessing.
func TestRepairMarkdown_LeavesEmphasisDamage(t *testing.T) {
	cases := []struct{ name, in string }{
		{"escaped bold", `> \*\* ADVERTENCIA (Instalación):\*\* texto`},
		{"space after opener", "> ** PRECAUCIÓN (Vista inesperada):** texto"},
		{"unbalanced", "> **ADVERTENCIA sin cierre: texto"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := repairMarkdown(tc.in); got != tc.in {
				t.Errorf("emphasis damage must not be rewritten, got:\n%q", got)
			}
		})
	}
}

func TestRepairMarkdown_CleanContentUntouched(t *testing.T) {
	in := "## Heading\n\nA paragraph with **bold** and *italic*.\n\n* item one\n* item two\n\n[image1]: <data:image/png;base64,AAAA>\n"
	if got := repairMarkdown(in); got != in {
		t.Errorf("clean content changed:\n%q", got)
	}
}

func TestRegression_RepairsAreUnchanged(t *testing.T) {
	out := repairMarkdown("A paragraph.\n[image1]: data:image/png;base64,AAAA\n")
	if !strings.Contains(out, "A paragraph.\n\n[image1]:") {
		t.Errorf("a glued reference definition should be detached:\n%q", out)
	}
	out = repairMarkdown("- first item  \n- second item\n")
	if strings.Contains(out, "item  \n") {
		t.Errorf("a terminal hard break should be stripped from a list item:\n%q", out)
	}
	fenced := "```\n- item  \n[x]: y\n```\n"
	if out := repairMarkdown(fenced); out != fenced {
		t.Errorf("fenced code must never be touched:\n got %q\nwant %q", out, fenced)
	}
}

// A reply with a marker of the prompt in it is orders, not content.
func TestCheckPromptEcho(t *testing.T) {
	for _, marker := range framing {
		if err := checkPromptEcho("Text\n" + marker + "\nMore\n"); err == nil {
			t.Errorf("a translation containing %s must be refused", marker)
		}
	}
	if err := checkPromptEcho("# Überschrift\n\nGanz normaler Text.\n"); err != nil {
		t.Errorf("a clean translation must pass, got %v", err)
	}
}

func TestTranslate_Success(t *testing.T) {
	translated := "# Hallo\nDas ist ein Test."
	got, err := translatePage(always(translated), "# Hello\nThis is a test.", "de", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Text != translated {
		t.Errorf("expected %q, got %q", translated, got.Text)
	}
}

func TestTranslate_PreservesTrailingNewline(t *testing.T) {
	got, err := translatePage(always("# Hallo"), "# Hello\n", "de", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasSuffix(got.Text, "\n") {
		t.Errorf("expected trailing newline preserved; got %q", got.Text)
	}
}

func TestTranslate_EmptyContent(t *testing.T) {
	// A blank page asks nobody, so no model is needed.
	got, err := translatePage(nil, "  ", "de", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.TrimSpace(got.Text) != "" {
		t.Errorf("expected empty/whitespace result, got %q", got.Text)
	}
}

// translateWithoutModel is the error of translating with no model. A panic is
// reported as a failure so that the other tests still run.
func translateWithoutModel(t *testing.T, source string) (err error) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("a nil model must give an error, not a panic: %v", r)
			err = errors.New("panic")
		}
	}()
	_, err = translatePage(nil, source, "de", "")
	return err
}

func TestTranslate_NilModel(t *testing.T) {
	if err := translateWithoutModel(t, "# Hello"); err == nil {
		t.Fatal("expected error for nil model")
	}
}

// failing is a model that cannot be reached.
var failing = ModelFunc(func(context.Context, string) (string, error) {
	return "", errors.New("model unavailable")
})

func TestTranslate_ModelError(t *testing.T) {
	if _, err := translatePage(failing, "# Hello", "de", ""); err == nil {
		t.Fatal("expected the error of the model")
	}
}

func TestTranslate_WithGuidance(t *testing.T) {
	m := always("# Boot\nEin Text.")
	guidance := "Use formal register.\n\n- boat -> Boot (never Schiff)"
	if _, err := translatePage(m, "# Boat\nA text.", "de", guidance); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	prompt := m.prompts()[0]
	if !strings.Contains(prompt, "boat -> Boot (never Schiff)") {
		t.Errorf("guidance not in prompt; prompt was:\n%s", prompt)
	}
	if !strings.Contains(prompt, guidanceOpen) {
		t.Errorf("guidance not fenced in prompt; prompt was:\n%s", prompt)
	}
}

func TestTranslate_ReturnsTheTranslatedFile(t *testing.T) {
	translated := "# Hallo\nDas ist ein Test.\n"
	got, err := translatePage(always(translated), "# Hello\nThis is a test.\n", "de", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Text != translated {
		t.Errorf("expected %q, got %q", translated, got.Text)
	}
}

const repairSource = "---\ntitle: Berth Handling\n---\n\n# Berth Handling\n\nTie the boat.\n\nClose the gate.\n"

func TestTranslate_RetriesDamagedTranslation(t *testing.T) {
	var calls int
	m := newScripted(func(string) string {
		calls++
		if calls == 1 {
			return "---\ntitle: Manejo\n---\n\n# Manejo\n\nAmarre el barco.\n" // a block short
		}
		return "---\ntitle: Manejo\n---\n\n# Manejo\n\nAmarre el barco.\n\nCierre el portón.\n"
	})
	got, err := translatePage(m, repairSource, "es", "")
	if err != nil {
		t.Fatalf("expected the retry to succeed, got %v", err)
	}
	if !strings.Contains(got.Text, "Cierre el portón") {
		t.Errorf("the repaired translation should have been returned:\n%s", got.Text)
	}
	if calls < 2 {
		t.Errorf("expected a retry, got %d call(s)", calls)
	}
}

// When every reply is damaged there is no page to write, only an error.
func TestTranslate_RefusesDamagedTranslation(t *testing.T) {
	m := always("---\ntitle: Manejo\n---\n\n# Manejo\n\nAmarre el barco.\n") // always a block short
	got, err := translatePage(m, repairSource, "es", "")
	if err == nil {
		t.Fatalf("expected the page to be refused, got %+v", got)
	}
	if !strings.Contains(err.Error(), "is not written") {
		t.Errorf("the error should say the page is not written, got %v", err)
	}
	if got.Text != "" {
		t.Errorf("an error must not come with a page, got %q", got.Text)
	}
}

// A postal address is right to stay as it is, so it cannot cost the page.
const addressSource = "---\ntitle: Contact\n---\n\n# Contact\n\nCall the office first.\n\n12 Lantern Wharf Road, Suite 200, Northport\n"

func TestTranslate_WritesAPageWhoseOnlyFaultIsAnUntranslatedBlock(t *testing.T) {
	calls := 0
	m := newScripted(func(string) string {
		calls++
		return "---\ntitle: Contacto\n---\n\n# Contacto\n\nLlame a la oficina primero.\n\n12 Lantern Wharf Road, Suite 200, Northport\n"
	})
	got, err := translatePage(m, addressSource, "es", "")
	if err != nil {
		t.Fatalf("an untranslated block must not fail the page, got %v", err)
	}
	if !strings.Contains(got.Text, "Llame a la oficina") {
		t.Errorf("the translation should have been returned:\n%s", got.Text)
	}
	if !strings.Contains(got.Text, "12 Lantern Wharf Road") {
		t.Errorf("the address should have been carried through:\n%s", got.Text)
	}
	if calls < 2 {
		t.Errorf("expected a retry before giving up on the block, got %d call(s)", calls)
	}
	if len(Damaging(got.Issues)) != 0 {
		t.Errorf("nothing was lost, so nothing is damaging: %v", got.Issues)
	}
	found := false
	for _, issue := range got.Issues {
		if issue.Kind == Untranslated && strings.Contains(issue.Target, "12 Lantern Wharf Road") {
			found = true
		}
	}
	if !found {
		t.Errorf("the untranslated address must be reported for review, got %v", got.Issues)
	}
}

// A model stands by added emphasis, so it is asked only once more about it.
func TestEmphasisOnlyComplaintsGetOneRetry(t *testing.T) {
	m := always("---\ntitle: Manejo\n---\n\n# Manejo\n\nAgregue entradas a la *bitácora* y abra la *grúa*.\n")
	const source = "---\ntitle: Handling\n---\n\n# Handling\n\nAdd entries to the logbook and open the crane.\n"

	got, err := translatePage(m, source, "es", "")
	if err != nil {
		t.Fatalf("added emphasis must not fail the page, got %v", err)
	}
	if n := len(m.prompts()); n != 2 {
		t.Errorf("emphasis-only complaints get one retry (2 calls), got %d", n)
	}
	if issueKinds(got.Issues)[Emphasis] == 0 {
		t.Errorf("the added emphasis must still be raised for review, got %v", got.Issues)
	}
}

// A well-formed reply is the page.
func TestRegression_WholeDocumentTranslationIsUnchanged(t *testing.T) {
	source := "---\ntitle: Berth Handling\nweight: 3\n---\n\n# Berth Handling\n\nTie the boat.\n"
	reply := "---\ntitle: Manejo de atraques\nweight: 3\n---\n\n# Manejo de atraques\n\nAmarre el barco.\n"

	got, err := translatePage(always(reply), source, "es", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Text != reply {
		t.Errorf("a well-formed reply must be written as-is:\n got %q\nwant %q", got.Text, reply)
	}
}

func TestRegression_DocumentWithoutFrontMatterPassesThrough(t *testing.T) {
	reply := "# Encabezado\n\nTexto del cuerpo.\n"
	got, err := translatePage(always(reply), "# Heading\n\nBody text.\n", "es", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Text != reply {
		t.Errorf("got %q, want %q", got.Text, reply)
	}
}

func TestRegression_TrailingNewlineHandlingIsUnchanged(t *testing.T) {
	cases := []struct{ name, source, reply, want string }{
		{"source ends with newline", "# Hello\n", "# Hola", "# Hola\n"},
		{"source has none", "# Hello", "# Hola\n\n", "# Hola"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := translatePage(always(tc.reply), tc.source, "de", "")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.Text != tc.want {
				t.Errorf("got %q, want %q", got.Text, tc.want)
			}
		})
	}
}

func TestRegression_EmptyContentAndModelErrorsAreUnchanged(t *testing.T) {
	if got, err := translatePage(nil, "   \n", "es", ""); err != nil || got.Text != "   \n" {
		t.Errorf("blank content should short-circuit before the model, got %q, %v", got.Text, err)
	}
	if err := translateWithoutModel(t, "# Hello\n"); err == nil {
		t.Error("a nil model must be an error")
	}
	if _, err := translatePage(failing, "# Hello\n", "es", ""); err == nil {
		t.Error("a failure of the model must be an error, not a silently empty translation")
	}
}
