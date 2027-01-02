package translate

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// issueKinds counts the issues by kind, for tests that care which checks fired.
func issueKinds(issues []Issue) map[Kind]int {
	counts := map[Kind]int{}
	for _, i := range issues {
		counts[i.Kind]++
	}
	return counts
}

// findIssue is the first issue whose message mentions substr.
func findIssue(issues []Issue, substr string) (Issue, bool) {
	for _, i := range issues {
		if strings.Contains(i.Message, substr) {
			return i, true
		}
	}
	return Issue{}, false
}

var spanishOnly = Rules{Lang: "es"}

func TestCheck_CleanTranslationHasNoIssues(t *testing.T) {
	source := "---\ntitle: Moorings\n---\n\n# Mooring Handling\n\nStow the moorings in the locker.\n\n- Open the gate\n- Close it gently\n"
	translated := "---\ntitle: Amarras\n---\n\n# Manejo de amarras\n\nGuarde las amarras en el pañol.\n\n- Abra el portón\n- Ciérrelo con cuidado\n"
	issues := Check(source, translated, ParseRules(spanishGuidance, "es"))
	if len(issues) != 0 {
		t.Errorf("expected no issues, got:\n%v", issues)
	}
}

func TestCheck_ReportsBlockCountMismatch(t *testing.T) {
	source := "# Title\n\nOne paragraph.\n"
	translated := "# Título\n\nUn párrafo.\n\nY otro que nadie pidió.\n"
	issues := Check(source, translated, spanishOnly)
	if issueKinds(issues)[Structure] != 1 {
		t.Fatalf("expected one structure issue, got %v", issues)
	}
	if _, ok := findIssue(issues, "3 blocks where the source has 2"); !ok {
		t.Errorf("message should give both counts: %v", issues)
	}
}

func TestCheck_ReportsStructuralDamageAtItsLine(t *testing.T) {
	source := "# Title\n\nIntro.\n\n| A | B |\n| --- | --- |\n| 1 | 2 |\n"
	translated := "# Título\n\nIntroducción.\n\n| A |\n| --- |\n| 1 |\n"
	issues := Check(source, translated, spanishOnly)
	issue, ok := findIssue(issues, "table columns")
	if !ok {
		t.Fatalf("expected a column-count issue, got %v", issues)
	}
	if issue.Line != 5 {
		t.Errorf("issue line = %d, want 5 (the table's first line)", issue.Line)
	}
}

func TestCheck_ReportsUntranslatedBlock(t *testing.T) {
	source := "# Reports\n\nReports let you follow your harbour tides.\n\nSecond paragraph here.\n"
	translated := "# Informes\n\nReports let you follow your harbour tides.\n\nSegundo párrafo aquí.\n"
	issues := Check(source, translated, spanishOnly)
	if issueKinds(issues)[Untranslated] != 1 {
		t.Fatalf("expected one untranslated-block issue, got %v", issues)
	}
	issue, _ := findIssue(issues, "the same as in the source")
	if issue.Line != 3 {
		t.Errorf("issue line = %d, want 3", issue.Line)
	}
}

func TestCheck_ShortIdenticalBlockIsNotReported(t *testing.T) {
	source := "# Tideline\n\nTide 5 min\n"
	issues := Check(source, source, spanishOnly)
	if len(issues) != 0 {
		t.Errorf("a block with too few words to judge should be left alone, got %v", issues)
	}
}

// One shared word is often a loan word; a run of them is not.
func TestCheck_ReportsUntranslatedPhrase(t *testing.T) {
	source := "Open the gate and moor the boat carefully.\n"
	translated := "Abra el portón and moor the barca con cuidado.\n"
	issues := Check(source, translated, spanishOnly)
	if _, ok := findIssue(issues, "and moor the"); !ok {
		t.Errorf("expected the untranslated run to be caught, got %v", issues)
	}

	oneWord := "Abra el portón and amarre la barca con cuidado.\n"
	if issues := Check(source, oneWord, spanishOnly); len(issues) != 0 {
		t.Errorf("a single shared word is not evidence, got %v", issues)
	}
}

