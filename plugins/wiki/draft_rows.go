package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// draftWindow is what the page draft_list.glimmer.go asks wiki.drafts.list for. Wanted is
// the draft that somebody follows a link to: it comes first, and open.
type draftWindow struct {
	Wanted string `json:"wanted"`
	plugin.Window
}

// draftCards is what the page draft_list.glimmer.go shows. Title, Hint and Action are said
// in place of the drafts when there are none.
type draftCards struct {
	None   bool   `json:"none"`
	Listed bool   `json:"listed"`
	Title  string `json:"title"`
	Hint   string `json:"hint"`
	Action string `json:"action"`
	plugin.Rows
}

// cardsOf has a card for each draft. Its record says how the draft is doing (who, errors)
// and what the caller can do with it: can_edit, can_publish, and can_discard, which is a publisher's
// or, of an editor's own draft, the editor's.
func (s *server) cardsOf(ctx context.Context, drafts []draftRow, w draftWindow) draftCards {
	can := s.offered(ctx)
	id, _ := plugin.IdentityFromContext(ctx)
	if i := slices.IndexFunc(drafts, func(d draftRow) bool { return w.Wanted != "" && d.ID == w.Wanted }); i > 0 {
		wanted := drafts[i]
		drafts = slices.Insert(slices.Delete(slices.Clone(drafts), i, i+1), 0, wanted)
	}
	out := draftCards{None: len(drafts) == 0, Listed: len(drafts) > 0, Title: "No drafts",
		Hint: "A draft holds changes to pages until somebody publishes them."}
	if can.Edit {
		out.Action = "New draft"
	}
	part, total := plugin.Cut(drafts, w.Window)
	out.Rows = plugin.Rows{Rows: make([]plugin.Row, len(part)), Total: total}
	for i, d := range part {
		errs := ""
		if d.Errors != nil && *d.Errors > 0 {
			errs = numbered(*d.Errors, "error")
		}
		open := d.ID == w.Wanted
		out.Rows.Rows[i] = plugin.Row{Key: d.ID, Label: cmp.Or(d.Name, d.ID), Record: map[string]any{
			"who": d.told(w.Window), "errors": errs, "after": w.Offset+i > 0, "open": open, "closed": !open,
			"can_edit": can.Edit, "can_publish": can.Publish, "can_discard": can.Publish || can.Edit && isCreator(d.Creator, id), "signed": d.Signatures != nil && d.Signatures.Needed,
		}}
	}
	return out
}

// offered is what a page offers the caller. When that cannot be read its buttons are
// missing; the handlers decide.
func (s *server) offered(ctx context.Context) wikiAccess {
	all, err := accessTo(ctx, []*server{s})
	if err != nil {
		log.Printf("wiki: what the caller may do: %v", err)
		return wikiAccess{}
	}
	return all[0]
}

// clock is a time of an answer as a person reads it. What is none, such as a day, stays.
func clock(at string, w plugin.Window) string {
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return at
	}
	return w.Time(t).Format("2006-01-02 15:04")
}

