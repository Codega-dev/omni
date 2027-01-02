package main

import (
	"context"
	"slices"
	"strings"
	"unicode/utf8"

	"example.com/omni-plugin-wiki/internal/review"
	"example.com/omni-plugin-wiki/internal/translate"
	"github.com/ricochet2200/glimmer/editors"
)

// This file puts what a translation's check found into the page's review: a comment on
// the words in question, for whoever reads the draft to answer or close. The findings
// are for a person to judge (an address may well stay in English), so they are no errors
// and hold no publish up. They are comments of the person who had the page translated,
// marked as the check's.

// findingID begins the id of every such comment, so that translating the page again
// replaces them.
const findingID = "translation-"

// findingPrefix begins their text.
const findingPrefix = "Translation check: "

// reviewTranslation makes res's issues the check's comments on file in draft, in place
// of those of the last translation. Comments of people stay, and so does a finding
// somebody has replied to.
func (s *server) reviewTranslation(ctx context.Context, draft, file string, res translate.Result) error {
	if _, err := s.draftFiles(); err != nil || !canReview(file) {
		return nil // no reviews here
	}
	st, err := s.readMeta(ctx, draft, reviewFile(reviewDir, file))
	if err != nil {
		return err
	}
	now, err := review.Parse(st.Files[reviewFile(reviewDir, file)])
	if err != nil {
		return err
	}
	sent := editors.Review{Comments: findings(res.Text, res.Issues), Removed: map[string]int64{}}
	for _, t := range now.Comments {
		if strings.HasPrefix(t.ID, findingID) && len(t.Replies) == 0 {
			sent.Removed[t.ID] = 1 // the review stamps the time
		}
	}
	if len(sent.Comments)+len(sent.Removed) == 0 {
		return nil
	}
	who, err := s.reviewer(ctx, true)
	if err != nil {
		return err
	}
	defer s.lockReview(draft)()
	_, wrote, err := s.writeReviews(ctx, draft, []reviewChange{{path: file, sent: &sent}}, who)
	if err == nil && wrote {
		s.announce(draft, "", []string{file})
	}
	return err
}

// maxFindings bounds the comments one translation gets.
const maxFindings = 50

// findings are issues as comments on the page text.
//
// **Ensures:** each is on the words it is about where those are in one place in the page,
// if need be told apart by the words around them, and otherwise on the whole page.
func findings(text string, issues []translate.Issue) []editors.ReviewThread {
	var out []editors.ReviewThread
	issues = issues[:min(len(issues), maxFindings)]
	_, body := translate.SplitMatter(text)
	lines := strings.Split(text, "\n")
	for _, i := range issues {
		t := editors.ReviewThread{ID: findingID + newUUID(), Text: findingPrefix + i.Message, Open: true, Anchor: editors.ReviewAnchor{Block: "doc"}}
		if i.Line >= 1 && i.Line <= len(lines) {
			for _, around := range []int{0, 12, 40} {
				a, ok := quoteIn(lines[i.Line-1], i.Target, around)
				if !ok {
					break
				}
				if stands(body, a) {
					t.Anchor = a
					break
				}
			}
		}
		out = append(out, t)
	}
	return out
}

// quoteIn is target as it stands in line, with around characters on both sides, all
// without the marks of markdown.
func quoteIn(line, target string, around int) (editors.ReviewAnchor, bool) {
	marks := strings.NewReplacer("**", "", "__", "", "*", "", "`", "")
	line, target = marks.Replace(line), strings.TrimSpace(marks.Replace(target))
	before, after, ok := strings.Cut(line, target)
	if !ok || target == "" {
		return editors.ReviewAnchor{}, false
	}
	b, a := []rune(before), []rune(after)
	return editors.ReviewAnchor{Before: string(b[max(0, len(b)-around):]), Quote: target, After: string(a[:min(around, len(a))])}, utf8.ValidString(target)
}

// stands reports whether an editor that opens body finds the anchor's place.
func stands(body string, a editors.ReviewAnchor) bool {
	_, held := editors.ApplyReview(editors.MarkdownFlavor{}.Parse(body), editors.Review{Comments: []editors.ReviewThread{{ID: "x", Anchor: a}}})
	return !slices.ContainsFunc(held.Comments, func(t editors.ReviewThread) bool { return t.ID == "x" })
}
