package translate

import (
	"regexp"
	"strings"
	"unicode"
)

// Rules are what a guidance file asks for that can be checked. A guidance file is prose
// for the model, which follows it as well as it follows anything; a few lines and two
// tables in it have a fixed form, and those hold for every translated page.
//
// The zero value asks for nothing.
type Rules struct {
	// Lang is the target language these rules belong to.
	Lang string
	// Terms are required translations: when the source uses Source, the
	// translation must use Target.
	Terms []TermRule
	// Forbidden are spellings, terms and grammatical forms that must not appear
	// in the translation, with a replacement where one is unambiguous.
	Forbidden []ForbiddenRule
	// Register is the register the editors declared ("formal", "informal", or ""),
	// which selects a built-in pack of forbidden forms (see registerPack).
	Register string
	// KeepItalics says that *italics* mark names and terms that stay in the source
	// language, so they are kept from the model like code.
	KeepItalics bool
	// Names are never translated: products, companies, places.
	Names []string
}

// TermRule requires a particular translation for a source term.
type TermRule struct {
	Source string
	Target string
	Notes  string
	// matcher finds Source in a source document.
	matcher *termMatcher
	// targetMatcher finds Target in a translation.
	targetMatcher *termMatcher
}

// ForbiddenRule bans a spelling or form from the translation.
type ForbiddenRule struct {
	// Pattern is the literal term, or a /regular expression/, that must not
	// appear.
	Pattern string
	// Replacement is what to put in its place, or "" when only a human can say.
	Replacement string
	// AutoFix marks a replacement that is correct in every context the pattern can
	// match, and so is applied to the file. Without it the replacement is offered
	// as a suggestion for a reviewer to accept, because the right correction
	// depends on the sentence and a machine substitution would trade one error for
	// another.
	AutoFix bool
	Notes   string
	matcher *termMatcher
}

// termMatcher finds whole-word occurrences of a term, or the matches of an
// explicit regular expression.
//
// Go's \b is ASCII-only, so it does not see a word boundary after an accented
// letter — `\bestá\b` never matches "está". The boundaries here are therefore
// spelled out as Unicode classes, and the term itself is a capture group so a
// match can be located without the surrounding characters.
type termMatcher struct {
	re *regexp.Regexp
	// group is the capture group holding the term: 2 for a word pattern, 1 for a
	// raw regular expression that captures, 0 for one that does not.
	group int
	// literal is the lower-cased text every match must contain, or "" when there
	// is no such text. It exists only to skip the regular expression: a document
	// is checked against every rule of a language pack on every save, and a
	// substring test rules most of them out for the price of one scan.
	literal string
	// upperCase records that the pattern is itself written in capitals, which
	// turns off the acronym guard in find.
	upperCase bool
}

// compileTerm builds a matcher for a glossary cell.
//
// **Requires:** term is non-empty.
// **Ensures:** a term wrapped in slashes is compiled as a case-insensitive
// regular expression; anything else matches case-insensitively as a whole word,
// with Unicode-aware boundaries.
// **On an invalid regular expression:** returns nil, and the caller drops the rule.
func compileTerm(term string) *termMatcher {
	term = strings.TrimSpace(term)
	if term == "" {
		return nil
	}
	if len(term) > 2 && strings.HasPrefix(term, "/") && strings.HasSuffix(term, "/") {
		re, err := regexp.Compile("(?i)" + term[1:len(term)-1])
		if err != nil {
			return nil
		}
		// An expression that captures marks the offending span with its first
		// group, so a rule can require context it does not want to replace.
		group := 0
		if re.NumSubexp() >= 1 {
			group = 1
		}
		return &termMatcher{re: re, group: group}
	}
	re, err := regexp.Compile(`(?i)(^|[^\p{L}\p{N}_])(` + regexp.QuoteMeta(term) + `)($|[^\p{L}\p{N}_])`)
	if err != nil {
		return nil
	}
	return &termMatcher{re: re, group: 2, literal: strings.ToLower(term), upperCase: isAllCaps(term)}
}

