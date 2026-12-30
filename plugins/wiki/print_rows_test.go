package main

import (
	"slices"
	"strings"
	"testing"

	"example.com/omni/plugin"
)

var crewOutline = pdfOutlineReply{Title: "Crew", Entries: []pdfOutlineEntry{
	{1, "Hello", "hello.md"}, {1, "Deck", "#Deck"}, {2, "Ropes", "ropes.md"}, {2, "Night", "#Night"}, {3, "Lamps", "lamps.md"}, {3, "Ropes", "ropes.md"},
}}

// boxes has a line for each row with [x] or [ ], and with the keys of both kinds.
func boxes(rows []plugin.Row) (text string, checked, unchecked []string) {
	var b strings.Builder
	var add func([]plugin.Row, string)
	add = func(rows []plugin.Row, in string) {
		for _, r := range rows {
			box := "[ ] "
			if *r.Checked {
				box, checked = "[x] ", append(checked, r.Key)
			} else {
				unchecked = append(unchecked, r.Key)
			}
			if r.Selected { // a tick selects nothing
				box = "[selected] "
			}
			b.WriteString(in + box + strings.TrimSpace(r.Label+" "+r.Detail) + "\n")
			add(r.Kids, in+"  ")
		}
	}
	add(rows, "")
	return b.String(), checked, unchecked
}

func TestPrintRows_Pages(t *testing.T) {
	stranded := func(out []string) (links []pdfStranded) {
		if slices.Contains(out, "lamps.md") && !slices.Contains(out, "hello.md") {
			links = append(links, pdfStranded{"hello.md", "Hello", "the lamps", "lamps.md", "Lamps"})
		}
		return links
	}
	got := printRows(crewOutline, false, nil, printAsk{}, stranded)
	text, checked, unchecked := boxes(got.Rows.Rows)
	if want := "[x] Hello\n[x] Deck 3/3\n  [x] Ropes\n  [x] Night 2/2\n    [x] Lamps\n    [x] Ropes\n"; text != want || got.Count != "4 of 4 pages selected" || !got.Ready || got.Links != "" {
		t.Fatalf("at first %+v\n%s", got, text)
	}
	// do has the person change the box of a row, and answers what the page shows then.
	do := func(label string, on bool) {
		t.Helper()
		var key string
		var find func([]plugin.Row)
		find = func(rows []plugin.Row) {
			for _, r := range rows {
				if r.Label == label {
					key = r.Key
				}
				find(r.Kids)
			}
		}
		find(got.Rows.Rows)
		ask := printAsk{Checked: slices.Clone(checked), Unchecked: slices.Clone(unchecked)}
		here := func(k string) bool { return k == key }
		ask.Checked, ask.Unchecked = slices.DeleteFunc(ask.Checked, here), slices.DeleteFunc(ask.Unchecked, here)
		if on {
			ask.Checked = append(ask.Checked, key)
		} else {
			ask.Unchecked = append(ask.Unchecked, key)
		}
		got = printRows(crewOutline, false, got.Exclude, ask, stranded)
		text, checked, unchecked = boxes(got.Rows.Rows)
	}
	do("Night", false)
	if want := "[x] Hello\n[ ] Deck 0/3\n  [ ] Ropes\n  [ ] Night 0/2\n    [ ] Lamps\n    [ ] Ropes\n"; text != want { // a page that is there twice prints twice or not at all
		t.Errorf("without a section\n%s", text)
	}
	if !strings.Contains(got.Links, "Hello links to Lamps (“the lamps”).") || got.Back != "Put back 1 page" || got.Remove != "Also remove 1 page" {
		t.Errorf("the links: %+v", got)
	}
	do("Lamps", true)
	if strings.Join(got.Exclude, " ") != "ropes.md" || got.Links != "" {
		t.Errorf("with one page of it: %v, %q", got.Exclude, got.Links)
	}
	do("Deck", true)
	if len(got.Exclude) != 0 {
		t.Errorf("with the section around it: %v", got.Exclude)
	}
	button := func(exclude []string, what string) printList {
		return printRows(crewOutline, false, exclude, printAsk{Do: what}, stranded)
	}
	if none := button(nil, "none"); none.Ready || none.Count != "0 of 4 pages selected" {
		t.Errorf("none: %+v", none)
	}
	if all := button([]string{"hello.md", "lamps.md"}, "all"); len(all.Exclude) != 0 {
		t.Errorf("all: %v", all.Exclude)
	}
	if back := button([]string{"lamps.md"}, "back"); len(back.Exclude) != 0 {
		t.Errorf("back: %v", back.Exclude)
	}
	if gone := button([]string{"lamps.md"}, "remove"); strings.Join(gone.Exclude, " ") != "hello.md lamps.md" || gone.Links != "" {
		t.Errorf("remove: %v", gone.Exclude)
	}
	// What is not shown stays as it is.
	found := printRows(crewOutline, false, []string{"hello.md"}, printAsk{Find: "night"}, stranded)
	if text, _, _ := boxes(found.Rows.Rows); text != "[x] Deck 3/3\n  [x] Night 2/2\n    [x] Lamps\n    [x] Ropes\n" || strings.Join(found.Exclude, " ") != "hello.md" {
		t.Errorf("found\n%s%v", text, found.Exclude)
	}
}

// A heading that prints is under the headings it is in.
func TestPrintRows_Headings(t *testing.T) {
	doc := pdfOutlineReply{Title: "Setup", Entries: []pdfOutlineEntry{{2, "Before", "#before"}, {3, "Tools", "#tools"}, {2, "After", "#after"}}}
	out := printRows(doc, true, []string{"#before", "#tools"}, printAsk{Checked: []string{"0/0/", "1/"}, Unchecked: []string{"0/"}}, nil)
	if text, _, _ := boxes(out.Rows.Rows); text != "[x] Before\n  [x] Tools\n[x] After\n" || out.Count != "3 of 3 sections selected" {
		t.Errorf("%s\n%s", out.Count, text)
	}
}
