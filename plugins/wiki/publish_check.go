package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"path"
	"strings"
	"time"

	"example.com/omni-plugin-wiki/internal/validate"
)

// publishCheck is wiki.draft.publish_check's answer.
type publishCheck struct {
	Draft string `json:"draft"`
	Head  string `json:"head"`
	Trunk string `json:"trunk"`
	// Behind: something was published since the draft began or last took it in.
	Behind    bool          `json:"behind"`
	NewErrors []pathFinding `json:"new_errors"`
	// Suggestions are the pages with undecided suggested edits, which stop a
	// publish, and CommentsOpen the open threads, which go with the draft.
	Suggestions     []pendingPage      `json:"suggestions"`
	CommentsOpen    int                `json:"comments_open"`
	Unsigned        []unsignedPage     `json:"unsigned"`
	MinorCorrection minorOut           `json:"minor_correction"`
	Translations    []staleTranslation `json:"stale_translations"`
	// ChangeLogs are the guides a publish asks about (changeLogGate).
	ChangeLogs []owedLog    `json:"change_logs,omitempty"`
	Schedule   *scheduleOut `json:"schedule,omitempty"`
	// CanSchedule: this server can publish at a set time.
	CanSchedule bool `json:"can_schedule"`
}

// staleTranslation is a translation that publishing leaves behind its page.
type staleTranslation struct {
	Path     string `json:"path"`
	Lang     string `json:"lang"`
	LangName string `json:"lang_name"`
	Of       string `json:"of"`
}

// draftPublishCheck is wiki.draft.publish_check: what a person should know before
// publishing a draft, in one answer and without changing anything.
//
// Request: { draft }. Answer: publishCheck. new_errors, suggestions, unsigned
// and change_logs are what wiki.draft.publish would refuse now. It may refuse for more once it
// has merged what was published since: this looks at the draft as it is.
// stale_translations stop nothing: the pages in other languages of a page in the
// default language that the draft changes, when it does not change them too.
//
// With { rows: true } and publishChoices it answers for the page draft_publish.glimmer.go
// instead: see publishRows.
//
// **Requires:** draft existing; the git backend.
// **Ensures:** nothing is written.
// **On error:** a malformed request, an unknown draft, or a git or record failure.
func (s *server) draftPublishCheck(ctx context.Context, body []byte) ([]byte, error) {
	draft, err := draftArg(body)
	if err != nil {
		return nil, err
	}
	var page struct {
		Rows bool `json:"rows"`
		publishChoices
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, err
	}
	if err := s.needDrafts(); err != nil {
		return nil, err
	}
	chk, err := s.checkDraft(ctx, draft, nil, nil)
	if err != nil {
		return nil, err
	}
	tally, err := s.tallyReviews(ctx, draft)
	if err != nil {
		return nil, err
	}
	d, err := s.signsAt(ctx, chk.trees)
	if err != nil {
		return nil, err
	}
	out := publishCheck{
		Draft: draft, Head: chk.head, Trunk: chk.trunk, Behind: chk.trees.changes.Base != chk.trunk,
		NewErrors: append([]pathFinding{}, newErrors(chk.result)...), Suggestions: append([]pendingPage{}, tally.pending...),
		CommentsOpen: tally.open, Unsigned: []unsignedPage{},
		Translations: s.staleTranslations(chk.trees),
	}
	var pages []signPageOut
	for i := range d.pages {
		p := &d.pages[i]
		if p.State.Satisfied {
			continue
		}
		c, err := s.correction(ctx, d, p)
		if err != nil {
			return nil, err
		}
		u := d.unsignedOf(p, false)
		u.Correction = refusalsOut(c)
		out.Unsigned = append(out.Unsigned, u)
		pages = append(pages, signPageOut{MinorCorrection: &minorOut{Possible: c.Allowed()}})
	}
	out.MinorCorrection = d.minorCorrection(pages)
	if s.guideChangeLog {
		if out.ChangeLogs, err = s.owedLogs(ctx, chk.trees); err != nil {
			return nil, err
		}
	}
	if s.schedules != nil {
		row, err := s.schedules.Of(ctx, draft)
		switch {
		case err == nil:
			out.CanSchedule, out.Schedule = true, s.scheduleOutOf(ctx, row, chk.head)
		case !errors.Is(err, errSchedulesUnavailable):
			log.Print(err) // the draft can still be published
		}
	}
	if page.Rows {
		return json.Marshal(publishRows(out, s.offered(ctx).Publish, s.behindIn(ctx, draft), s.titled(ctx, draft), page.publishChoices, time.Now()))
	}
	return json.Marshal(out)
}

// staleTranslations are the translations publishing t leaves behind.
func (s *server) staleTranslations(t draftTrees) []staleTranslation {
	out := []staleTranslation{}
	l := languagesOf(s.scope)
	if len(l.Codes) < 2 {
		return out
	}
	files := t.tree.Files()
	has := func(p string) bool { return files[p] != "" }
	mine := map[string]bool{}
	for _, f := range t.changes.Files {
		mine[f.Path] = true
	}
	names := map[string]string{}
	for _, w := range wikiLanguages(l) {
		names[w.Code] = w.Name
	}
	for _, f := range visibleChanges(t.changes) {
		if f.Status != "M" || path.Ext(f.Path) != ".md" || !isDefaultLanguage(l, has, f.Path) {
			continue
		}
		for _, code := range l.Codes[1:] {
			if at := l.In(has, code, f.Path); at != "" && at != f.Path && !mine[at] {
				out = append(out, staleTranslation{Path: at, Lang: code, LangName: names[code], Of: f.Path})
			}
		}
	}
	return out
}

func isDefaultLanguage(l validate.Languages, has func(string) bool, file string) bool {
	return strings.EqualFold(l.Of(has, file), l.Codes[0])
}
