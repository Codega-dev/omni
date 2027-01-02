// Package validate checks wiki pages against the tree of a draft: links to
// pages that do not exist, #anchors to headings that do not exist, links with
// no destination, images that name no file, characters of a page's text no
// bundled font can draw, and (given a Schema) the front matter. It also
// answers which findings a change causes (including inbound links and images
// broken by a delete) and which pages link to a page.
//
// Findings use the JSON shape of an editor's host validator exactly:
// {severity, message, anchor:{kind,key,target,occurrence}, fixes:[{label,
// replace}]}, with occurrence 0-based among links that share a target, in
// document order (table cells in row order). Extra fields (code, line,
// column, new) ride along for the server and the draft list.
//
// **invariant:** a Snapshot and a View are immutable once built, so they are
// safe to share between requests; the Engine's caches are guarded by its
// mutex.
package validate

// Severities of a Finding.
const (
	SeverityError   = "error"
	SeverityWarning = "warning"
)

// Finding codes.
const (
	CodeBrokenLink   = "broken_link"
	CodeBrokenAnchor = "broken_anchor"
	CodeEmptyLink    = "empty_link"
	CodeBrokenImage  = "broken_image"
	// CodeUnprintableCharacter is a character of a page's text no bundled font
	// can draw, which prints as an empty box (warning).
	CodeUnprintableCharacter = "unprintable_character"
	// CodeConflictMarkers is a merge left unfinished in the text (error).
	CodeConflictMarkers = "conflict_markers"
	// CodeTranslationDiffers is a translation with other blocks, items, columns,
	// links or images than the default language's page (warning).
	CodeTranslationDiffers = "translation_differs"
	// CodeNotADeck is a deck file that cannot be read as a deck (error), and
	// CodeDeckMarkup a part of a deck that does not come out as meant (warning).
	CodeNotADeck   = "not_a_deck"
	CodeDeckMarkup = "deck_markup"
)

// Anchor kinds. AnchorLink, AnchorImage, AnchorKey (front-matter keys),
// AnchorText (one character of a page's text) and AnchorFile (a whole-file
// finding, no key) are all produced.
const (
	AnchorFile  = "file"
	AnchorKey   = "key"
	AnchorLink  = "link"
	AnchorImage = "image"
	// AnchorText is one character of a page's text: its Key names the
	// character (U+2714) and Line and Column say where it prints.
	AnchorText = "text"
)

// Anchor says where a finding sits in the document.
type Anchor struct {
	Kind       string `json:"kind"`
	Key        string `json:"key,omitempty"`
	Target     string `json:"target,omitempty"`
	Occurrence int    `json:"occurrence,omitempty"`
}

// Fix is a replacement for the thing a finding is about: the target of a link
// or image; for a key anchor, the corrected key name (a case typo) or the new
// value text (a bare scalar, quoted).
type Fix struct {
	Label   string `json:"label"`
	Replace string `json:"replace"`
}

// Finding is one problem in one file.
type Finding struct {
	Severity string `json:"severity"`
	Message  string `json:"message"`
	Anchor   Anchor `json:"anchor"`
	Fixes    []Fix  `json:"fixes,omitempty"`

	// Code is the stable rule name (CodeBrokenLink and so on).
	Code string `json:"code"`
	// Line and Column are 1-based positions in the file's source; a display
	// hint only.
	Line   int `json:"line,omitempty"`
	Column int `json:"column,omitempty"`
	// New is true when the change under validation causes this finding.
	New bool `json:"new"`
}

// fingerprint identifies a finding across states. Line numbers move, so they
// are not part of it.
type fingerprint struct {
	path, code, key, target string
}

func (f Finding) fingerprint(path string) fingerprint {
	return fingerprint{path, f.Code, f.Anchor.Key, f.Anchor.Target}
}

// FileResult is the findings for one file.
type FileResult struct {
	Path     string    `json:"path"`
	Findings []Finding `json:"findings"`
}

// Counts totals a Result.
type Counts struct {
	Errors    int `json:"errors"`
	Warnings  int `json:"warnings"`
	NewErrors int `json:"new_errors"`
}

// Result is what Validate answers.
type Result struct {
	Files  []FileResult `json:"files"`
	Counts Counts       `json:"counts"`
}
