package main

import (
	"fmt"
	"strings"

	"example.com/omni-plugin-wiki/internal/merge"
	"example.com/omni/plugin"
)

// clashAsk is what the page sync_questions.glimmer.go asks wiki.draft.sync with. Asked are
// the choices of the conflict that it was opened for, Choices the same as the page got them
// back last, with what was taken. Of is the row whose choice was made now, and Take the
// side, as the page names it.
//
// Nothing is read or written for it but titles: what is brought in, and into what, is
// decided when the choices are sent.
type clashAsk struct {
	Rows    bool          `json:"rows"`
	Draft   string        `json:"draft"`
	Asked   []askedChoice `json:"asked"`
	Choices []askedChoice `json:"choices"`
	Of      string        `json:"of"`
	Take    string        `json:"take"`
	plugin.Window
}

// askedChoice is a choice with the side that the person took, "" for none yet.
type askedChoice struct {
	merge.Choice
	Take merge.Side `json:"take,omitempty"`
}

func (c askedChoice) key() string { return string(c.Kind) + "#" + c.Path + "#" + c.Key }

// clashPart is what that page shows, and in Choices what it sends when it is Ready.
type clashPart struct {
	Choices []askedChoice `json:"choices"`
	Ready   bool          `json:"ready"`
	Left    string        `json:"left"`
	plugin.Rows
}

// sidesNamed are the sides by the options of the page.
var sidesNamed = map[string]merge.Side{"This draft": merge.Draft, "Published": merge.Published}

// clashRows has a row for every choice with its question and what the two sides have.
func clashRows(ask clashAsk, title func(string) string) clashPart {
	out := clashPart{Choices: ask.Choices}
	if len(out.Choices) == 0 {
		out.Choices = append([]askedChoice{}, ask.Asked...)
	}
	left := 0
	for i := range out.Choices {
		c := &out.Choices[i]
		if side, known := sidesNamed[ask.Take]; known && c.key() == ask.Of {
			c.Take = side
		}
		if c.Take == "" {
			left++
		}
	}
	part, total := plugin.Cut(out.Choices, ask.Window)
	out.Rows = plugin.Rows{Rows: make([]plugin.Row, len(part)), Total: total}
	for i, c := range part {
		about, sides := c.told("“" + title(c.Path) + "”")
		out.Rows.Rows[i] = plugin.Row{Key: c.key(), Label: about, Record: map[string]any{"sides": sides, "after": max(ask.Offset, 0)+i > 0}}
	}
	if out.Ready = left == 0 && total > 0; !out.Ready {
		out.Left = fmt.Sprintf("%d of %d still to choose", left, total)
	}
	return out
}

// told is what clashes on the page title, and in short what the draft and the published
// wiki have there.
func (c askedChoice) told(title string) (about string, sides [2]string) {
	sides = [2]string{briefly(c.Draft), briefly(c.Published)}
	switch {
	case c.Kind == merge.Setting && c.Key != "":
		return "The setting “" + c.Key + "” of " + title + " was changed here and in the published page.", sides
	case c.Kind == merge.Setting:
		return "The settings of " + title + " were changed here and in the published page.", sides
	case c.Kind == merge.Text:
		return "The same places of " + title + " were changed here and in the published page. The text is not one that can be suggested beside the other.", sides
	case c.DraftVersion == "":
		return title + " is deleted in this draft and was changed in the published wiki.", [2]string{"Deleted", "As it is published"}
	case c.PublishedVersion == "":
		return title + " was changed in this draft and is deleted in the published wiki.", [2]string{"As this draft has it", "Deleted"}
	}
	return title + " was changed here and in the published wiki.", [2]string{"As this draft has it", "As it is published"}
}

// maxBrief is how many characters of a text a choice shows.
const maxBrief = 90

func briefly(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return "Nothing"
	}
	if r := []rune(text); len(r) > maxBrief {
		return string(r[:maxBrief]) + "…"
	}
	return text
}
