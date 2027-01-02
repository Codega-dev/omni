package translate

import "strings"

// wordSet makes a set of the words of s.
func wordSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(s) {
		out[w] = true
	}
	return out
}

// englishFunctionWords are English words that are no word of another language a page is
// likely to be translated into, so one of them in a translation was left there. Words
// that are ("was" and "will" in German, "come" in Italian, "has" in Spanish) are not
// among them.
var englishFunctionWords = wordSet(`the and with from this that these those would should
	could must have been were your you they their there which when where what while into
	than then them about after before between because through during however therefore only
	both each such very more most other another please click select ensure following above
	below using used make need needs want allow allows provide provides must-have`)

// leftoverCheckLanguages are the languages in which a phrase made of words of an English
// source is a phrase left in English. Of French it is not so: it writes too many of the
// words the same (section, page, menu, image, version, document).
var leftoverCheckLanguages = []string{"es", "de", "pt", "it"}

// leftoverCheckEnabled reports whether checkLeftoverPhrases is any good for lang; the
// region does not matter.
func leftoverCheckEnabled(lang string) bool {
	base, _, _ := strings.Cut(strings.ToLower(strings.ReplaceAll(lang, "-", "_")), "_")
	for _, l := range leftoverCheckLanguages {
		if l == base {
			return true
		}
	}
	return false
}