func TestCheck_BorrowedWordsAreNotReported(t *testing.T) {
	source := "The Tideline workflow keeps total control of each digital chart.\n"
	translated := "El workflow de Tideline mantiene el control total de cada carta digital.\n"
	if issues := Check(source, translated, spanishOnly); len(issues) != 0 {
		t.Errorf("borrowed words in a translated sentence are not findings, got %v", issues)
	}
}

func TestCheck_CapitalisedRunIsAName(t *testing.T) {
	source := "Use the North Harbour Signal Mast for this warning.\n"
	translated := "Utilice el North Harbour Signal Mast para este aviso.\n"
	if issues := Check(source, translated, spanishOnly); len(issues) != 0 {
		t.Errorf("an all-capitalised run is a name, got %v", issues)
	}

	// With lower-case words after the name the run is a phrase, not a name.
	src2 := "Use the North Harbour Signal Mast when you raise the flag.\n"
	leftover := "Utilice el North Harbour Signal Mast when you raise the flag.\n"
	if _, ok := findIssue(Check(src2, leftover, spanishOnly), "when you raise"); !ok {
		t.Error("a lower-case run alongside a name must still report")
	}
}

func TestCheck_IgnoresWordsInsideCodeAndLinks(t *testing.T) {
	source := "Run `the update` and open [the guide](https://example.com/the-guide).\n"
	translated := "Ejecute `the update` y abra [la guía](https://example.com/the-guide).\n"
	issues := Check(source, translated, spanishOnly)
	if len(issues) != 0 {
		t.Errorf("code spans and URLs are not prose, got %v", issues)
	}
}

func TestCheck_ReportsMissingRequiredTerm(t *testing.T) {
	source := "Stow the moorings in the locker.\n"
	translated := "Guarde los cabos en el pañol.\n"
	issues := Check(source, translated, ParseRules(spanishGuidance, "es"))

	issue, ok := findIssue(issues, "amarras")
	if !ok {
		t.Fatalf("expected the required-term issue, got %v", issues)
	}
	if issue.Kind != MissingTerm || issue.Suggestion != "amarras" {
		t.Errorf("issue = %+v", issue)
	}
}

func TestCheck_ReportsInformalRegister(t *testing.T) {
	source := "You can open the gate when you are ready.\n"
	translated := "Tú puedes abrir el portón cuando estés listo.\n"
	issues := Check(source, translated, ParseRules(spanishGuidance, "es"))

	if issueKinds(issues)[Forbidden] < 2 {
		t.Fatalf("expected the informal pronoun and verb to be caught, got %v", issues)
	}
	issue, ok := findIssue(issues, `"puedes"`)
	if !ok {
		t.Fatalf("expected the verb form to be reported, got %v", issues)
	}
	if issue.Suggestion != "puede" {
		t.Errorf("suggestion = %q, want puede", issue.Suggestion)
	}
}

func TestCheck_AmbiguousImperativeOnlyAtSentenceStart(t *testing.T) {
	rules := ParseRules(spanishGuidance, "es")

	source := "Select the berth. The system selects the gate automatically.\n"
	atStart := "Selecciona el atraque.\n"
	if issueKinds(Check(source, atStart, rules))[Forbidden] == 0 {
		t.Error("an informal imperative opening a sentence should be reported")
	}

	midSentence := "El sistema selecciona el portón automáticamente.\n"
	for _, issue := range Check(source, midSentence, rules) {
		if issue.Kind == Forbidden {
			t.Errorf("third-person present must not be reported: %v", issue)
		}
	}
}

func TestApplyFixes_RewritesUnambiguousFormsOnly(t *testing.T) {
	rules := ParseRules(spanishGuidance, "es")
	translated := "---\ntitle: Tu cuenta\n---\n\nTú puedes abrir tu cuenta.\n\nSelecciona el archivo.\n"

	fixed, applied := applyFixes(translated, rules)

	if !strings.Contains(fixed, "Usted puede abrir su cuenta.") {
		t.Errorf("unambiguous informal forms should be rewritten:\n%s", fixed)
	}
	if !strings.Contains(fixed, "Selecciona el archivo.") {
		t.Errorf("an ambiguous imperative must be left for a human:\n%s", fixed)
	}
	if !strings.Contains(fixed, "title: Tu cuenta") {
		t.Errorf("front matter must not be rewritten:\n%s", fixed)
	}
	if len(applied) != 3 {
		t.Errorf("expected 3 substitutions (tú, puedes, tu), got %d: %v", len(applied), applied)
	}
}

