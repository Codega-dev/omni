// Package validate checks the links of wiki pages against the tree of a
// draft: links to pages that do not exist, #anchors to headings that do not
// exist, and links with no destination. It also answers which findings a
// change causes (including inbound links broken by a delete) and which pages
// link to a page.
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
)

// Anchor kinds. Only AnchorLink is produced by the link rules; the others
// are listed so the shape is the whole of the editor's contract.
const (
	AnchorFile  = "file"
	AnchorKey   = "key"
	AnchorLink  = "link"
	AnchorImage = "image"
)

// Anchor says where a finding sits in the document.
type Anchor struct {
	Kind       string `json:"kind"`
	Key        string `json:"key,omitempty"`
	Target     string `json:"target,omitempty"`
	Occurrence int    `json:"occurrence,omitempty"`
}

// Fix is a replacement for the target of the link a finding is about.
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
