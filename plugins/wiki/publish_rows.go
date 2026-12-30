package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"example.com/omni/plugin"
)

// publishChoices are what the person has chosen in the page draft_publish.glimmer.go.
type publishChoices struct {
	Minor    bool `json:"minor"`    // a minor correction, which keeps the signatures
	Unlogged bool `json:"unlogged"` // without a change log entry
	Later    bool `json:"later"`    // at a set time
	// At is that time, "" from a page that has just opened.
	At string `json:"at"`
	plugin.Window
}

// publishPage is what the page draft_publish.glimmer.go shows. It only advises: a publish
// checks again.
type publishPage struct {
	Head  string `json:"head"`
	About string `json:"about"`
	Stop  string `json:"stop"` // what keeps the draft from being published
	Warn  string `json:"warn"`
	Info  string `json:"info"`

	AskMinor     bool `json:"ask_minor"`
	AskUnlogged  bool `json:"ask_unlogged"`
	AskLater     bool `json:"ask_later"`
	Unsigned     bool `json:"unsigned"`
	Scheduled    bool `json:"scheduled"`
	CanTranslate bool `json:"can_translate"`

	// Later and At are for the fields of a page that has just opened.
	Later  bool   `json:"later"`
	At     string `json:"at"`
	ShowAt bool   `json:"show_at"`

	OK    string `json:"ok"` // what the button says
	Ready bool   `json:"ready"`

	Listed bool `json:"listed"`
	plugin.Rows
}

// behindCount is how the translations of the pages of a draft stand.
type behindCount struct {
	Old, Missing int
	Model        bool // the caller can have them translated
}