func TestApplyFixes_PreservesSentenceCapitalisation(t *testing.T) {
	rules := ParseRules("register: formal\n", "es")
	fixed, _ := applyFixes("Tu cuenta está lista. Revise tu perfil.\n", rules)
	if !strings.Contains(fixed, "Su cuenta") || !strings.Contains(fixed, "revise su perfil") &&
		!strings.Contains(fixed, "Revise su perfil") {
		t.Errorf("capitalisation should follow the text replaced:\n%s", fixed)
	}
}

func TestApplyFixes_LeavesCodeAndURLsAlone(t *testing.T) {
	rules := ParseRules("register: formal\n", "es")
	translated := "Ejecute `tu comando` y abra [la guía](https://example.com/tu-perfil).\n\n```\ntu configuración\n```\n"
	fixed, applied := applyFixes(translated, rules)
	if fixed != translated {
		t.Errorf("nothing outside prose should change:\ngot:\n%s\nwant:\n%s", fixed, translated)
	}
	if len(applied) != 0 {
		t.Errorf("expected no substitutions, got %v", applied)
	}
}

func TestApplyFixes_AppliesEditorReplacements(t *testing.T) {
	rules := ParseRules(spanishGuidance, "es")
	fixed, applied := applyFixes("Guarde los cabos en el pañol.\n", rules)
	if !strings.Contains(fixed, "amarras") {
		t.Errorf("the editor's replacement should be applied:\n%s", fixed)
	}
	if len(applied) != 1 || applied[0].Line != 1 {
		t.Errorf("expected one substitution on line 1, got %v", applied)
	}
}

func TestBlankMachineText_PreservesOffsetsAndLines(t *testing.T) {
	s := "Ejecute `código` aquí.\n\n```\nuna\ndos\n```\n\nY [enlace](https://example.com/x).\n"
	got := blankMachineText(s)
	if len(got) != len(s) {
		t.Errorf("length changed: %d vs %d", len(got), len(s))
	}
	if strings.Count(got, "\n") != strings.Count(s, "\n") {
		t.Errorf("line count changed: %d vs %d", strings.Count(got, "\n"), strings.Count(s, "\n"))
	}
	if strings.Contains(got, "código") || strings.Contains(got, "example.com") || strings.Contains(got, "una") {
		t.Errorf("non-prose spans should be blanked:\n%s", got)
	}
	if !strings.Contains(got, "Ejecute") || !strings.Contains(got, "enlace") {
		t.Errorf("prose should survive:\n%s", got)
	}
}

// Fixes run again at every update of a page, so a rule whose replacement matches
// itself is reported and not applied.
func TestApplyFixes_ReplacementContainingItsOwnPattern(t *testing.T) {
	guidance := "## Never use\n\n| Pattern | Replacement |\n| --- | --- |\n| app | mobile app |\n"
	rules := ParseRules(guidance, "es")

	const original = "Abra la app y luego la app de nuevo.\n"
	fixed, applied := applyFixes(original, rules)
	if fixed != original {
		t.Errorf("a self-amplifying rule must not be applied, got %q", fixed)
	}
	if len(applied) != 0 {
		t.Errorf("expected no substitutions, got %v", applied)
	}

	issues := Check("Open the app and then the app again.\n", original, rules)
	issue, ok := findIssue(issues, `"app"`)
	if !ok {
		t.Fatalf("the rule should still be reported, got %v", issues)
	}
	if issue.Suggestion != "mobile app" {
		t.Errorf("suggestion = %q, want \"mobile app\"", issue.Suggestion)
	}
}

func TestApplyFixes_MultipleMatchesKeepTheirLines(t *testing.T) {
	rules := ParseRules("register: formal\n", "es")
	fixed, applied := applyFixes("Abra tu cuenta.\n\nRevise tu perfil.\n", rules)
	if strings.Contains(fixed, "tu ") {
		t.Errorf("both occurrences should be replaced:\n%s", fixed)
	}
	if len(applied) != 2 || applied[0].Line != 1 || applied[1].Line != 3 {
		t.Errorf("expected substitutions on lines 1 and 3, got %v", applied)
	}
}