// isAllCaps reports whether s contains a letter and no lower-case one.
func isAllCaps(s string) bool {
	hasLetter := false
	for _, r := range s {
		if unicode.IsLower(r) {
			return false
		}
		if unicode.IsLetter(r) {
			hasLetter = true
		}
	}
	return hasLetter
}

// withLiteral records the text a match must contain, for a matcher built from a
// regular expression that wraps a known word in context.
//
// **Requires:** every string the regular expression can match contains literal.
// **Ensures:** the matcher behaves identically, but is skipped outright for text
// that does not contain literal.
func (m *termMatcher) withLiteral(literal string) *termMatcher {
	if m != nil {
		m.literal = strings.ToLower(literal)
	}
	return m
}

// find returns the byte spans of every occurrence of the term in s.
//
// **Requires:** m is non-nil.
// **Ensures:** spans are in order and do not overlap; adjacent occurrences that
// share a separating character are both reported, because scanning resumes at the
// end of the term rather than at the end of the whole match; a zero-width match
// is never reported, so a pattern that can match the empty string finds nothing
// rather than everywhere; an occurrence written
// entirely in capitals is skipped unless the pattern is too, because in a document
// that is an acronym rather than the word — Spanish writes its IT department "TI",
// and rewriting that to "Usted" as an informal pronoun is worse than missing a
// real one.
func (m *termMatcher) find(s string) [][2]int {
	var spans [][2]int
	offset := 0
	for offset < len(s) {
		loc := m.re.FindStringSubmatchIndex(s[offset:])
		if loc == nil {
			break
		}
		start, end := loc[2*m.group], loc[2*m.group+1]
		if start < 0 {
			break
		}
		if end <= start {
			// A pattern that can match the empty string — an editor writing
			// /x*/ or /(foo)?/ — would otherwise report a zero-width hit that
			// ApplyTranslationFixes turns into an insertion at that offset.
			break
		}
		if m.upperCase || !isAllCaps(s[offset+start:offset+end]) {
			spans = append(spans, [2]int{offset + start, offset + end})
		}
		offset += end
	}
	return spans
}

// matches reports whether the term occurs in s.
func (m *termMatcher) matches(s string) bool {
	return m != nil && m.re.MatchString(s)
}

// Patterns used to pick the machine-checked tables out of a free-form guidance file.
var (
	reGuidanceHeading  = regexp.MustCompile(`(?i)^#{1,6}\s+(.*?)\s*$`)
	reGuidanceRegister = regexp.MustCompile(`(?im)^\s*register\s*:\s*(formal|informal)\s*$`)
	reGuidanceItalics  = regexp.MustCompile(`(?im)^\s*italics\s*:\s*(keep|translate)\s*$`)
	// The same said in a sentence, as people write it: "Use *usted*, never *tú*", "Do not
	// translate terms in italics". The line above wins where there is one.
	reFormalProse = regexp.MustCompile(`(?i)(formal register|formal throughout|` +
		`\buse\s+(?:the\s+)?(?:formal\s+)?["'“”«*]?usted\b|\bnever\s+["'“”«*]?tú\b)`)
	reItalicsProse = regexp.MustCompile(`(?i)\b(?:do\s+not|don['’]t|never)\s+translate\b[^.\n]*(?:\n[^\S\n]*[^\s.#|-][^.\n]*)?\bitalic`)
	// reKeepNames is a line that lists names: "Do not translate product names: Tideline, Quay."
	reKeepNames = regexp.MustCompile(`(?im)^\s*(?:[-*+]\s+)?(?:do\s+not|don['’]t|never)\s+translate\b[^:.\n]*:[ \t]*(\S.*)$`)
	reTableRow  = regexp.MustCompile(`^\s*\|(.*)\|\s*$`)
)

