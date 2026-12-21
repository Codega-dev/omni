package pdf

import (
	"regexp"
	"sort"
	"strings"
)

// Entry is one item of a guide: either a section heading or a page, in the
// order the guide lists them.
//
// A section entry has Section set (its heading text) and Level (1 for "#", 2
// for "##", and so on). Intro, when set, is the place of the page whose title
// and text introduce that section.
//
// A page entry has Place, which is the resolved path relative to the language
// folder. Its Level is one deeper than the section it sits in, or 1 outside any
// section.
//
// The caller fills Markdown (front matter already removed) and Title before
// Select.
type Entry struct {
	Level    int
	Section  string
	Intro    string
	Place    string
	Markdown string
	Title    string
}

// Select turns entries into the pages of a document, in order, leaving out the
// pages and sections named by exclude. An exclude item is a page place
// ("routes/night.md") or '#' followed by a section name ("#Winter timetable"),
// which leaves out that section, its intro and everything under it until the
// next section of the same or a higher level.
//
// A section becomes a page whose title heading is at the section's level. With
// an intro page, the intro's title and text fill that heading; without one,
// the section name is the title and there is no text. A page becomes a page at
// its entry's level. A page whose markdown is only white space gives no page
// of its own. A section with no pages left under it is dropped together with
// its intro; sections inside it are checked first.
//
// A link to a left-out page prints as plain text. leftOut lists the place of
// each left-out page that a kept page links to, without duplicates and sorted.
// The result does not depend on map iteration order.
func Select(entries []Entry, exclude []string) (pages []Page, leftOut []string) {
	excludedPlace := map[string]bool{}
	excludedSection := map[string]bool{}
	for _, x := range exclude {
		if strings.HasPrefix(x, "#") {
			name := strings.TrimSpace(strings.TrimPrefix(x, "#"))
			if name != "" {
				excludedSection[name] = true
			}
		} else if x != "" {
			excludedPlace[x] = true
		}
	}

	root := &selectNode{}
	stack := []*selectNode{root}
	for _, e := range entries {
		for len(stack) > 1 && stack[len(stack)-1].entry.Level >= e.Level {
			stack = stack[:len(stack)-1]
		}
		n := &selectNode{entry: e, section: e.Section != ""}
		parent := stack[len(stack)-1]
		parent.children = append(parent.children, n)
		if n.section {
			stack = append(stack, n)
		}
	}

	// Collect every page place before pruning drops nodes from the tree.
	allPlaces := map[string]bool{}
	var gather func(*selectNode)
	gather = func(n *selectNode) {
		if n.section {
			if n.entry.Intro != "" {
				allPlaces[n.entry.Intro] = true
			}
		} else if n.entry.Place != "" {
			allPlaces[n.entry.Place] = true
		}
		for _, c := range n.children {
			gather(c)
		}
	}
	for _, c := range root.children {
		gather(c)
	}

	var prune func(*selectNode)
	prune = func(n *selectNode) {
		if n.section {
			if excludedSection[strings.TrimSpace(n.entry.Section)] {
				n.kept = false
				return
			}
			n.introExcluded = n.entry.Intro != "" && excludedPlace[n.entry.Intro]
			kept := n.children[:0]
			for _, c := range n.children {
				prune(c)
				if c.kept {
					kept = append(kept, c)
				}
			}
			n.children = kept
			n.kept = len(n.children) > 0
			return
		}
		n.kept = !excludedPlace[n.entry.Place] && strings.TrimSpace(n.entry.Markdown) != ""
	}
	var kept []*selectNode
	for _, c := range root.children {
		prune(c)
		if c.kept {
			kept = append(kept, c)
		}
	}

	var emit func(*selectNode)
	emit = func(n *selectNode) {
		e := n.entry
		if !n.section {
			pages = append(pages, Page{
				Level:    e.Level,
				Title:    e.Title,
				Place:    e.Place,
				Markdown: e.Markdown,
			})
			return
		}
		p := Page{Level: e.Level}
		if e.Intro != "" && !n.introExcluded {
			p.Title = e.Title
			if p.Title == "" {
				p.Title = e.Section
			}
			p.Place = e.Intro
			p.Markdown = e.Markdown
		} else {
			p.Title = e.Section
		}
		pages = append(pages, p)
		for _, c := range n.children {
			emit(c)
		}
	}
	for _, n := range kept {
		emit(n)
	}

	emitted := map[string]bool{}
	for _, pg := range pages {
		if pg.Place != "" {
			emitted[pg.Place] = true
		}
	}
	var leftPlaces []string
	for place := range allPlaces {
		if !emitted[place] {
			leftPlaces = append(leftPlaces, place)
		}
	}
	sort.Strings(leftPlaces)
	fakes := make([]Page, 0, len(leftPlaces))
	for _, place := range leftPlaces {
		fakes = append(fakes, Page{Place: place})
	}
	leftIndex := newLinkIndex(fakes)
	linked := map[string]bool{}
	for i := range pages {
		if pages[i].Markdown == "" {
			continue
		}
		pages[i].Markdown = rewriteLeftOutLinks(pages[i].Markdown, pages[i].Place, leftIndex, linked)
	}
	for place := range linked {
		leftOut = append(leftOut, place)
	}
	sort.Strings(leftOut)
	return pages, leftOut
}

type selectNode struct {
	entry         Entry
	section       bool
	children      []*selectNode
	kept          bool
	introExcluded bool
}

var selectLink = regexp.MustCompile(`(!?)\[([^\]]*)\]\(([^)\n]*)\)`)

// rewriteLeftOutLinks replaces every markdown link whose resolved target is a
// left-out page with its text, recording the place in linked.
func rewriteLeftOutLinks(markdown, place string, leftIndex *linkIndex, linked map[string]bool) string {
	return selectLink.ReplaceAllStringFunc(markdown, func(match string) string {
		m := selectLink.FindStringSubmatch(match)
		if m == nil || m[1] == "!" {
			return match
		}
		target := strings.TrimSpace(m[3])
		if strings.HasPrefix(target, "<") {
			if end := strings.Index(target, ">"); end > 0 {
				target = target[1:end]
			}
		} else if k := strings.IndexAny(target, " \t"); k >= 0 {
			rest := strings.TrimSpace(target[k:])
			if strings.HasPrefix(rest, `"`) || strings.HasPrefix(rest, "'") || strings.HasPrefix(rest, "(") {
				target = target[:k]
			}
		}
		if i := strings.IndexAny(target, "#?"); i >= 0 {
			target = target[:i]
		}
		target = strings.TrimSpace(target)
		if target == "" {
			return match
		}
		resolved := leftIndex.find(place, target)
		if resolved == "" {
			return match
		}
		linked[resolved] = true
		return m[2]
	})
}