// A marker left in the page means that what it stood for is gone.
func TestCheck_ReportsLeakedMaskPlaceholder(t *testing.T) {
	source := "Tick the box (`check_box`) to show the panel.\n"
	translated := "Marque la casilla ({{NT:0}}) para mostrar el panel.\n"
	issues := Check(source, translated, spanishOnly)

	issue, ok := findIssue(issues, "was left by the translation")
	if !ok {
		t.Fatalf("expected the leaked marker to be reported, got %v", issues)
	}
	if issue.Kind != Structure || issue.Target != "{{NT:0}}" || issue.Line != 1 {
		t.Errorf("issue = %+v", issue)
	}
	for _, i := range issues {
		if strings.Contains(i.Message, "number of kept spans") {
			t.Errorf("a leaked marker should be reported once, in its own terms: %v", issues)
		}
	}
}

func TestCheck_ReferenceStyleImageIsNotALostImage(t *testing.T) {
	source := "![Safety label](data:image/png;base64,AAAA)\n\nSome text.\n"
	translated := "![Etiqueta de seguridad][image1]\n\nAlgún texto traducido.\n\n[image1]: data:image/png;base64,AAAA\n"
	for _, issue := range Check(source, translated, spanishOnly) {
		if strings.Contains(issue.Message, "image count") {
			t.Errorf("reference-style images should not read as a lost image: %v", issue)
		}
	}
}

// French shares so many words with English that the phrase check is off for it.
func TestCheck_FrenchSkipsTheSharedWordCheck(t *testing.T) {
	source := "The section menu lists each mooring option.\n"
	translated := "Le menu section liste chaque option de mouillage.\n"
	if issues := Check(source, translated, Rules{Lang: "fr"}); len(issues) != 0 {
		t.Errorf("French cognates should not be reported, got %v", issues)
	}
}

// Spanish writes its IT department "TI", which is not the informal pronoun.
func TestApplyFixes_LeavesAcronymsAlone(t *testing.T) {
	rules := ParseRules("register: formal\n", "es")
	translated := "Comuníquese con el departamento de TI antes de continuar.\n"

	fixed, applied := applyFixes(translated, rules)
	if fixed != translated {
		t.Errorf("an acronym must not be rewritten:\n%s", fixed)
	}
	if len(applied) != 0 {
		t.Errorf("expected no substitutions, got %v", applied)
	}
	for _, issue := range Check("Contact IT before continuing.\n", translated, rules) {
		if issue.Kind == Forbidden {
			t.Errorf("an acronym must not be reported as informal register: %v", issue)
		}
	}

	_, stillApplied := applyFixes("Esto es para ti.\n", rules)
	if len(stillApplied) != 1 {
		t.Errorf("expected the pronoun to be rewritten, got %v", stillApplied)
	}
}

// The target of an issue has no block markers, so that it is the same text in the
// file and in an editor.
func TestAnchorTarget_StripsBlockMarkers(t *testing.T) {
	for _, tc := range []struct {
		kind BlockKind
		text string
		want string
	}{
		{BlockList, "- Tideline Buoy One\n- Tideline Buoy Pro 6\n", "Tideline Buoy One"},
		{BlockList, "* Tideline Buoy One\n", "Tideline Buoy One"},
		{BlockList, "1. Tideline Buoy One\n2) Other\n", "Tideline Buoy One"},
		{BlockHeading, "## Informes\n", "Informes"},
		{BlockQuote, "> quoted text\n", "quoted text"},
		{BlockQuote, "> - quoted item\n", "quoted item"},
		{BlockParagraph, "plain paragraph\n", "plain paragraph"},
		{BlockList, "*Lista de trabajo*\n", "*Lista de trabajo*"},
		{BlockTable, "| A | B |\n| --- | --- |\n| 1 | 2 |\n", "A"},
	} {
		if got := anchorTarget(tc.kind, tc.text); got != tc.want {
			t.Errorf("anchorTarget(%s, %q) = %q, want %q", tc.kind, tc.text, got, tc.want)
		}
	}
}

