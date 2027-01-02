package addition

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/ricochet2200/glimmer/editors"
)

// ErrNotSuggested is an edit that cannot be a pending suggestion: glimmer's editor holds
// them in paragraphs, headings and list items, not in tables or code, nor where the
// numbers of the items after it change.
var ErrNotSuggested = errors.New("the change cannot be shown as a suggestion")

// Suggest is what makes e of body, as pending suggestions on body by by, at now (Unix
// seconds).
//
// The editor turns a clash of two versions into suggestions (editors.ApplyIncoming), so
// it is given one: a version in which other words stand where the edit goes, which body
// took back and the edited text changed.
//
// **Ensures:** accepting them all makes the edited text and declining them body, as the
// editor writes both; each finds its place in body.
// **On an edit that cannot be suggested:** ErrNotSuggested.
func Suggest(body string, e Edit, by string, now int64) ([]editors.ReviewSuggestion, error) {
	old, text := body[e.From:e.To], e.Text
	if old == "" {
		// The new lines stand after the anchor's, whose line may end here or later.
		text = strings.TrimPrefix(text, "\n") + "\n"
		if e.From < len(body) {
			e.From++ // the end of the anchor's line
			if strings.HasPrefix(text, "\n") && body[e.From:] != "" && body[e.From] != '\n' {
				text += "\n" // a new paragraph before more text
			}
		} else {
			body += "\n"
			e.From++
		}
		e.To = e.From
	}
	after := body[:e.From] + text + body[e.To:]
	// With no line after it the editor takes the line before it for changed too.
	rest := body[e.To:]
	if strings.TrimSpace(rest) == "" {
		rest = "\n\nThe end.\n"
	}
	mine, theirs, base := body[:e.To]+rest, body[:e.From]+text+rest, body[:e.From]+standIn(text)+rest

	flavor := editors.MarkdownFlavor{}
	ed := editors.NewEditorFromSource("addition", mine, flavor)
	res, err := ed.ApplyIncoming(base, theirs, by)
	if err != nil {
		if errors.Is(err, editors.ErrClashNotShown) {
			err = ErrNotSuggested
		}
		return nil, err
	}
	sugs := ed.SavePoint().Review.Suggestions
	if res.Clashes == 0 || len(sugs) == 0 {
		return nil, fmt.Errorf("%w: it is only in how the text is written", ErrNotSuggested)
	}
	for i := range sugs {
		sugs[i].By, sugs[i].At, sugs[i].Updated = by, now, now
	}
	if err := check(body, after, sugs); err != nil {
		return nil, err
	}
	return sugs, nil
}

// check holds Suggest to what it ensures.
func check(body, after string, sugs []editors.ReviewSuggestion) error {
	flavor := editors.MarkdownFlavor{}
	norm := func(text string) string { return flavor.Serialize(flavor.Parse(text)) }
	ed := editors.NewEditorFromSource("check", body, flavor)
	if held := ed.LoadReview(editors.Review{Suggestions: slices.Clone(sugs)}); len(held.Suggestions) > 0 {
		return fmt.Errorf("%w: a suggestion has no place in the page", ErrNotSuggested)
	}
	if ed.Source() != norm(body) {
		return fmt.Errorf("%w: declining it would change the page", ErrNotSuggested)
	}
	var ids []string
	for _, s := range sugs {
		ids = append(ids, s.ID)
	}
	ed.AcceptSuggestion(ids...)
	if ed.Source() != norm(after) {
		return fmt.Errorf("%w: accepting it would make another text", ErrNotSuggested)
	}
	return nil
}

var prefixRE = regexp.MustCompile(`^[ \t]*(?:>[ \t]?)*(?:(?:[-*+]|\d{1,9}[.)])[ \t]+)?(?:#{1,6}[ \t]+)?`)

// standIn is text with other words, in lines of the same kinds.
func standIn(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) != "" {
			lines[i] = prefixRE.FindString(line) + fmt.Sprintf("standin%d", i)
		}
	}
	return strings.Join(lines, "\n")
}
