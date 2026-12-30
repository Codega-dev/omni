package main

import "example.com/omni/plugin"

// guidePart is what the page guides.glimmer.go shows. May says that the caller can
// make a guide and delete one, which an editor does in a draft.
type guidePart struct {
	Note   string `json:"note"`
	May    bool   `json:"may"`
	Draft  string `json:"draft"`
	Listed bool   `json:"listed"`
	plugin.Rows
}

// guideRows has a row for each guide, with how many of its lines need a look. edit says that
// the caller may change the wiki.
func guideRows(guides []guideRow, draft string, edit bool, w plugin.Window) guidePart {
	part, total := plugin.Cut(guides, w)
	out := guidePart{May: edit && draft != "", Draft: draft, Listed: total > 0, Rows: plugin.Rows{Rows: []plugin.Row{}, Total: total, Columns: []plugin.Column{
		{Title: "Guide", Field: "title", Stretch: true}, {Title: "To look at", Field: "problems"}}}}
	switch {
	case total == 0 && out.May:
		out.Note = "There is no guide yet. A guide puts pages in an order, in sections: they are then the wiki’s menu, and one PDF."
	case total == 0 && edit:
		out.Note = "There is no guide. Open a draft to make one."
	case total == 0:
		out.Note = "There is no guide."
	case edit && !out.May:
		out.Note = "Open a draft to change one."
	}
	for _, g := range part {
		record := map[string]any{"path": g.Path, "title": g.Title, "draft": draft, "ask": "The pages in “" + g.Title + "” stay, and so does its own page."}
		if g.Problems > 0 {
			record["problems"] = numbered(g.Problems, "problem")
		}
		if out.May {
			record["delete"] = true
		}
		out.Rows.Rows = append(out.Rows.Rows, plugin.Row{Key: g.Path, Label: g.Title, Icon: "menu_book", Record: record})
	}
	return out
}