func TestCheck_UntranslatedListTargetsPlainText(t *testing.T) {
	source := "Buoys:\n\n- Tideline Buoy One\n- Tideline Buoy Pro 6\n"
	translated := "Boyas:\n\n- Tideline Buoy One\n- Tideline Buoy Pro 6\n"
	issues := Check(source, translated, spanishOnly)
	issue, ok := findIssue(issues, "the same as in the source")
	if !ok {
		t.Fatalf("expected an untranslated-list finding, got %v", issues)
	}
	if strings.HasPrefix(issue.Target, "- ") || strings.HasPrefix(issue.Target, "* ") {
		t.Errorf("Target keeps its list marker: %q", issue.Target)
	}
	if issue.Target != "Tideline Buoy One" {
		t.Errorf("Target = %q, want the plain first item", issue.Target)
	}
}

// Damaging decides whether a page is written; retryable decides whether the model
// is asked again. They are different cuts.
func TestDamaging_SplitsByWhetherContentIsLost(t *testing.T) {
	issues := []Issue{
		{Kind: Structure}, {Kind: Untranslated},
		{Kind: LeftoverPhrase}, {Kind: MissingTerm}, {Kind: Forbidden},
	}
	if got := len(Damaging(issues)); got != 1 {
		t.Errorf("only lost structure is damaging, got %d", got)
	}
	if got := len(issues) - len(Damaging(issues)); got != 4 {
		t.Errorf("every judgement call is advisory, got %d", got)
	}
	if got := len(retryable(issues)); got != 2 {
		t.Errorf("structure and untranslated are worth another ask, got %d", got)
	}
	if !Untranslated.worthRetrying() || Untranslated.Damaging() {
		t.Error("an untranslated block is retried but never costs the file")
	}
	for _, wording := range []Kind{LeftoverPhrase, MissingTerm, Forbidden} {
		if wording.worthRetrying() {
			t.Errorf("%q is what the model already thinks is right — re-asking churns the page", wording)
		}
	}
}

// When nothing is written, the author needs to know what in the source caused it.
func TestDescribe_PointsAtTheSource(t *testing.T) {
	report := describe([]Issue{
		{Kind: Structure, Message: "table column count 3 → 2", SourceHint: "| Tide | Time | Notes |"},
	})
	if !strings.Contains(report, "| Tide | Time | Notes |") {
		t.Errorf("the report must name the source construct, got %q", report)
	}
}

func TestCountEmphasis(t *testing.T) {
	cases := []struct {
		text string
		want int
	}{
		{"no emphasis here", 0},
		{"one *italic* span", 1},
		{"*a* and *b* and **c**", 3},
		{"**bold only**", 1},
		{"_under_ and *star*", 2},
	}
	for _, c := range cases {
		if got := countEmphasis(c.text); got != c.want {
			t.Errorf("countEmphasis(%q) = %d, want %d", c.text, got, c.want)
		}
	}
}

func TestStripInventedEmphasis(t *testing.T) {
	de := ParseRules(plainGuidance, "de")

	// The source left the term plain, so the emphasis is the model's invention.
	out := stripInventedEmphasis("Add entries to logbook.", "Einträge zum *Logbuch* hinzufügen.", de)
	if out != "Einträge zum Logbuch hinzufügen." {
		t.Errorf("out = %q, want the emphasis removed", out)
	}

	out = stripInventedEmphasis("Add entries to *logbook*.", "Einträge zum *Logbuch* hinzufügen.", de)
	if out != "Einträge zum *Logbuch* hinzufügen." {
		t.Errorf("emphasis the author asked for was removed: %q", out)
	}

	// A guidance file that asks for emphasis is obeyed, not corrected.
	es := ParseRules(emphasisGuidance, "es")
	if !es.requestsEmphasis() {
		t.Fatal("requestsEmphasis() = false for guidance whose targets are italic")
	}
	out = stripInventedEmphasis("Add entries to Logbook.", "Agregar entradas a *Cuaderno de bitácora*.", es)
	if out != "Agregar entradas a *Cuaderno de bitácora*." {
		t.Errorf("the Spanish guidance's own emphasis was stripped: %q", out)
	}
	if ParseRules(plainGuidance, "de").requestsEmphasis() {
		t.Error("requestsEmphasis() = true for guidance whose targets are plain")
	}
}