// ParseRules reads the rules in a guidance file:
//
//   - "register: formal" or "register: informal", alone on a line;
//   - "italics: keep", alone on a line;
//   - "Do not translate product names: Tideline, Quay", a list after a colon;
//   - under a heading with "preferred terms", a table of term, translation and notes;
//   - under a heading with "never use", a table of form, replacement and notes. A form
//     between slashes is a regular expression. One with a replacement is replaced, one
//     without is reported.
//
// The first two may also be sentences. Everything else is for the model alone.
//
// **Ensures:** a row that is empty, or whose expression does not compile, is left out;
// nothing changes the result later, so it may be shared.
func ParseRules(guidance, lang string) Rules {
	rules := Rules{Lang: lang}
	if m := reGuidanceRegister.FindStringSubmatch(guidance); m != nil {
		rules.Register = strings.ToLower(m[1])
	} else if reFormalProse.MatchString(guidance) {
		rules.Register = "formal"
	}
	if m := reGuidanceItalics.FindStringSubmatch(guidance); m != nil {
		rules.KeepItalics = strings.EqualFold(m[1], "keep")
	} else {
		rules.KeepItalics = reItalicsProse.MatchString(guidance)
	}
	for _, m := range reKeepNames.FindAllStringSubmatch(guidance, -1) {
		for _, name := range strings.Split(m[1], ",") {
			if name = strings.Trim(strings.TrimSpace(name), "*_.\"'`"); name != "" {
				rules.Names = append(rules.Names, name)
			}
		}
	}

	section := ""
	lines := strings.Split(guidance, "\n")
	for i, line := range lines {
		if h := reGuidanceHeading.FindStringSubmatch(line); h != nil {
			section = classifyGuidanceSection(h[1])
			continue
		}
		cells, ok := parseTableRow(line)
		if !ok || len(cells) < 2 || i+1 < len(lines) && isTableRule(lines[i+1]) {
			continue // not a row, or the header
		}
		switch section {
		case "terms":
			if rule, ok := newTermRule(cells); ok {
				rules.Terms = append(rules.Terms, rule)
			}
		case "forbidden":
			if rule, ok := newForbiddenRule(cells); ok {
				rules.Forbidden = append(rules.Forbidden, rule)
			}
		}
	}
	rules.Forbidden = append(rules.Forbidden, registerPack(lang, rules.Register)...)
	disableSelfAmplifyingFixes(rules.Forbidden)
	return rules
}

// knownWords are the words that are right in a translation though the source has them
// too: the names that stay, and the words of the terms the guidance asks for.
func (g Rules) knownWords() map[string]bool {
	known := map[string]bool{}
	add := func(text string) {
		for _, w := range reWordToken.FindAllString(text, -1) {
			known[strings.ToLower(w)] = true
		}
	}
	for _, name := range g.Names {
		add(name)
	}
	for _, rule := range g.Terms {
		add(rule.Target)
	}
	return known
}

// disableSelfAmplifyingFixes makes a rule whose replacement still matches it report and
// not replace: "app → mobile app" applied at every update of a page would write "mobile
// mobile app" the second time.
func disableSelfAmplifyingFixes(rules []ForbiddenRule) {
	for i := range rules {
		rule := &rules[i]
		if rule.AutoFix && rule.Replacement != "" && rule.matcher.matches(rule.Replacement) {
			rule.AutoFix = false
		}
	}
}

// classifyGuidanceSection maps a heading to the table it introduces, or "" when
// the heading introduces prose the parser ignores.
func classifyGuidanceSection(heading string) string {
	h := strings.ToLower(heading)
	switch {
	case strings.Contains(h, "preferred term"), strings.Contains(h, "required term"), strings.Contains(h, "terminology"):
		return "terms"
	case strings.Contains(h, "never use"), strings.Contains(h, "forbidden"), strings.Contains(h, "do not use"):
		return "forbidden"
	default:
		return ""
	}
}

// isTableRule reports whether a line is the rule below a table's header.
func isTableRule(line string) bool {
	return strings.Contains(line, "|") && reBlockTableSep.MatchString(line)
}