func numbered(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

// told says who made a draft and how it is doing, apart from its errors.
func (d draftRow) told(w plugin.Window) string {
	made := "Made by " + cmp.Or(d.CreatorName, d.Creator, "somebody")
	if d.Created != "" {
		made += ", " + clock(d.Created, w)
	}
	parts := []string{made}
	say := func(s string) { parts = append(parts, s) }
	if who := cmp.Or(d.AssigneeName, d.Assignee); who != "" {
		say("Assigned to " + who)
	}
	switch {
	case d.Errors == nil:
		say("Not checked")
	case *d.Errors == 0:
		say("No errors")
	}
	if g := d.Signatures; g != nil && g.Needed {
		switch n := g.People + g.AnyOf; {
		case !g.Waiting:
			say("Signed")
		case n > 0:
			say(numbered(n, "signature") + " missing")
		default:
			say("Signatures missing")
		}
	}
	if r := d.Review; r != nil {
		switch { // the two halves of a replacement are counted, which people see as one
		case r.Suggestions == 1:
			say("1 suggestion to settle")
		case r.Suggestions > 1:
			say("Suggestions to settle")
		}
		if r.Unreadable > 0 {
			say(numbered(r.Unreadable, "unreadable review"))
		}
	}
	if at := d.Schedule; at != nil && at.State == scheduleFailed {
		say("Not published at " + clock(at.PublishAt, w))
	} else if at != nil {
		say("To be published " + clock(at.PublishAt, w))
	}
	return strings.Join(parts, " · ")
}

// The lists of an opened draft, as "rows" of wiki.draft.details names them.
const (
	rowsChanges = "changes" // the files it changes
	rowsOpen    = "open"    // what is still to do in it
)

// draftPart is one of the lists of an opened draft.
type draftPart struct {
	Note   string `json:"note"`
	Listed bool   `json:"listed"`
	plugin.Rows
}

// titled is what people call the pages of a draft. A file that has no title, or that the
// draft deletes, has its path.
func (s *server) titled(ctx context.Context, draft string) func(file string) string {
	if s.val == nil {
		return func(file string) string { return file }
	}
	snap, err := s.val.Snapshot(ctx, draft)
	if err != nil {
		log.Printf("wiki: titles of draft %s: %v", draft, err)
		return func(file string) string { return file }
	}
	return func(file string) string {
		if _, there := snap.Files()[file]; !there || !wikitree.IsPage(file) {
			return file
		}
		return s.titleOf(ctx, snap, file)
	}
}

var changedAs = map[string][2]string{"A": {"New", "add"}, "D": {"Deleted", "delete"}}

// changeRows lists the files that a draft changes. A row's record is the change, for the
// host to show.
// With front, a page that may be among them, that one is selected first, or else the first;
// undo says that the caller may take a change back.
func changeRows(draft string, changes []changeOut, title func(string) string, w plugin.Window, front *string, undo bool) draftPart {
	part, total := plugin.Cut(changes, w)
	first := 0
	if front != nil {
		first = max(0, slices.IndexFunc(changes, func(c changeOut) bool { return c.Path == strings.TrimPrefix(*front, "/") }))
	}
	out := draftPart{Listed: total > 0, Rows: plugin.Rows{Rows: make([]plugin.Row, len(part)), Total: total}}
	switch {
	case total == 0:
		out.Note = "This draft changes nothing yet."
	case front != nil && total == 1:
		out.Note = "1 file differs from the published one."
	case front != nil:
		out.Note = fmt.Sprintf("%d files differ from the published ones.", total)
	}
	for i, c := range part {
		as, known := changedAs[c.Status]
		if !known {
			as = [2]string{"Changed", "edit"}
		}
		out.Rows.Rows[i] = plugin.Row{Key: c.Path, Label: title(c.Path), Detail: as[0] + " · " + c.Path, Icon: as[1], Record: map[string]any{
			"draft": draft, "path": c.Path, "status": c.Status, "version": c.Version, "before": c.OldVersion,
			"title": title(c.Path), "page": c.Status != "D" && wikitree.IsPage(c.Path), "undo": undo && c.Status != "D", "back": undo && c.Status == "D",
		}}
		if front != nil && max(w.Offset, 0)+i == first {
			out.Rows.Rows[i].Selected = true
		}
	}
	return out
}

// openRows lists what is still to do in a draft, by its kind: what is wrong, the comments
// and suggestions on its pages, and who has signed. A row's record has the page. Its note
// says when the draft was last changed, on the clock of w's zone. Updated is the time of the
// draft's newest commit, which in a draft that changes nothing can be a published one: such a
// draft has no time.
func openRows(d draftDetailsOut, signs []signPageOut, title func(string) string, w plugin.Window) draftPart {
	out := draftPart{Note: d.Error, Rows: plugin.Rows{Rows: []plugin.Row{}}}
	if d.Updated != "" && len(d.Changes) > 0 {
		out.Note = strings.TrimSpace("Last changed " + clock(d.Updated, w) + ". " + d.Error)
	}
	group := func(key, label, icon string, kids []plugin.Row) {
		if len(kids) == 0 {
			return
		}
		for i := range kids {
			kids[i].Key = fmt.Sprintf("%s#%d", key, i)
		}
		out.Rows.Rows = append(out.Rows.Rows, plugin.Row{Key: key, Label: label, Icon: icon, Open: true, Kids: kids})
	}
	line := func(file, says string) plugin.Row {
		return plugin.Row{Label: title(file) + ": " + says, Record: map[string]any{"draft": d.ID, "path": file}}
	}
	var wrong, comments, suggestions, signed []plugin.Row
	for _, f := range d.Diagnostics {
		for _, found := range f.Findings {
			if found.New && found.Severity == validate.SeverityError {
				wrong = append(wrong, line(f.Path, found.Message))
			}
		}
	}
	talk := 0
	for _, pg := range d.ReviewPages {
		if pg.CommentsOpen > 0 {
			talk += pg.CommentsOpen
			comments = append(comments, line(pg.Path, numbered(pg.CommentsOpen, "open comment")))
		}
		switch {
		case pg.Suggestions > 0:
			row := line(pg.Path, "suggestions to settle")
			row.Record["at"] = "suggestion"
			suggestions = append(suggestions, row)
		case pg.Unreadable > 0:
			suggestions = append(suggestions, line(pg.Path, "its comments and suggestions could not be read"))
		}
	}
	for _, pg := range signs {
		signed = append(signed, line(pg.Path, pg.told()))
	}
	group("problems", numbered(len(wrong), "error"), "error", wrong)
	group("comments", numbered(talk, "open comment")+" on its pages", "comment", comments)
	group("suggestions", "Suggestions", "rate_review", suggestions)
	group("signatures", "Signatures", "draw", signed)
	out.Total = len(out.Rows.Rows)
	out.Listed = out.Total > 0
	return out
}

// told says how far the signatures of a page are.
func (p signPageOut) told() string {
	var names []string
	for _, by := range p.Signed {
		names = append(names, cmp.Or(by.Name, by.Email))
	}
	out := "nobody has signed yet"
	if len(names) > 0 {
		out = "signed by " + strings.Join(names, ", ")
	}
	if missing := append(slices.Clone(p.Missing), p.MissingAnyOf...); len(missing) > 0 {
		out += ", waiting for " + strings.Join(missing, ", ")
	}
	if p.Problem != "" {
		out += ", " + p.Problem
	}
	if p.CanSign {
		out += ", needs your signature"
	}
	return out
}

// signRows are the pages of a draft that need signatures, none when that cannot be read.
func (s *server) signRows(ctx context.Context, d draftDetailsOut) []signPageOut {
	if d.Signatures == nil || !d.Signatures.Needed {
		return nil
	}
	body, _ := json.Marshal(map[string]string{"draft": d.ID})
	raw, err := s.signaturesState(ctx, body)
	var state signState
	if err == nil {
		err = json.Unmarshal(raw, &state)
	}
	if err != nil {
		log.Printf("wiki: signatures of draft %s: %v", d.ID, err)
		return nil
	}
	return slices.DeleteFunc(state.Pages, func(p signPageOut) bool { return p.Requirement == string(sign.None) })
}