func TestEmphasisDriftIsReportedNotDamaging(t *testing.T) {
	if Emphasis.Damaging() {
		t.Error("Emphasis.Damaging() = true, want false — a reviewer can see the whole page")
	}
	if !Emphasis.worthRetrying() {
		t.Error("Emphasis.worthRetrying() = false, want true")
	}
	source := "---\ntitle: t\n---\nAdd entries to the logbook and open the crane.\n"
	trans := "---\ntitle: t\n---\nEinträge zum *Logbuch* hinzufügen und den *Kran* öffnen.\n"
	issues := Check(source, trans, Rules{})
	if issueKinds(issues)[Emphasis] == 0 {
		t.Errorf("added emphasis was not reported; issues = %+v", issues)
	}
}

// An invented address in place of a link leaves the link count as it was.
func TestCheckDestinationsCatchesReplacedTarget(t *testing.T) {
	src := "See [Split View](/guides/berths/1-map-Split-view/) in this guide.\n"
	bad := "Consulte [Vista dividida](https://example.com/other/Split-View/) en esta guía.\n"
	good := "Consulte [Vista dividida](/guides/berths/1-map-Split-view/) en esta guía.\n"

	issues := checkDestinations(src, bad, 0)
	if len(issues) == 0 {
		t.Fatal("a replaced link target must be reported")
	}
	for _, i := range issues {
		if !i.Kind.Damaging() {
			t.Errorf("a replaced target must be damaging, got %s", i.Kind)
		}
	}
	if got := checkDestinations(src, good, 0); len(got) != 0 {
		t.Errorf("an unchanged target must not be reported, got %+v", got)
	}
}

func TestCheckDestinationsIgnoresOrder(t *testing.T) {
	src := "Open [A](/a/) then [B](/b/).\n"
	reordered := "Öffnen Sie [B](/b/) nach [A](/a/).\n"
	if got := checkDestinations(src, reordered, 0); len(got) != 0 {
		t.Errorf("reordered but identical targets must not be reported, got %+v", got)
	}
}

func TestCheckDestinationsCoversImagesAndBareURLs(t *testing.T) {
	src := "![x](images/a.png \"width=300\")\n\nSee https://example.com/docs for more.\n"
	dropped := "![x](images/b.png \"width=300\")\n\nSee https://example.com/docs for more.\n"
	if got := checkDestinations(src, dropped, 0); len(got) == 0 {
		t.Error("a changed image target must be reported")
	}
	invented := "![x](images/a.png \"width=300\")\n\nSiehe https://example.com/docs und https://invented.example.com/ für mehr.\n"
	found := false
	for _, i := range checkDestinations(src, invented, 0) {
		if strings.Contains(i.Message, "invented.example.com") {
			found = true
		}
	}
	if !found {
		t.Error("a URL the source does not have must be reported")
	}
	big := "![x](data:image/png;base64," + strings.Repeat("A", 5000) + ")\n"
	for _, i := range checkDestinations(big, "![x](images/other.png)\n", 0) {
		if len(i.Message) > 400 {
			t.Errorf("a finding must not carry the whole data URI (%d chars)", len(i.Message))
		}
	}
}

// A full stop moved out of a link's text is not a changed address.
func TestCheckDestinationsIgnoresMovedSentencePunctuation(t *testing.T) {
	src := "For more information, visit [https://www.example.com.](https://www.example.com)\n"
	fixed := "Per maggiori informazioni, visiti [https://www.example.com](https://www.example.com).\n"
	if got := checkDestinations(src, fixed, 0); len(got) != 0 {
		t.Errorf("moving a period out of a URL must not be reported, got %+v", got)
	}
	verbatim := "Per maggiori informazioni, visiti [https://www.example.com.](https://www.example.com)\n"
	if got := checkDestinations(src, verbatim, 0); len(got) != 0 {
		t.Errorf("a target returned verbatim must not be reported, got %+v", got)
	}
	changed := "Per maggiori informazioni, visiti [https://www.example.org.](https://www.example.com)\n"
	if got := checkDestinations(src, changed, 0); len(got) == 0 {
		t.Error("a changed URL must still be reported after punctuation is trimmed")
	}
}

