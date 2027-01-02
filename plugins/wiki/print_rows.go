package main

import (
	"slices"
	"strconv"
	"strings"

	"example.com/omni/plugin"
)

// printAsk is what the page print_choice.glimmer.go asks wiki.pdf.outline with, beside what
// is printed and the parts that were left out when it asked before. Checked and Unchecked
// are the boxes as the person has set them since; a box that the page does not show is in
// neither. Do is a button: "all", "none", "back" to print what links lead to that would
// lead nowhere, or "remove" to leave out what those links are on.
type printAsk struct {
	Rows      bool     `json:"rows"`
	Find      string   `json:"find"`
	Checked   []string `json:"checked"`
	Unchecked []string `json:"unchecked"`
	Do        string   `json:"do"`
	plugin.Window
}

// printList is what that page shows, and in Exclude its choice, which it sends back.
type printList struct {
	Title   string   `json:"title"` // of the document
	Exclude []string `json:"exclude"`
	Count   string   `json:"count"`
	Ready   bool     `json:"ready"`
	// Links says which links would lead nowhere, Back and Remove what can be done.
	Links  string `json:"links"`
	Back   string `json:"back"`
	Remove string `json:"remove"`
	plugin.Rows
}

// printPart is a page or heading with what is in it, or a section of a guide, which is only
// what is in it.
type printPart struct {
	pdfOutlineEntry
	section bool
	in      *printPart
	parts   []*printPart
}

// printChoice is what of a document prints: all but out.
type printChoice struct {
	// headings are the parts of one page. One that prints is under those it is in, so they
	// print too.
	headings bool
	parts    []*printPart
	out      map[string]bool
}

// maxLinks is how many links the page names.
const maxLinks = 5

// printRows takes what the person has done to the choice exclude and lists the parts of
// the document with how they stand then.
func printRows(doc pdfOutlineReply, headings bool, exclude []string, ask printAsk, strandedBy func([]string) []pdfStranded) printList {
	c := printChoice{headings: headings, out: map[string]bool{}, parts: printParts(doc.Entries, headings)}
	for _, at := range exclude {
		c.out[at] = true
	}
	c.take(ask.Checked, ask.Unchecked)
	links := func() []pdfStranded {
		if strandedBy == nil {
			return nil
		}
		return strandedBy(c.excluded())
	}
	switch ask.Do {
	case "all", "none":
		for _, x := range c.parts {
			c.tick(x, ask.Do == "all")
		}
	case "back":
		for _, l := range links() {
			delete(c.out, l.LeftOut)
		}
	case "remove":
		for _, l := range links() {
			c.out[l.Path] = true
		}
	}

	what := "page"
	if headings {
		what = "section"
	}
	on, all := c.count(c.parts...)
	out := printList{Title: doc.Title, Exclude: c.excluded(), Count: strconv.Itoa(on) + " of " + numbered(all, what) + " selected", Ready: on > 0}
	if left := links(); len(left) > 0 {
		var says, from, to []string
		for i, l := range left {
			if i < maxLinks {
				says = append(says, l.Title+" links to "+l.LeftTitle+" (“"+l.Text+"”).")
			}
			from, to = addNew(from, l.Path), addNew(to, l.LeftOut)
		}
		if more := len(left) - maxLinks; more > 0 {
			says = append(says, "And "+numbered(more, "more link")+".")
		}
		out.Links = "Links to pages that are left out print as plain text:\n" + strings.Join(says, "\n")
		out.Back, out.Remove = "Put back "+numbered(len(to), "page"), "Also remove "+numbered(len(from), "page")
	}
	find := strings.ToLower(strings.TrimSpace(ask.Find))
	rows := c.rows(c.parts, find, find == "")
	out.Rows.Rows, out.Total = plugin.Cut(rows, ask.Window)
	return out
}

func addNew(list []string, s string) []string {
	if slices.Contains(list, s) {
		return list
	}
	return append(list, s)
}

// printParts nests the entries by their levels.
func printParts(entries []pdfOutlineEntry, headings bool) []*printPart {
	top := &printPart{}
	in := top
	for _, e := range entries {
		for in != top && in.Level >= e.Level {
			in = in.in
		}
		part := &printPart{pdfOutlineEntry: e, in: in, section: !headings && strings.HasPrefix(e.Path, "#")}
		in.parts = append(in.parts, part)
		in = part
	}
	return top.parts
}

// each runs do for the part and all in it.
func (x *printPart) each(do func(*printPart)) {
	do(x)
	for _, in := range x.parts {
		in.each(do)
	}
}

// count is how many parts with a text of their own are in the parts, and how many of them
// print.
func (c *printChoice) count(parts ...*printPart) (on, all int) {
	for _, x := range parts {
		x.each(func(y *printPart) {
			if y.section {
				return
			}
			if all++; !c.out[y.Path] {
				on++
			}
		})
	}
	return on, all
}

// ticked is how the box of x stands: a page's by itself, a section's when all in it prints.
func (c *printChoice) ticked(x *printPart) bool {
	if !x.section {
		return !c.out[x.Path]
	}
	on, all := c.count(x)
	return on == all
}

// tick puts x in or takes it out, with everything in it.
func (c *printChoice) tick(x *printPart, on bool) {
	x.each(func(y *printPart) {
		if on || y.section {
			delete(c.out, y.Path)
		} else {
			c.out[y.Path] = true
		}
	})
	for up := x.in; on && c.headings && up != nil; up = up.in {
		delete(c.out, up.Path)
	}
}

// take takes the boxes that stand otherwise than they did.
func (c *printChoice) take(checked, unchecked []string) {
	var on, off []*printPart
	for _, x := range c.parts {
		x.each(func(y *printPart) {
			switch was := c.ticked(y); {
			case !was && slices.Contains(checked, y.key()):
				on = append(on, y)
			case was && slices.Contains(unchecked, y.key()):
				off = append(off, y)
			}
		})
	}
	for _, x := range on {
		c.tick(x, true)
	}
	for _, x := range off {
		c.tick(x, false)
	}
}

// excluded are the parts to leave out, in the order of the document.
func (c *printChoice) excluded() []string {
	out := []string{}
	for _, x := range c.parts {
		x.each(func(y *printPart) {
			if c.out[y.Path] {
				out = addNew(out, y.Path)
			}
		})
	}
	return out
}

// key names the part among all: a guide may have a page twice.
func (x *printPart) key() string {
	if x.in == nil {
		return ""
	}
	return x.in.key() + strconv.Itoa(slices.Index(x.in.parts, x)) + "/"
}

// rows are the parts that find finds, a section with everything in it when its own name
// matches.
func (c *printChoice) rows(parts []*printPart, find string, all bool) []plugin.Row {
	out := []plugin.Row{}
	for _, x := range parts {
		match := all || strings.Contains(strings.ToLower(x.Title), find)
		in := c.rows(x.parts, find, match && len(x.parts) > 0)
		if !match && len(in) == 0 {
			continue
		}
		on := c.ticked(x)
		row := plugin.Row{Key: x.key(), Label: x.Title, Kids: in, Open: true, Checked: &on}
		if x.section {
			row.Icon = "folder"
			n, of := c.count(x)
			row.Detail = strconv.Itoa(n) + "/" + strconv.Itoa(of)
		}
		out = append(out, row)
	}
	return out
}
