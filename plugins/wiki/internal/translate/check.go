package translate

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// Kind says what is wrong with a translation.
type Kind string

const (
	// Structure: the markdown is not the source's any more: a table column, a list
	// item, a link or an address is lost or invented.
	Structure Kind = "structure"
	// Untranslated: a block came back in the source language, word for word.
	Untranslated Kind = "untranslated"
	// LeftoverPhrase: a phrase of the source language in a translated block.
	LeftoverPhrase Kind = "leftover_phrase"
	// MissingTerm: the source uses a term the guidance translates, and the translation
	// does not use that word.
	MissingTerm Kind = "missing_term"
	// Forbidden: a form that the guidance, or the register it asks for, rules out.
	Forbidden Kind = "forbidden"
	// Emphasis: the translation stresses text that the source does not.
	Emphasis Kind = "emphasis"
	// MissingImage: the page shows an image file that is not there. The caller finds
	// these, for only it knows the files with LocalImages.
	MissingImage Kind = "missing_image"
)

// Damaging reports whether a page with this issue is broken: what it lost is not there
// for a reader to miss, so it is never written over a good page. Everything else is for
// a person to judge. That a block is in the source language is one of those: an address
// or a citation belongs there, and nothing can tell it from a block left out.
func (k Kind) Damaging() bool { return k == Structure }

// worthRetrying reports whether asking again may help. Words the model chose it will
// choose again.
func (k Kind) worthRetrying() bool {
	return k == Structure || k == Untranslated || k == Emphasis
}

// Issue is one thing found in a translation.
type Issue struct {
	Kind Kind
	// Line is the line in the translated file, front matter included, from 1.
	Line    int
	Message string
	// Target is the text in question, when there is one.
	Target string
	// Suggestion is what to write instead, "" when only a person can say.
	Suggestion string
	// SourceHint is where in the source it comes from: what to change there when the
	// model cannot keep the shape of it.
	SourceHint string
}

func (i Issue) String() string {
	if i.Suggestion != "" {
		return fmt.Sprintf("line %d: %s (suggest %q)", i.Line, i.Message, i.Suggestion)
	}
	return fmt.Sprintf("line %d: %s", i.Line, i.Message)
}

func filter(issues []Issue, keep func(Issue) bool) []Issue {
	var out []Issue
	for _, i := range issues {
		if keep(i) {
			out = append(out, i)
		}
	}
	return out
}

// Damaging are the issues that a page must not be written with.
func Damaging(issues []Issue) []Issue {
	return filter(issues, func(i Issue) bool { return i.Kind.Damaging() })
}

func retryable(issues []Issue) []Issue {
	return filter(issues, func(i Issue) bool { return i.Kind.worthRetrying() })
}

// onlyEmphasis reports whether there are issues and all are Emphasis.
func onlyEmphasis(issues []Issue) bool {
	return len(issues) > 0 && len(filter(issues, func(i Issue) bool { return i.Kind != Emphasis })) == 0
}

var (
	reWordToken = regexp.MustCompile(`[\p{L}][\p{L}\p{M}'’\-]*`)
	// reEmailAddress and reHTMLTag are names for machines, the same in every language.
	// The letter after "<" leaves "a < b and c > d" alone.
	reEmailAddress = regexp.MustCompile(`[\w.+-]+@[\w-]+(?:\.[\w-]+)+`)
	reHTMLTag      = regexp.MustCompile(`</?[A-Za-z][^<>\n]*>`)
)

const (
	// minLeftoverWordLength keeps short words, which many languages share, from joining
	// two shared words into a phrase.
	minLeftoverWordLength = 4
	// minLeftoverRunWords is how many words of the source language in a row are a
	// phrase. One is often a loan word, and no list of those is ever complete.
	minLeftoverRunWords = 3
	// minUntranslatedBlockWords is how many words a block needs before being the same
	// in both languages means that it was left out. "Tide 2" is the same in many.
	minUntranslatedBlockWords = 4
)

// proseBlockKinds are the blocks whose text a translation changes.
var proseBlockKinds = map[BlockKind]bool{
	BlockParagraph: true, BlockHeading: true, BlockList: true, BlockTable: true, BlockQuote: true,
}

// machineBlockKinds are the blocks with nothing to translate. The label of a reference
// definition looks like a word, but links find it by that name.
var machineBlockKinds = map[BlockKind]bool{
	BlockCodeFence: true, BlockIndentedCode: true, BlockRefDefs: true, BlockThematic: true,
}

