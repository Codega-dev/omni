package translate

import (
	"strings"
	"testing"
)

// spanishGuidance is a guidance file in its usual shape: prose that the parser
// ignores, a register line and the two tables it reads.
const spanishGuidance = `# Translator guidance — Spanish (es)

The readers work at the harbour. Use plain nautical terms.

register: formal

## Preferred terms

| English | Spanish | Notes |
| --- | --- | --- |
| moorings | amarras | never cabos |
| Tide Board | tabla de mareas |  |

## Never use

| Pattern | Replacement | Notes |
| --- | --- | --- |
| cabos | amarras | the harbour prefers this term |
| /aplicaci[óo]n m[óo]vil/ |  | say "app" |
`

// plainGuidance has target terms without emphasis markers.
const plainGuidance = `## Preferred terms

| English | German | Notes |
| --- | --- | --- |
| logbook | Logbuch |  |
| berth | Liegeplatz |  |
`

// emphasisGuidance has target terms that carry their own markers.
const emphasisGuidance = `## Preferred terms

| English | Spanish | Notes |
| --- | --- | --- |
| *Logbook* | *Cuaderno de bitácora* | Always italic. |
`

func TestParseRules_ReadsTablesAndIgnoresProse(t *testing.T) {
	rules := ParseRules(spanishGuidance, "es")

	if rules.Register != "formal" {
		t.Errorf("register = %q, want formal", rules.Register)
	}
	if len(rules.Terms) != 2 {
		t.Fatalf("expected 2 term rules, got %d: %#v", len(rules.Terms), rules.Terms)
	}
	if rules.Terms[0].Source != "moorings" || rules.Terms[0].Target != "amarras" {
		t.Errorf("first term rule = %+v", rules.Terms[0])
	}
	if rules.Terms[0].Notes != "never cabos" {
		t.Errorf("notes = %q", rules.Terms[0].Notes)
	}

	var editorRules []ForbiddenRule
	for _, r := range rules.Forbidden {
		if r.Pattern == "cabos" || strings.HasPrefix(r.Pattern, "/") {
			editorRules = append(editorRules, r)
		}
	}
	if len(editorRules) != 2 {
		t.Fatalf("expected the 2 editor-authored forbidden rules, got %#v", editorRules)
	}
	if !editorRules[0].AutoFix {
		t.Error("a forbidden rule with a replacement should be applied automatically")
	}
	if editorRules[1].AutoFix {
		t.Error("a forbidden rule with no replacement can only be reported")
	}
}

func TestParseRules_RegisterPackOnlyWhenDeclared(t *testing.T) {
	withRegister := ParseRules(spanishGuidance, "es")
	if len(withRegister.Forbidden) < 10 {
		t.Errorf("a formal register should bring in the built-in pack, got %d rule(s)", len(withRegister.Forbidden))
	}
	without := ParseRules("# Guidance\n\nJust prose.\n", "es")
	if len(without.Forbidden) != 0 {
		t.Errorf("no register declared should mean no pack, got %#v", without.Forbidden)
	}
	otherLang := ParseRules("register: formal\n", "de")
	if len(otherLang.Forbidden) != 0 {
		t.Errorf("no German pack exists yet, got %#v", otherLang.Forbidden)
	}
}

func TestParseRules_SkipsHeaderAndSeparatorRows(t *testing.T) {
	rules := ParseRules(spanishGuidance, "es")
	for _, rule := range rules.Terms {
		if strings.EqualFold(rule.Source, "english") || strings.HasPrefix(rule.Source, "-") {
			t.Errorf("table scaffolding leaked into the rules: %+v", rule)
		}
	}
}

func TestParseRules_IgnoresUnparseablePattern(t *testing.T) {
	guidance := "## Never use\n\n| Pattern | Replacement |\n| --- | --- |\n| /a(b/ | x |\n| plain | y |\n"
	rules := ParseRules(guidance, "es")
	if len(rules.Forbidden) != 1 || rules.Forbidden[0].Pattern != "plain" {
		t.Errorf("expected only the valid rule, got %#v", rules.Forbidden)
	}
}

// Go's \b is ASCII-only, so it sees no boundary after an accented letter.
func TestTermMatcher_UnicodeWordBoundaries(t *testing.T) {
	m := compileTerm("está")
	if !m.matches("El sistema está listo.") {
		t.Error("should match an accented word between spaces")
	}
	if m.matches("estáticamente") {
		t.Error("should not match inside a longer word")
	}
	if spans := compileTerm("tu").find("tu cuenta y tu perfil"); len(spans) != 2 {
		t.Errorf("expected 2 matches, got %d", len(spans))
	}
	if compileTerm("tu").matches("tú") {
		t.Error("the accented pronoun is a different word from the possessive")
	}
}

func TestRules_TranslatesTerm(t *testing.T) {
	rules := ParseRules(spanishGuidance, "es")
	if !rules.TranslatesTerm("*moorings*") {
		t.Error("emphasis markers and case must not matter")
	}
	if rules.TranslatesTerm("*Rope Locker*") || rules.TranslatesTerm("") {
		t.Error("only terms the guidance actually maps are translated")
	}
}

// Punctuation typed inside the italics must not hide a term from the table.
func TestTranslatesTermIgnoresTrailingPunctuation(t *testing.T) {
	rules := ParseRules(plainGuidance, "de")
	for _, term := range []string{"*Logbook*", "*Logbook.*", "*Logbook:*", "*Logbook,*", "*logbook*", "_logbook_"} {
		if !rules.TranslatesTerm(term) {
			t.Errorf("TranslatesTerm(%q) = false, want true", term)
		}
	}
	for _, term := range []string{"*Crane*", "*", ""} {
		if rules.TranslatesTerm(term) {
			t.Errorf("TranslatesTerm(%q) = true, want false", term)
		}
	}
}

// The words allowed to stay are those of the guidance: its names and its terms.
func TestKnownWords_CarriesNamesAndTerms(t *testing.T) {
	names := ParseRules("Do not translate product names: Tideline, Quay.\n", "es")
	if !names.knownWords()["tideline"] {
		t.Error("product names must still be allowed")
	}
	if !ParseRules(spanishGuidance, "es").knownWords()["amarras"] {
		t.Error("a guidance file's required-term target must still be allowed")
	}
}

// Many guidance files state the register in prose and have no register line.
func TestParseRules_InfersFormalRegisterFromProse(t *testing.T) {
	prose := "### Audience and register\n\n* Formal throughout. Use \"usted,\" never \"tú.\" Match the tone of official harbour documents.\n"
	rules := ParseRules(prose, "es")
	if rules.Register != "formal" {
		t.Fatalf("register = %q, want formal", rules.Register)
	}
	if len(rules.Forbidden) == 0 {
		t.Error("the built-in pack should follow from the inferred register")
	}

	// The explicit line wins over the prose.
	explicit := ParseRules("register: informal\n\nUse the formal register.\n", "es")
	if explicit.Register != "informal" {
		t.Errorf("explicit register = %q, want informal", explicit.Register)
	}

	neutral := ParseRules("Translate accurately and keep the meaning.\n", "es")
	if neutral.Register != "" {
		t.Errorf("nothing in this file declares a register, got %q", neutral.Register)
	}
}
