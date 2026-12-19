package sign

import (
	"slices"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Status is how much is known about who must sign a page. The zero value is
// Unknown, so an unset Requirement blocks.
type Status uint8

// The statuses of a Requirement.
const (
	// Unknown: the front matter could not be read. Callers must treat this as
	// blocking, never as "none required".
	Unknown Status = iota
	// None: the page asks for no signatures.
	None
	// Required: somebody has to sign.
	Required
)

// String names the status.
func (s Status) String() string {
	switch s {
	case None:
		return "none"
	case Required:
		return "required"
	}
	return "unknown"
}

// Requirement is who must sign a page, or a change to one (see WhoMustSign).
//
// **invariant:** nobody is in both Signers and AnyOf, and both are empty unless
// Status is Required.
type Requirement struct {
	Status Status
	// Signers must all sign. They are normalised, de-duplicated, sorted email
	// addresses.
	Signers []string
	// AnyOf, when it is not empty, are people of whom at least one must sign as
	// well, in the same form: the signers of the published page, when the draft
	// keeps none of them. ParseRequirement never sets it.
	AnyOf []string
	// Why says what could not be read, for Unknown; empty otherwise.
	Why string
}

// Blocks reports whether publishing must wait: signers are required or the
// requirement cannot be read.
func (r Requirement) Blocks() bool { return r.Status != None }

// same reports whether two requirements ask for the same people.
func (r Requirement) same(o Requirement) bool {
	return r.Status == o.Status && slices.Equal(r.Signers, o.Signers) && slices.Equal(r.AnyOf, o.AnyOf)
}

// ParseRequirement reads who must sign page from its front matter.
//
// The signers are the `signatures:` key, or its alias `approvers:` when there
// is no `signatures:` key. A key's value is a list of addresses, or one
// string with the addresses split on spaces, commas, semicolons and line
// breaks; an empty or null value asks for nobody. Addresses are lower-cased
// and trimmed, blanks are dropped and duplicates are merged.
//
// **Ensures:** a page with no front matter, or none that mentions either key,
// is None. A block that is not valid YAML or not a mapping, a repeated key, a
// value that is neither text nor a list of text, and text that opens like a block, with a
// signers key in column 0 before its end, but whose delimiter lines are not
// exactly "---" (trailing spaces, extra dashes, blank lines before the opening,
// no closing line), are Unknown with a reason. Prose that merely mentions the
// key after a thematic break is None.
//
// The answer is the same with and without the page's `signed:` key, which no
// signature covers and the publish gate replaces: a page whose key hides a
// signers key, or a value one refers to, is Unknown.
func ParseRequirement(page []byte) Requirement {
	r := parseSigners(page)
	if bare := Strip(page); r.Status != Unknown && len(bare) != len(page) {
		if !r.same(parseSigners(bare)) {
			return Requirement{Why: "the signers depend on what is in signed:"}
		}
	}
	return r
}

// parseSigners is ParseRequirement for the page exactly as it is.
func parseSigners(page []byte) Requirement {
	l := split(page)
	if !l.has {
		if namesSignersInBlock(l.rest, false) {
			return Requirement{Why: "the front matter delimiters are not exact --- lines"}
		}
		return Requirement{Status: None}
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(l.inner), &doc); err != nil {
		return Requirement{Why: "the front matter is not valid YAML"}
	}
	if doc.Kind == 0 {
		return none(page)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return Requirement{Why: "the front matter is not a mapping"}
	}
	var sigs, apps *yaml.Node
	var nSigs, nApps int
	m := doc.Content[0]
	for i := 0; i+1 < len(m.Content); i += 2 {
		switch m.Content[i].Value {
		case "signatures":
			sigs, nSigs = m.Content[i+1], nSigs+1
		case "approvers":
			apps, nApps = m.Content[i+1], nApps+1
		}
	}
	if nSigs > 1 || nApps > 1 {
		return Requirement{Why: "a signers key appears twice"}
	}
	node := sigs
	if nSigs == 0 {
		node = apps
	}
	if node == nil {
		return none(page)
	}
	var v any
	if err := node.Decode(&v); err != nil {
		return Requirement{Why: "the signers cannot be read"}
	}
	var raw []string
	switch vv := v.(type) {
	case nil:
	case string:
		raw = strings.FieldsFunc(vv, func(r rune) bool {
			return r == ',' || r == ';' || r == '\n' || r == '\r' || r == '\t' || r == ' '
		})
	case []any:
		for _, it := range vv {
			switch s := it.(type) {
			case nil:
			case string:
				raw = append(raw, s)
			default:
				return Requirement{Why: "a signer is not text"}
			}
		}
	default:
		return Requirement{Why: "the signers are neither text nor a list"}
	}
	signers := normaliseSigners(raw)
	if len(signers) == 0 {
		return none(page)
	}
	return Requirement{Status: Required, Signers: signers}
}

// none is the answer for a recognised block that asks for nobody, unless its
// closing line is a near miss that hides a signers key from the parse.
func none(page []byte) Requirement {
	if namesSignersInBlock(string(page), true) {
		return Requirement{Why: "the closing front matter line is not an exact --- line"}
	}
	return Requirement{Status: None}
}

// isDelimiter reports whether a line looks like a front matter delimiter: three
// or more dashes and nothing else but spaces, tabs or a carriage return.
func isDelimiter(line string) bool {
	line = strings.TrimSpace(line)
	return strings.Count(line, "-") >= 3 && strings.Trim(line, "- \t") == ""
}

// namesSignersInBlock reports whether src opens with something that looks like
// a front matter block and has a signers key in column 0 inside it.
//
// The opening is the first line that is not blank, after any byte order mark,
// when it looks like a delimiter; the block runs to the next such line, or to
// the end. With inexactOnly, the answer is true only when that closing line is
// not an exact "---" line, which is the one case a recognised block still
// misreads.
func namesSignersInBlock(src string, inexactOnly bool) bool {
	src = strings.TrimPrefix(src, "\xef\xbb\xbf")
	lines := strings.Split(src, "\n")
	i := 0
	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	if i >= len(lines) || !isDelimiter(lines[i]) {
		return false
	}
	found, inexact := false, false
	for _, line := range lines[i+1:] {
		if isDelimiter(line) {
			inexact = strings.TrimRight(line, "\r") != "---"
			break
		}
		if name, ok := keyName(line); ok && (name == "signatures" || name == "approvers") {
			found = true
		}
	}
	return found && (!inexactOnly || inexact)
}

// NormaliseEmail is the form signer addresses are compared in: trimmed and
// lower-cased.
func NormaliseEmail(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// normaliseSigners trims, lower-cases, de-duplicates and sorts addresses,
// dropping blanks. It returns nil for none.
func normaliseSigners(in []string) []string {
	set := make(map[string]struct{}, len(in))
	var out []string
	for _, s := range in {
		s = NormaliseEmail(s)
		if s == "" {
			continue
		}
		if _, ok := set[s]; ok {
			continue
		}
		set[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