// Check compares a translated file with its source.
//
// **Requires:** both are whole files; rules came from ParseRules for the language of
// translated.
// **Ensures:** the issues are in the order of their lines, which are translated's. None
// means that every check passed.
func Check(source, translated string, rules Rules) []Issue {
	srcFM, srcBody := SplitMatter(source)
	transFM, transBody := SplitMatter(translated)
	offset := strings.Count(transFM, "\n")

	_, srcBlocks := SplitBlocks(srcBody)
	_, transBlocks := SplitBlocks(transBody)

	var issues []Issue
	if len(srcBlocks) != len(transBlocks) {
		issues = append(issues, Issue{
			Kind: Structure,
			Line: offset + 1,
			Message: fmt.Sprintf("the translation has %d blocks where the source has %d: something was added, merged or left out",
				len(transBlocks), len(srcBlocks)),
		})
	} else {
		issues = append(issues, checkBlocks(srcBlocks, transBlocks, offset, rules)...)
	}
	issues = append(issues, checkMarkers(srcBody, transBody, offset)...)
	issues = append(issues, checkDestinations(srcBody, transBody, offset)...)
	issues = append(issues, checkForbidden(transBody, offset, rules)...)
	issues = append(issues, checkRequiredTerms(srcFM+srcBody, transFM+transBody, rules)...)

	sort.SliceStable(issues, func(a, b int) bool { return issues[a].Line < issues[b].Line })
	return issues
}

// checkBlocks compares two lists of blocks of the same length, pair by pair.
func checkBlocks(srcBlocks, transBlocks []Block, offset int, rules Rules) []Issue {
	var issues []Issue
	known := rules.knownWords()
	for i, src := range srcBlocks {
		trans := transBlocks[i]
		line := offset + trans.Line

		for _, diff := range signatureOf(src).withoutMarkers().diff(signatureOf(trans).withoutMarkers()) {
			issues = append(issues, Issue{
				Kind:       Structure,
				Line:       line,
				Message:    fmt.Sprintf("%s in the %s that starts here", diff, src.Kind),
				SourceHint: firstLine(src.Text),
			})
		}
		if added := countEmphasis(trans.Text) - countEmphasis(src.Text); added > 0 && !rules.requestsEmphasis() {
			issues = append(issues, Issue{
				Kind:       Emphasis,
				Line:       line,
				Target:     anchorTarget(src.Kind, trans.Text),
				Message:    fmt.Sprintf("this %s has more bold or italic text than the source (%d more)", src.Kind, added),
				SourceHint: firstLine(src.Text),
			})
		}
		if !proseBlockKinds[src.Kind] {
			continue
		}
		srcText := blankEmphasis(blankMachineText(src.Text))
		transText := blankEmphasis(blankMachineText(trans.Text))
		if normalizeBlockText(src.Text) == normalizeBlockText(trans.Text) &&
			countWords(srcText) >= minUntranslatedBlockWords {
			issues = append(issues, Issue{
				Kind:       Untranslated,
				Line:       line,
				Target:     anchorTarget(src.Kind, trans.Text),
				Message:    fmt.Sprintf("this %s is the same as in the source: it was not translated", src.Kind),
				SourceHint: firstLine(src.Text),
			})
			continue // each of its words is left over: one issue says it
		}
		issues = append(issues, checkLeftoverPhrases(srcText, transText, line, rules.Lang, known)...)
	}
	return issues
}

