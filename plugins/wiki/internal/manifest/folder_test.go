package manifest

import (
	"reflect"
	"testing"

	"example.com/omni-plugin-wiki/internal/frontmatter"
	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni-plugin-wiki/internal/wikitree"
)

func TestFolder(t *testing.T) {
	page := func(slug, title string, weight float64, body string) *wikitree.Page {
		return &wikitree.Page{
			Slug: slug,
			Path: slug + ".md",
			Meta: frontmatter.Meta{Title: title, Weight: weight},
			Body: []byte(body),
		}
	}
	pages := map[string]*wikitree.Page{
		"ferry/index":               page("ferry/index", "Ferry Service", 0, "Welcome aboard."),
		"ferry/tickets":             page("ferry/tickets", "Tickets", 3, "Buy a ticket at the desk."),
		"ferry/timetable":           page("ferry/timetable", "Timetable", 2, "Morning and evening sailings."),
		"ferry/advice/index":        page("ferry/advice/index", "Advice", 1, "Ask at the desk."),
		"ferry/advice/tips":         page("ferry/advice/tips", "Travel Tips", 1, "Bring a coat."),
		"ferry/harbour/index":       page("ferry/harbour/index", "Harbour Crossings", 4, "Boats across the bay."),
		"ferry/harbour/morning":     page("ferry/harbour/morning", "Morning Crossing", 1, "The first crossing."),
		"ferry/harbour/evening":     page("ferry/harbour/evening", "Evening Crossing", 2, "The last crossing."),
		"ferry/harbour/night/index": page("ferry/harbour/night/index", "Night Sailings", 3, "Sailing in the dark."),
		"ferry/harbour/night/late":  page("ferry/harbour/night/late", "Late Boat", 1, "The late boat."),
	}
	hidden := page("ferry/secret", "Secret Slip", 0, "Not in the sidebar.")
	hidden.Meta.Hidden = true
	pages["ferry/secret"] = hidden

	nodes := wikitree.BuildTree(pages)
	got := Folder(nodes, "ferry", pages)

	want := []pdf.Entry{
		{Level: 1, Place: "ferry/index.md", Title: "Ferry Service", Markdown: "Welcome aboard."},
		{Level: 2, Place: "ferry/timetable.md", Title: "Timetable", Markdown: "Morning and evening sailings."},
		{Level: 2, Place: "ferry/tickets.md", Title: "Tickets", Markdown: "Buy a ticket at the desk."},
		{Level: 2, Section: "Advice", Intro: "ferry/advice/index.md", Title: "Advice", Markdown: "Ask at the desk."},
		{Level: 3, Place: "ferry/advice/tips.md", Title: "Travel Tips", Markdown: "Bring a coat."},
		{Level: 2, Section: "Harbour Crossings", Intro: "ferry/harbour/index.md", Title: "Harbour Crossings", Markdown: "Boats across the bay."},
		{Level: 3, Place: "ferry/harbour/morning.md", Title: "Morning Crossing", Markdown: "The first crossing."},
		{Level: 3, Place: "ferry/harbour/evening.md", Title: "Evening Crossing", Markdown: "The last crossing."},
		{Level: 3, Section: "Night Sailings", Intro: "ferry/harbour/night/index.md", Title: "Night Sailings", Markdown: "Sailing in the dark."},
		{Level: 4, Place: "ferry/harbour/night/late.md", Title: "Late Boat", Markdown: "The late boat."},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Folder entries:\n got %+v\nwant %+v", got, want)
	}

	if got := Folder(nodes, "unknown", pages); got != nil {
		t.Errorf("unknown slug: got %+v, want nil", got)
	}
}
