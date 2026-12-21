package pdf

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