// parseTableRow splits a markdown table row into trimmed cells.
//
// **Requires:** nothing.
// **Ensures:** ok is false for a line that is not a table row, for the separator
// row, and for a row whose cells are all empty.
func parseTableRow(line string) ([]string, bool) {
	m := reTableRow.FindStringSubmatch(line)
	if m == nil {
		return nil, false
	}
	cells := strings.Split(m[1], "|")
	nonEmpty := false
	for i, c := range cells {
		cells[i] = strings.TrimSpace(c)
		if cells[i] != "" {
			nonEmpty = true
		}
	}
	if !nonEmpty || isTableRule(line) {
		return nil, false
	}
	return cells, true
}

// newTermRule builds a required-translation rule from a preferred-terms row; a row
// missing either side is none.
func newTermRule(cells []string) (TermRule, bool) {
	source, target := cells[0], cells[1]
	if source == "" || target == "" {
		return TermRule{}, false
	}
	rule := TermRule{Source: source, Target: target, matcher: compileTerm(source), targetMatcher: compileTerm(target)}
	if rule.matcher == nil || rule.targetMatcher == nil {
		return TermRule{}, false
	}
	if len(cells) > 2 {
		rule.Notes = cells[2]
	}
	return rule, true
}

// newForbiddenRule builds a forbidden-form rule from a "never use" row.
func newForbiddenRule(cells []string) (ForbiddenRule, bool) {
	pattern := cells[0]
	if pattern == "" {
		return ForbiddenRule{}, false
	}
	rule := ForbiddenRule{Pattern: pattern, matcher: compileTerm(pattern)}
	if rule.matcher == nil {
		return ForbiddenRule{}, false
	}
	if len(cells) > 1 {
		rule.Replacement = cells[1]
		// An editor who filled in the replacement column has said what to write
		// instead, so it is applied rather than suggested.
		rule.AutoFix = rule.Replacement != ""
	}
	if len(cells) > 2 {
		rule.Notes = cells[2]
	}
	return rule, true
}

// matchCase gives replacement the capitalisation of the text it replaces, so a
// substitution at the start of a sentence does not lower-case it.
//
// **Requires:** nothing.
// **Ensures:** when matched begins with an upper-case letter and replacement does
// not, the replacement's first letter is upper-cased; otherwise replacement is
// returned unchanged.
func matchCase(matched, replacement string) string {
	if matched == "" || replacement == "" {
		return replacement
	}
	first := []rune(matched)[0]
	if !unicode.IsUpper(first) {
		return replacement
	}
	out := []rune(replacement)
	out[0] = unicode.ToUpper(out[0])
	return string(out)
}

// TranslatesTerm reports whether the terms table has term, whatever its case and the
// markers around it. Such a term is translated even in italics that keep the rest:
// somebody wrote it down for that.
func (g Rules) TranslatesTerm(term string) bool {
	bare := normalizeTermKey(term)
	if bare == "" {
		return false
	}
	for _, rule := range g.Terms {
		if normalizeTermKey(rule.Source) == bare {
			return true
		}
	}
	return false
}

// requestsEmphasis reports whether the terms table writes a translation in bold or
// italics, which asks for it in the page.
func (g Rules) requestsEmphasis() bool {
	for _, rule := range g.Terms {
		if hasEmphasisMarkers(rule.Target) {
			return true
		}
	}
	return false
}

// hasEmphasisMarkers reports whether term begins or ends with "*" or "_".
func hasEmphasisMarkers(term string) bool {
	t := strings.TrimSpace(term)
	if t == "" {
		return false
	}
	return strings.ContainsAny(t[:1], "*_") || strings.ContainsAny(t[len(t)-1:], "*_")
}

// normalizeTermKey is term for comparing: lower case, without the markers around it and
// without the punctuation at its end, which people type inside italics as often as not.
func normalizeTermKey(term string) string {
	return strings.ToLower(strings.TrimRight(
		strings.Trim(strings.TrimSpace(term), "*_"), ".,:;!?"))
}