// checkLeftoverPhrases reports the phrases of the source language in a block that is
// translated otherwise: minLeftoverRunWords words in a row, on one line, that are in the
// source or are English words no other language has. A phrase in capitals throughout is
// a name.
//
// **Requires:** both texts went through blankMachineText, which keeps the positions.
func checkLeftoverPhrases(srcText, transText string, blockLine int, lang string, known map[string]bool) []Issue {
	if !leftoverCheckEnabled(lang) {
		return nil
	}
	sourceWords := make(map[string]bool)
	for _, w := range reWordToken.FindAllString(srcText, -1) {
		sourceWords[strings.ToLower(w)] = true
	}
	type token struct {
		start, end    int
		shared, lower bool
	}
	var tokens []token
	for _, at := range reWordToken.FindAllStringIndex(transText, -1) {
		word := transText[at[0]:at[1]]
		lower := strings.ToLower(word)
		shared := !known[lower] && (englishFunctionWords[lower] ||
			(len([]rune(lower)) >= minLeftoverWordLength && sourceWords[lower]))
		tokens = append(tokens, token{at[0], at[1], shared, startsLower(word)})
	}

	var issues []Issue
	for i := 0; i < len(tokens); {
		if !tokens[i].shared {
			i++
			continue
		}
		j, hasLower := i, tokens[i].lower
		for j+1 < len(tokens) && tokens[j+1].shared &&
			!strings.Contains(transText[tokens[j].end:tokens[j+1].start], "\n") {
			j++
			hasLower = hasLower || tokens[j].lower
		}
		if j-i+1 >= minLeftoverRunWords && hasLower {
			run := transText[tokens[i].start:tokens[j].end]
			issues = append(issues, Issue{
				Kind:    LeftoverPhrase,
				Line:    blockLine + strings.Count(transText[:tokens[i].start], "\n"),
				Target:  run,
				Message: fmt.Sprintf("%q looks untranslated", run),
			})
		}
		i = j + 1
	}
	return issues
}

// The addresses that mask keeps from the model; group 2 is the address.
var (
	reDestImage  = regexp.MustCompile(`(!\[(?:[^\]\\]|\\.)*\]\(\s*)(<[^>\n]*>|[^)\s]+)`)
	reDestLink   = regexp.MustCompile(`((?:^|[^!])\[[^\]]*\]\(\s*)(<[^>\n]*>|[^)\s]+)`)
	reDestRefDef = regexp.MustCompile(`(?m)^(\s*\[[^\]]+\]:\s*)(\S+)`)
	reDestBare   = regexp.MustCompile(`()(https?://[^\s)>\]]+)`)
)

// checkDestinations reports the addresses that are not the source's, in whatever order,
// for another language may put a link elsewhere in its sentence. A model never sees an
// address, but it may write one it made up in place of a marker, and a page of invented
// links has as many links as before.
func checkDestinations(source, translated string, offset int) []Issue {
	var issues []Issue
	for _, d := range []struct {
		name string
		re   *regexp.Regexp
	}{
		{"link", reDestLink}, {"image", reDestImage},
		{"reference definition", reDestRefDef}, {"URL", reDestBare},
	} {
		src, trans := countDestinations(source, d.re), countDestinations(translated, d.re)
		for _, target := range sortedKeys(src) {
			if n, got := src[target], trans[target]; got < n {
				issues = append(issues, Issue{
					Kind:       Structure,
					Line:       offset + 1,
					SourceHint: shorten(target, 70),
					Message: fmt.Sprintf("the %s address %s is %d times in the source and %d times in the translation",
						d.name, shorten(target, 70), n, got),
				})
			}
		}
		for _, target := range sortedKeys(trans) {
			if src[target] == 0 {
				issues = append(issues, Issue{
					Kind:    Structure,
					Line:    offset + 1,
					Target:  shorten(target, 70),
					Message: fmt.Sprintf("the translation has a %s address that the source does not: %s", d.name, shorten(target, 70)),
				})
			}
		}
	}
	return issues
}

// countDestinations counts the addresses re finds. Data counts by its beginning, and a
// bare URL without the punctuation that ends its sentence.
func countDestinations(s string, re *regexp.Regexp) map[string]int {
	out := map[string]int{}
	for _, m := range re.FindAllStringSubmatch(s, -1) {
		d := strings.Trim(strings.TrimSpace(m[2]), "<>")
		if i := strings.Index(d, ";base64,"); i >= 0 && len(d) > i+24 {
			d = d[:i+24]
		}
		if re == reDestBare {
			d = strings.TrimRight(d, ".,;:!?")
		}
		if d != "" {
			out[d]++
		}
	}
	return out
}

func sortedKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// shorten cuts s to at most limit bytes, never inside a character.
func shorten(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && s[limit]&0xC0 == 0x80 {
		limit--
	}
	return s[:limit] + "…"
}

// checkMarkers reports the markers of mask that are still in a finished translation:
// what they stood for is gone. One that the source has too is the page's own text.
func checkMarkers(source, body string, offset int) []Issue {
	var issues []Issue
	for _, at := range markerRe.FindAllStringIndex(body, -1) {
		marker := body[at[0]:at[1]]
		if strings.Contains(source, marker) {
			continue
		}
		issues = append(issues, Issue{
			Kind:    Structure,
			Line:    offset + 1 + strings.Count(body[:at[0]], "\n"),
			Target:  marker,
			Message: fmt.Sprintf("%s was left by the translation: the code, link or image it stood for is lost", marker),
		})
	}
	return issues
}