// Guidance files with mistakes in them must not change a translation in ways the
// rules did not ask for.
func TestExploratory_HostileGuidanceCannotCorruptADocument(t *testing.T) {
	const document = "---\ntitle: Guía\n---\n\nEjecute `el comando` y abra [la guía](https://example.com/x).\n\nTexto normal aquí.\n"

	cases := map[string]string{
		"pattern matching the empty string": "## Never use\n\n| Pattern | Replacement |\n| --- | --- |\n| /x*/ | Y |\n",
		"pattern matching everything":       "## Never use\n\n| Pattern | Replacement |\n| --- | --- |\n| /.*/ | Y |\n",
		"self-amplifying replacement":       "## Never use\n\n| Pattern | Replacement |\n| --- | --- |\n| Texto | Texto largo |\n",
		"unparseable regex":                 "## Never use\n\n| Pattern | Replacement |\n| --- | --- |\n| /a(b/ | Y |\n",
		"catastrophic-looking regex":        "## Never use\n\n| Pattern | Replacement |\n| --- | --- |\n| /(a+)+$/ | Y |\n",
		"pattern that is a mask marker":     "## Never use\n\n| Pattern | Replacement |\n| --- | --- |\n| {{NT:0}} | Y |\n",
		"pattern that is a delimiter":       "## Never use\n\n| Pattern | Replacement |\n| --- | --- |\n| " + partSeparator + " | Y |\n",
		"empty cells":                       "## Never use\n\n| Pattern | Replacement |\n| --- | --- |\n|  |  |\n",
		"one column":                        "## Never use\n\n| Pattern |\n| --- |\n| algo |\n",
		"table with no heading":             "| English | Spanish |\n| --- | --- |\n| moorings | amarras |\n",
		"heading with no table":             "## Preferred terms\n\nNothing here yet.\n",
		"register inside a fence":           "```\nregister: formal\n```\n",
		"enormous table":                    "## Never use\n\n| Pattern | Replacement |\n| --- | --- |\n" + strings.Repeat("| palabra | otra |\n", 500),
	}

	for name, guidance := range cases {
		t.Run(name, func(t *testing.T) {
			done := make(chan struct{})
			var fixed string
			var issues []Issue
			go func() {
				defer close(done)
				rules := ParseRules(guidance, "es")
				var applied []Issue
				fixed, applied = applyFixes(document, rules)
				for _, fix := range applied {
					if fix.Target == "" {
						t.Errorf("a substitution with no target: %+v", fix)
					}
				}
				// An unedited block goes through the fixes again at every update.
				twice, _ := applyFixes(fixed, rules)
				if twice != fixed {
					t.Errorf("the repair step is not idempotent:\n once %q\ntwice %q", fixed, twice)
				}
				issues = Check(document, fixed, rules)
			}()
			select {
			case <-done:
			case <-time.After(15 * time.Second):
				t.Fatal("parsing or applying the guidance did not finish")
			}

			if !strings.Contains(fixed, "`el comando`") {
				t.Errorf("inline code was rewritten:\n%s", fixed)
			}
			if !strings.Contains(fixed, "https://example.com/x") {
				t.Errorf("a URL was rewritten:\n%s", fixed)
			}
			if !strings.Contains(fixed, "title: Guía") {
				t.Errorf("front matter was rewritten:\n%s", fixed)
			}
			for _, issue := range issues {
				if issue.Line < 1 {
					t.Errorf("issue with no line: %+v", issue)
				}
			}
		})
	}
}

func TestExploratory_ChecksNeverPanicOnDegenerateInput(t *testing.T) {
	rules := ParseRules(spanishGuidance, "es")
	docs := []string{
		"", "\n", "   ", "---\n", "---\n---\n", "# H\n", "\x00\x01\x02\n",
		strings.Repeat("a", 100000), strings.Repeat("# H\n\ntext\n\n", 2000),
		"---\ntitle: X\n---\n", "{{NT:0}}{{NT:1}}{{NT:2}}\n",
		"| a |\n| --- |\n", "```\n", "> \n", "- \n", "![](x)\n",
	}
	for _, source := range docs {
		for _, translated := range docs {
			for _, issue := range Check(source, translated, rules) {
				if issue.Line < 1 {
					t.Errorf("issue with line %d for source %q translated %q", issue.Line, preview(source), preview(translated))
				}
				if issue.Kind == "" {
					t.Errorf("issue with no kind: %+v", issue)
				}
			}
			fixed, _ := applyFixes(translated, rules)
			if strings.TrimSpace(translated) == "" && strings.TrimSpace(fixed) != "" {
				t.Errorf("empty input produced output: %q", fixed)
			}
		}
	}
}

