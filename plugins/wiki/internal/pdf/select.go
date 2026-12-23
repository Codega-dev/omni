package pdf

import (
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
	// Index every page place, kept or left out, so a link resolves to the same
	// page it would in the whole document; then check whether that page is
	// left out.
	allList := make([]string, 0, len(allPlaces))
	for place := range allPlaces {
		allList = append(allList, place)
	}
	sort.Strings(allList)
	fakes := make([]Page, 0, len(allList))
	leftSet := map[string]bool{}
	for _, place := range allList {
		fakes = append(fakes, Page{Place: place})
		if !emitted[place] {
			leftSet[place] = true
		}
	}
	allIndex := newLinkIndex(fakes)
	linked := map[string]bool{}
	for i := range pages {
		if pages[i].Markdown == "" {
			continue
		}
		pages[i].Markdown = rewriteLeftOutLinks(pages[i].Markdown, pages[i].Place, allIndex, leftSet, linked)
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

// rewriteLeftOutLinks replaces every markdown link whose resolved target is a
// left-out page with its text, recording the place in linked. An exclude item
// is checked against the page the link resolves to in the whole document.
// Links inside fenced code blocks, indented code blocks and code spans are left
// as they are. Inline links, reference links and images wrapping links are
// recognised, including links whose text or destination wraps over a line
// break within a paragraph.
func rewriteLeftOutLinks(markdown, place string, allIndex *linkIndex, left map[string]bool, linked map[string]bool) string {
	refs := referenceDefinitions(markdown)
	var out strings.Builder
	var para strings.Builder
	var fenceChar byte
	var fenceLen int
	inPara := false
	inIndented := false
	flush := func() {
		if para.Len() > 0 {
			out.WriteString(rewriteLinks(para.String(), place, allIndex, left, linked, refs))
			para.Reset()
		}
		inPara = false
	}
	for _, line := range strings.SplitAfter(markdown, "\n") {
		body := strings.TrimSuffix(line, "\n")
		if fenceChar != 0 {
			out.WriteString(line)
			if closesFence(body, fenceChar, fenceLen) {
				fenceChar, fenceLen = 0, 0
			}
			continue
		}
		if c, n, ok := opensFence(body); ok {
			flush()
			fenceChar, fenceLen = c, n
			inIndented = false
			out.WriteString(line)
			continue
		}
		if strings.TrimSpace(body) == "" {
			flush()
			inIndented = false
			out.WriteString(line)
			continue
		}
		if _, _, ok := referenceDefinition(body); ok {
			flush()
			inIndented = false
			out.WriteString(line)
			continue
		}
		if inIndented || (!inPara && indentedAtLeast4(body)) {
			flush()
			inIndented = true
			out.WriteString(line)
			continue
		}
		inIndented = false
		para.WriteString(line)
		inPara = true
	}
	flush()
	return out.String()
}

// indentedAtLeast4 reports whether line begins with a tab or four spaces.
func indentedAtLeast4(line string) bool {
	n := 0
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case ' ':
			n++
		case '\t':
			return true
		default:
			return n >= 4
		}
		if n >= 4 {
			return true
		}
	}
	return false
}

// referenceDefinitions collects the link reference definitions of markdown,
// skipping fenced code blocks.
func referenceDefinitions(markdown string) map[string]string {
	defs := map[string]string{}
	var fenceChar byte
	var fenceLen int
	for _, line := range strings.Split(markdown, "\n") {
		if fenceChar != 0 {
			if closesFence(line, fenceChar, fenceLen) {
				fenceChar, fenceLen = 0, 0
			}
			continue
		}
		if c, n, ok := opensFence(line); ok {
			fenceChar, fenceLen = c, n
			continue
		}
		if label, dest, ok := referenceDefinition(line); ok {
			defs[normalizeReferenceLabel(label)] = dest
		}
	}
	return defs
}

