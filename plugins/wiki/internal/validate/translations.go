package validate

import (
	"fmt"

	"example.com/omni-plugin-wiki/internal/translate"
)

// translationFinding says that the translation at p is not built as the default
// language's page is: it has other blocks, or a block has other items, columns, links or
// images. Something was left out or added, in the translation or since in the page.
//
// It is one warning at the first place, whatever the number, and holds nothing up: it is
// for a person to say which of the two pages is right.
//
// **Ensures:** ok is false for a page that is not a translation, or that the default
// language does not have.
func (v *View) translationFinding(p string, pg *Parsed) (f Finding, ok bool) {
	l := v.languages()
	if len(l.Codes) < 2 || l.Of(v.has, p) == "" {
		return Finding{}, false
	}
	at := l.In(v.has, l.Codes[0], p)
	source := v.page(at)
	if at == p || source == nil {
		return Finding{}, false
	}
	// The bodies have the front matter's lines, blank, so a line is the file's.
	more := 0
	for _, i := range translate.Check(string(source.body), string(pg.body), translate.Rules{}) {
		if i.Kind != translate.Structure {
			continue
		}
		if ok {
			more++
			continue
		}
		f, ok = Finding{Severity: SeverityWarning, Code: CodeTranslationDiffers, Anchor: Anchor{Kind: AnchorFile},
			Line: i.Line, Message: fmt.Sprintf("This is not built as %s is: %s", at, i.Message)}, true
	}
	if more > 0 {
		f.Message += fmt.Sprintf(" (and %d more)", more)
	}
	f.Message += "."
	return f, ok
}