// preview shortens a document for a failure message.
func preview(s string) string {
	if len(s) > 40 {
		return s[:40] + "…"
	}
	return s
}

// Every line number depends on blanking keeping each offset.
func TestExploratory_BlankingPreservesEveryOffset(t *testing.T) {
	for name, doc := range hostileDocuments {
		t.Run(name, func(t *testing.T) {
			for _, got := range []string{blankMachineText(doc), blankEmphasis(doc)} {
				if len(got) != len(doc) {
					t.Errorf("length changed: %d vs %d", len(got), len(doc))
				}
				if strings.Count(got, "\n") != strings.Count(doc, "\n") {
					t.Errorf("line count changed: %d vs %d", strings.Count(got, "\n"), strings.Count(doc, "\n"))
				}
			}
		})
	}
}

// Ten times the document must not cost far more than ten times the work.
func TestExploratory_CheckingIsLinearInDocumentSize(t *testing.T) {
	rules := ParseRules(spanishGuidance, "es")
	build := func(blocks int) string {
		var sb strings.Builder
		sb.WriteString("---\ntitle: X\n---\n\n")
		for i := 0; i < blocks; i++ {
			sb.WriteString("Este es un párrafo de prueba con texto suficiente para medir.\n\n")
		}
		return sb.String()
	}
	small, large := build(100), build(1000)

	measure := func(doc string) time.Duration {
		start := time.Now()
		for i := 0; i < 3; i++ {
			Check(doc, doc, rules)
		}
		return time.Since(start) / 3
	}
	smallTime := measure(small)
	largeTime := measure(large)

	if smallTime < time.Microsecond {
		smallTime = time.Microsecond
	}
	if ratio := float64(largeTime) / float64(smallTime); ratio > 40 {
		t.Errorf("ten times the document cost %.1f times the time — the checks are not linear", ratio)
	}
}

// Pages are translated by many goroutines at once with one set of rules, so this
// gives the race detector something to look at.
func TestExploratory_ConcurrentTranslationIsSafe(t *testing.T) {
	rules := ParseRules(spanishGuidance, "es")
	source := "---\ntitle: Moorings\n---\n\n# Mooring Handling\n\nStow the moorings in the locker.\n"
	translated := "---\ntitle: Amarras\n---\n\n# Manejo de amarras\n\nGuarde las amarras en el pañol.\n"

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fixed, _ := applyFixes(translated, rules)
			Check(source, fixed, rules)
			masked, spans := mask(source, rules)
			restore(masked, spans)
			_, body := SplitMatter(source)
			_, blocks := SplitBlocks(body)
			alignBlocks(blocks, blocks)
		}()
	}
	wg.Wait()
}

// With no guidance there are no required terms, forbidden forms or register.
func TestRegression_NoGlossaryMeansNoRulesAndNoFindings(t *testing.T) {
	rules := ParseRules("", "es")
	if len(rules.Terms) != 0 || len(rules.Forbidden) != 0 || rules.Register != "" {
		t.Fatalf("an empty guidance file should configure nothing, got %+v", rules)
	}
	translated := "Tú puedes abrir tu cuenta con los cabos.\n"
	fixed, applied := applyFixes(translated, rules)
	if fixed != translated || len(applied) != 0 {
		t.Errorf("with no rules nothing may be rewritten:\n got %q\napplied %v", fixed, applied)
	}
	for _, issue := range Check("You can open your account with the moorings.\n", translated, rules) {
		if issue.Kind == Forbidden || issue.Kind == MissingTerm {
			t.Errorf("no guidance means no guidance findings: %v", issue)
		}
	}
}