func normalizeReferenceLabel(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// referenceDefinition reads a line of the form "[label]: destination".
func referenceDefinition(line string) (label, dest string, ok bool) {
	s := strings.TrimLeft(line, " ")
	if len(line)-len(s) > 3 || !strings.HasPrefix(s, "[") {
		return "", "", false
	}
	close := strings.IndexByte(s, ']')
	if close < 2 {
		return "", "", false
	}
	label = s[1:close]
	rest := s[close+1:]
	if !strings.HasPrefix(rest, ":") {
		return "", "", false
	}
	rest = strings.TrimSpace(rest[1:])
	if rest == "" {
		return "", "", false
	}
	if strings.HasPrefix(rest, "<") {
		if end := strings.IndexByte(rest, '>'); end > 1 {
			return label, rest[1:end], true
		}
	}
	if k := strings.IndexAny(rest, " \t"); k >= 0 {
		rest = rest[:k]
	}
	if rest == "" {
		return "", "", false
	}
	return label, rest, true
}

// stripBlockPrefix removes leading indentation and blockquote markers, so a
// fence inside a blockquote or an indented list item is still recognised.
func stripBlockPrefix(line string) string {
	s := line
	for {
		s = strings.TrimLeft(s, " \t")
		if strings.HasPrefix(s, ">") {
			s = strings.TrimPrefix(s, ">")
			continue
		}
		return s
	}
}

func opensFence(line string) (byte, int, bool) {
	s := stripBlockPrefix(line)
	if len(s) < 3 || (s[0] != '`' && s[0] != '~') {
		return 0, 0, false
	}
	c := s[0]
	n := 0
	for n < len(s) && s[n] == c {
		n++
	}
	if n < 3 || (c == '`' && strings.IndexByte(s[n:], '`') >= 0) {
		return 0, 0, false
	}
	return c, n, true
}

func closesFence(line string, c byte, n int) bool {
	s := stripBlockPrefix(line)
	k := 0
	for k < len(s) && s[k] == c {
		k++
	}
	return k >= n && strings.TrimSpace(s[k:]) == ""
}

func rewriteLinks(line, place string, allIndex *linkIndex, left map[string]bool, linked map[string]bool, refs map[string]string) string {
	var b strings.Builder
	for i := 0; i < len(line); {
		c := line[i]
		if c == '\\' && i+1 < len(line) {
			b.WriteString(line[i : i+2])
			i += 2
			continue
		}
		if c == '`' {
			n := 0
			for i+n < len(line) && line[i+n] == '`' {
				n++
			}
			if end := closingBackticks(line, i+n, n); end >= 0 {
				b.WriteString(line[i : end+n])
				i = end + n
			} else {
				b.WriteString(line[i : i+n])
				i += n
			}
			continue
		}
		if c == '!' && i+1 < len(line) && line[i+1] == '[' {
			if end, _, _, ok := parseLinkAt(line, i+1, refs); ok {
				b.WriteString(line[i:end])
				i = end
				continue
			}
		}
		if c == '[' {
			if end, text, target, ok := parseLinkAt(line, i, refs); ok {
				if resolved := resolveLeftTarget(place, target, allIndex); resolved != "" && left[resolved] {
					linked[resolved] = true
					b.WriteString(text)
					i = end
					continue
				}
				b.WriteString(line[i:end])
				i = end
				continue
			}
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

func resolveLeftTarget(place, target string, allIndex *linkIndex) string {
	if i := strings.IndexAny(target, "#?"); i >= 0 {
		target = target[:i]
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return ""
	}
	return allIndex.find(place, target)
}

// closingBackticks finds the start of the run of exactly n backticks that
// closes a code span, or -1 when there is none.
func closingBackticks(s string, from, n int) int {
	for i := from; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '`' {
			j++
		}
		if j-i == n {
			return i
		}
		i = j
	}
	return -1
}

func matchingBracket(s string, start int) int {
	depth := 0
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '`':
			n := 1
			for i+n < len(s) && s[i+n] == '`' {
				n++
			}
			if end := closingBackticks(s, i+n, n); end >= 0 {
				i = end + n - 1
			} else {
				i += n - 1
			}
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// parseLinkAt reads a markdown link or image starting at the '[' at start.
func parseLinkAt(line string, start int, refs map[string]string) (end int, text, target string, ok bool) {
	close := matchingBracket(line, start)
	if close < 0 {
		return 0, "", "", false
	}
	text = line[start+1 : close]
	rest := close + 1
	if rest < len(line) && line[rest] == '(' {
		dest, after, ok := inlineDestination(line, rest+1)
		if !ok {
			return 0, "", "", false
		}
		return after, text, dest, true
	}
	if rest < len(line) && line[rest] == '[' {
		labelEnd := matchingBracket(line, rest)
		if labelEnd < 0 {
			return 0, "", "", false
		}
		label := line[rest+1 : labelEnd]
		if strings.TrimSpace(label) == "" {
			label = text
		}
		dest, ok := refs[normalizeReferenceLabel(label)]
		if !ok {
			return 0, "", "", false
		}
		return labelEnd + 1, text, dest, true
	}
	if dest, ok := refs[normalizeReferenceLabel(text)]; ok {
		return close + 1, text, dest, true
	}
	return 0, "", "", false
}

// inlineDestination reads the destination and optional title of an inline
// link, starting just after '(', and gives the index after its ')'.
func inlineDestination(s string, pos int) (target string, end int, ok bool) {
	for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t' || s[pos] == '\n' || s[pos] == '\r') {
		pos++
	}
	if pos >= len(s) {
		return "", 0, false
	}
	if s[pos] == '<' {
		k := pos + 1
		for k < len(s) && s[k] != '>' && s[k] != '\n' {
			k++
		}
		if k >= len(s) || s[k] != '>' {
			return "", 0, false
		}
		target = s[pos+1 : k]
		pos = k + 1
	} else {
		start := pos
		depth := 0
		for pos < len(s) {
			c := s[pos]
			if c == '\\' && pos+1 < len(s) {
				pos += 2
				continue
			}
			switch {
			case c == '(':
				depth++
			case c == ')':
				if depth == 0 {
					goto scanTitle
				}
				depth--
			case c == ' ' || c == '\t' || c == '\n' || c == '\r':
				goto scanTitle
			}
			pos++
		}
	scanTitle:
		target = s[start:pos]
	}
	var quote byte
	for pos < len(s) {
		c := s[pos]
		if quote != 0 {
			if c == '\\' && pos+1 < len(s) {
				pos += 2
				continue
			}
			if c == quote {
				quote = 0
			}
			pos++
			continue
		}
		switch c {
		case ' ', '\t', '\n', '\r':
			pos++
		case '"', '\'':
			quote = c
			pos++
		case '(':
			depth := 1
			pos++
			for pos < len(s) && depth > 0 {
				if s[pos] == '\\' && pos+1 < len(s) {
					pos += 2
					continue
				}
				if s[pos] == '(' {
					depth++
				} else if s[pos] == ')' {
					depth--
				}
				pos++
			}
		case ')':
			return target, pos + 1, true
		default:
			return "", 0, false
		}
	}
	return "", 0, false
}