// publishRows says what stands in the way of c's draft and what goes with it, for a person
// who has made the choices w. now is for the time that a page proposes: nine o'clock
// tomorrow. may says whether they may publish: an editor who may not still sees what stands
// in the way, and that somebody else has to do it.
func publishRows(c publishCheck, may bool, behind behindCount, title func(string) string, w publishChoices, now time.Time) publishPage {
	out := publishPage{Head: c.Head, About: "Everybody will see its pages, and the draft is closed.", OK: "Publish",
		Rows: plugin.Rows{Rows: []plugin.Row{}}}
	waiting := c.Schedule != nil && c.Schedule.State == scheduleWaiting
	fresh := w.At == ""
	if fresh {
		w.Later = waiting
	}
	group := func(key, label, icon string, kids []plugin.Row) {
		for i := range kids {
			kids[i].Key = fmt.Sprintf("%s#%d", key, i)
		}
		out.Rows.Rows = append(out.Rows.Rows, plugin.Row{Key: key, Label: label, Icon: icon, Open: true, Kids: kids})
	}
	line := func(at, says string) plugin.Row {
		return plugin.Row{Label: says, Record: map[string]any{"draft": c.Draft, "path": at}}
	}
	var stop, warn, info []string
	var kids []plugin.Row

	if !may {
		stop = append(stop, "Only a publisher can publish it.")
	}
	if n := len(c.NewErrors); n > 0 {
		for _, e := range c.NewErrors {
			kids = append(kids, line(e.Path, title(e.Path)+": "+e.Message))
		}
		stop = append(stop, numbered(n, "problem")+" to fix.")
		group("problems", "To fix", "error", kids)
	}
	if n := len(c.Suggestions); n > 0 {
		kids = nil
		for _, s := range c.Suggestions {
			row := line(s.Path, title(s.Path)+": suggested edits")
			row.Record["at"] = "suggestion"
			if s.Unreadable {
				row = line(s.Path, title(s.Path)+": its comments and suggestions could not be read, so there may be some")
			}
			kids = append(kids, row)
		}
		stop = append(stop, "Suggested edits to accept or reject on "+numbered(n, "page")+".")
		group("suggestions", "Suggested edits", "rate_review", kids)
	}
	out.AskMinor = len(c.Unsigned) > 0 && c.MinorCorrection.Possible
	minor := out.AskMinor && w.Minor
	if n := len(c.Unsigned); n > 0 && !minor {
		kids = nil
		for _, u := range c.Unsigned {
			kids = append(kids, line(u.Path, title(u.Path)+": "+u.told()))
		}
		out.Unsigned = true
		stop = append(stop, numbered(n, "page")+" still to be signed.")
		group("unsigned", "To be signed", "draw", kids)
	}
	if len(c.ChangeLogs) > 0 && !minor {
		kids = nil
		for _, l := range c.ChangeLogs {
			pages := make([]string, len(l.Pages))
			for i, p := range l.Pages {
				pages[i] = title(p)
			}
			kids = append(kids, line(l.Page, cmp.Or(l.Title, title(l.Page))+": "+strings.Join(pages, ", ")))
		}
		out.AskUnlogged = true
		warn = append(warn, "The change log says nothing about this yet. Add an entry to it, or publish without one.")
		group("logs", "Change log", "history", kids)
	}
	if s := c.Schedule; s != nil && s.State == scheduleFailed {
		warn = append(warn, "It was to be published at "+clock(s.PublishAt, w.Window)+", and was not: "+strings.TrimSuffix(s.Error, ".")+".")
	} else if s != nil {
		info = append(info, "Set to be published at "+clock(s.PublishAt, w.Window)+" by "+cmp.Or(s.ByName, "somebody")+".")
	}
	if c.CommentsOpen > 0 {
		info = append(info, numbered(c.CommentsOpen, "open comment")+" will be gone with the draft.")
	}
	if len(c.Translations) > 0 {
		kids = nil
		for _, t := range c.Translations {
			kids = append(kids, line(t.Path, t.LangName+": "+title(t.Of)))
		}
		info = append(info, "Some translations stay as they are, though the page they translate changes.")
		group("translations", "Translations that stay as they are", "translate", kids)
	}
	var parts []string
	if behind.Old > 0 {
		parts = append(parts, numbered(behind.Old, "translation")+" out of date")
	}
	if behind.Missing > 0 {
		parts = append(parts, numbered(behind.Missing, "translation")+" missing")
	}
	if len(parts) > 0 {
		info = append(info, "Of the pages it changes there are "+strings.Join(parts, " and ")+".")
		out.CanTranslate = behind.Model
	}
	out.Stop, out.Warn, out.Info = strings.Join(stop, " "), strings.Join(warn, " "), strings.Join(info, " ")

	out.Scheduled = c.Schedule != nil
	out.AskLater = c.CanSchedule && len(stop) == 0
	out.Later, out.ShowAt = w.Later, out.AskLater && w.Later
	if waiting {
		out.At = c.Schedule.PublishAt
	} else {
		t := w.Time(now)
		out.At = time.Date(t.Year(), t.Month(), t.Day()+1, 9, 0, 0, 0, t.Location()).Format(time.RFC3339)
	}
	switch {
	case out.ShowAt && out.Scheduled:
		out.OK = "Change the time"
	case out.ShowAt:
		out.OK = "Schedule"
	}
	out.Ready = len(stop) == 0 && (!out.AskUnlogged || w.Unlogged)
	out.Total = len(out.Rows.Rows)
	out.Listed = out.Total > 0
	return out
}

// told says why a page is not signed.
func (u unsignedPage) told() string {
	return cmp.Or(u.Message, "waiting for "+strings.Join(append(append([]string{}, u.Missing...), u.AnyOf...), ", "))
}

// behindIn counts the translations of the pages of a draft that are not current. None are
// in a wiki with one language, or when they cannot be read.
func (s *server) behindIn(ctx context.Context, draft string) (out behindCount) {
	if len(languagesOf(s.scope).Codes) < 2 {
		return out
	}
	body, _ := json.Marshal(map[string]any{"draft": draft, "changed": true})
	raw, err := s.translationsHandler(ctx, body)
	var t translationsOut
	if err == nil {
		err = json.Unmarshal(raw, &t)
	}
	if err != nil {
		log.Printf("wiki: translations of draft %s: %v", draft, err)
		return out
	}
	out.Model = t.Model
	for _, p := range t.Pages {
		for _, tr := range p.Translations {
			switch tr.State {
			case translationMissing:
				out.Missing++
			case translationStale, translationFailed:
				out.Old++
			}
		}
	}
	return out
}