// checkForbidden reports the forms the rules rule out, outside code and addresses.
func checkForbidden(body string, offset int, rules Rules) []Issue {
	if len(rules.Forbidden) == 0 {
		return nil
	}
	scan := newScanText(body)
	var issues []Issue
	for _, rule := range rules.Forbidden {
		if !scan.mayMatch(rule.matcher) {
			continue
		}
		for _, at := range rule.matcher.find(scan.text) {
			found := body[at[0]:at[1]]
			message := fmt.Sprintf("%q should not be in %s", found, LanguageName(rules.Lang))
			if rule.Notes != "" {
				message += ": " + rule.Notes
			}
			issues = append(issues, Issue{
				Kind:       Forbidden,
				Line:       offset + 1 + strings.Count(scan.text[:at[0]], "\n"),
				Target:     found,
				Message:    message,
				Suggestion: matchCase(found, rule.Replacement),
			})
		}
	}
	return issues
}

// checkRequiredTerms reports the terms the source uses whose translation is nowhere in
// the page, at line 1: a word that is missing has no line.
func checkRequiredTerms(source, translated string, rules Rules) []Issue {
	if len(rules.Terms) == 0 {
		return nil
	}
	src, trans := newScanText(source), newScanText(translated)
	var issues []Issue
	for _, rule := range rules.Terms {
		if !src.mayMatch(rule.matcher) || !rule.matcher.matches(src.text) {
			continue
		}
		if trans.mayMatch(rule.targetMatcher) && rule.targetMatcher.matches(trans.text) {
			continue
		}
		message := fmt.Sprintf("the source uses %q, which the guidance translates as %q, and that is not in the page",
			rule.Source, rule.Target)
		if rule.Notes != "" {
			message += " (" + rule.Notes + ")"
		}
		issues = append(issues, Issue{
			Kind:       MissingTerm,
			Line:       1,
			Target:     rule.Source,
			Message:    message,
			Suggestion: rule.Target,
		})
	}
	return issues
}

// applyFixes replaces the forbidden forms that have one right replacement
// (ForbiddenRule.AutoFix). Front matter, code and addresses are left alone.
//
// **Ensures:** applying it again changes nothing.
func applyFixes(translated string, rules Rules) (string, []Issue) {
	fm, body := SplitMatter(translated)
	offset := strings.Count(fm, "\n")
	scan := newScanText(body)

	var applied []Issue
	for _, rule := range rules.Forbidden {
		if !rule.AutoFix || rule.Replacement == "" || !scan.mayMatch(rule.matcher) {
			continue
		}
		spans := rule.matcher.find(scan.text)
		if len(spans) == 0 {
			continue
		}
		for i := len(spans) - 1; i >= 0; i-- { // from the end, so that the others stay where they are
			at := spans[i]
			found := body[at[0]:at[1]]
			replacement := matchCase(found, rule.Replacement)
			applied = append(applied, Issue{
				Kind:    Forbidden,
				Line:    offset + 1 + strings.Count(scan.text[:at[0]], "\n"),
				Target:  found,
				Message: fmt.Sprintf("replaced %q with %q: %s", found, replacement, rule.Notes),
			})
			body = body[:at[0]] + replacement + body[at[1]:]
		}
		scan = newScanText(body)
	}
	sort.SliceStable(applied, func(a, b int) bool { return applied[a].Line < applied[b].Line })
	return fm + body, applied
}

// stripInventedEmphasis takes away the bold or italics a model puts around the terms it
// was given, where the source has the term plain. Where italics mean "keep this", such
// text would never be translated again.
func stripInventedEmphasis(source, translated string, rules Rules) string {
	for _, rule := range rules.Terms {
		if rule.Target == "" || hasEmphasisMarkers(rule.Target) ||
			!strings.Contains(strings.ToLower(source), strings.ToLower(rule.Source)) ||
			emphasised(source, rule.Source) {
			continue
		}
		translated = stripEmphasisAround(translated, rule.Target)
	}
	return translated
}

// emphasised reports whether term stands between markers of emphasis in s.
func emphasised(s, term string) bool {
	return regexp.MustCompile(`(?i)[*_]\s*` + regexp.QuoteMeta(term) + `[.,:;!?]*\s*[*_]`).MatchString(s)
}

// stripEmphasisAround removes a pair of equal markers around term.
func stripEmphasisAround(s, term string) string {
	re := regexp.MustCompile(`(?i)([*_])(` + regexp.QuoteMeta(term) + `)([*_])`)
	return re.ReplaceAllStringFunc(s, func(m string) string {
		if g := re.FindStringSubmatch(m); g[1] == g[3] {
			return g[2]
		}
		return m
	})
}

// scanText is a text to look for rules in: blankMachineText of it, and that in lower
// case, by which most rules are ruled out without their regular expression.
type scanText struct{ text, lower string }

func newScanText(s string) scanText {
	blanked := blankMachineText(s)
	return scanText{text: blanked, lower: strings.ToLower(blanked)}
}

func (t scanText) mayMatch(m *termMatcher) bool {
	return m.literal == "" || strings.Contains(t.lower, m.literal)
}

// blankMachineText puts spaces in place of everything that is not prose: code, HTML
// tags and icons, data, addresses, titles, e-mail addresses and markers.
//
// **Ensures:** the result is as long as s and has its line breaks, so a position in one
// is the position in the other.
func blankMachineText(s string) string {
	s = replaceFences(s, blankText)
	for _, re := range []*regexp.Regexp{reIconSpan, reHTMLTag, reDataURIAngle, reDataURIBare, reInlineCode} {
		s = re.ReplaceAllStringFunc(s, blankText)
	}
	s = replaceGroup(s, reInlineLink, 2, blankText)
	s = replaceGroup(s, reRefDefURL, 2, blankText)
	s = replaceGroup(s, reLinkTitle, 1, blankText)
	for _, re := range []*regexp.Regexp{reBareURL, reEmailAddress, markerRe} {
		s = re.ReplaceAllStringFunc(s, blankText)
	}
	return s
}

// emphasisPatterns find bold, then italics, each with the text in group 2. Italics must
// begin and end with something other than a space, or the bullet of "* *Label*" would
// open them.
var emphasisPatterns = []*regexp.Regexp{
	regexp.MustCompile(`()\*\*([^\n]+?)\*\*`),
	regexp.MustCompile(`()__([^\n]+?)__`),
	regexp.MustCompile(`(^|[^*\w])\*([^*\s][^*\n]*[^*\s]|[^*\s])\*`),
	regexp.MustCompile(`(^|[^_\w])_([^_\s][^_\n]*[^_\s]|[^_\s])_`),
}

// countEmphasis counts the bold and italic spans, each once.
func countEmphasis(s string) int {
	n := 0
	for _, re := range emphasisPatterns {
		n += len(re.FindAllStringIndex(s, -1))
		s = replaceGroup(s, re, 2, blankText)
	}
	return n
}

// blankEmphasis blanks what is bold or italic. That is often a label kept in the source
// language on purpose, and there may be a dozen on a page.
func blankEmphasis(s string) string {
	for _, re := range emphasisPatterns {
		s = replaceGroup(s, re, 2, blankText)
	}
	return s
}

// blankText is as many spaces as s has bytes, with its line breaks.
func blankText(s string) string {
	out := []byte(s)
	for i, b := range out {
		if b != '\n' {
			out[i] = ' '
		}
	}
	return string(out)
}

func countWords(text string) int { return len(reWordToken.FindAllString(text, -1)) }

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return strings.TrimSpace(line)
}

// anchorTarget is the first line of a block without the markers of the block ("- ",
// "## ", "> "), of a table the first cell with text. It is what a suggestion is put on:
// text that is the same in the file and in an editor, which draws the markers.
func anchorTarget(kind BlockKind, text string) string {
	line := firstLine(text)
	if kind == BlockTable {
		for _, cell := range strings.Split(line, "|") {
			if c := strings.TrimSpace(cell); c != "" && !reBlockTableSep.MatchString(c) {
				return c
			}
		}
		return line
	}
	for {
		stripped := line
		if m := reSigHeading.FindString(line); m != "" {
			stripped = strings.TrimPrefix(line, m)
		} else if strings.HasPrefix(line, ">") {
			stripped = line[1:]
		} else if m := reBlockListItem.FindStringSubmatch(line); m != nil {
			stripped = line[len(m[1])+len(m[2]):]
		}
		stripped = strings.TrimSpace(stripped)
		if stripped == "" || stripped == line {
			return line
		}
		line = stripped
	}
}

func startsLower(word string) bool {
	for _, r := range word {
		return unicode.IsLower(r)
	}
	return false
}
