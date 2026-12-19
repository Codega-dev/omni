package sign

import (
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// Errors WriteSigned and ReadSigned return.
var (
	// ErrNoFrontMatter means the page has no complete front matter block, so
	// there is no place for a `signed:` key that would leave the fingerprint
	// alone.
	ErrNoFrontMatter = errors.New("sign: page has no front matter block")
	// ErrUnreadable means the front matter is not a block-style YAML mapping,
	// the `signed:` value is not a list of mappings, or the page's signers could
	// not be read any more with the key in place.
	ErrUnreadable = errors.New("sign: front matter cannot be read")
	// ErrDuplicateSigned means the block has more than one `signed:` key.
	ErrDuplicateSigned = errors.New("sign: front matter has more than one signed key")
)

// SignedEntry is one signature recorded in a page's `signed:` block.
// Meaning and Fingerprint are empty in an entry written before they existed.
type SignedEntry struct {
	Email       string `yaml:"email"`
	Name        string `yaml:"name"`
	Title       string `yaml:"title"`
	SignedAt    string `yaml:"signed_at"` // RFC3339, as the caller formatted it
	Meaning     string `yaml:"meaning,omitempty"`
	Fingerprint string `yaml:"fingerprint,omitempty"`
}

// Legacy reports whether the entry predates meanings and fingerprints. It
// stays valid as history; it can never match a fingerprint.
func (e SignedEntry) Legacy() bool { return e.Fingerprint == "" }

// Strip returns page without its `signed:` key.
//
// Everything else stays: bytes, line endings, comments, blank lines, key order.
// The key is the line `signed:` and every line of its value, up to the next
// key; blank lines and column-0 comments after the value are not part of it.
//
// **Ensures:** a page with no front matter block, or no `signed:` key, comes
// back byte for byte; Strip is idempotent.
func Strip(page []byte) []byte {
	l := split(page)
	if !l.has {
		return page
	}
	cut := l.signedSpans()
	if len(cut) == 0 {
		return page
	}
	l.inner = withoutSpans(l.inner, cut)
	return l.join()
}

// ReadSigned reads the page's `signed:` block.
//
// **Ensures:** entries are in file order with their text as written; a page
// with no block, no `signed:` key, or an empty value has none.
//
// **On a value that is not a list of mappings:** returns ErrUnreadable.
// **On more than one `signed:` key:** returns ErrDuplicateSigned.
func ReadSigned(page []byte) ([]SignedEntry, error) {
	l := split(page)
	if !l.has {
		return nil, nil
	}
	spans := l.signedSpans()
	switch len(spans) {
	case 0:
		return nil, nil
	case 1:
	default:
		return nil, ErrDuplicateSigned
	}
	var doc struct {
		Signed []SignedEntry `yaml:"signed"`
	}
	text := l.inner[spans[0].start:spans[0].end]
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnreadable, err)
	}
	return doc.Signed, nil
}

// WriteSigned returns page with its `signed:` key set to entries.
//
// The key replaces the one the page has, or is added as the last key of the
// block. It is written one way: every value in double quotes, the block's own
// line ending. Empty entries remove the key.
//
// **Requires:** page has a front matter block whose YAML is a block-style
// mapping.
// **Ensures:** every byte outside the key is unchanged, so the fingerprint is
// the same, and WriteSigned(WriteSigned(p, e), e) equals WriteSigned(p, e).
// Signers that could be read (ParseRequirement) still can, and are the same.
//
// **On a page with no front matter block:** returns ErrNoFrontMatter, unless
// entries is empty, when the page comes back unchanged.
// **On front matter that is not a block-style mapping, or whose signers the key
// would make unreadable:** returns ErrUnreadable.
// **On more than one `signed:` key:** returns ErrDuplicateSigned.
func WriteSigned(page []byte, entries []SignedEntry) ([]byte, error) {
	return setSigned(page, renderSigned(entries))
}

// KeepSigned returns page with its `signed:` key as from has it, byte for byte
// but for the line endings, which are page's; a from without the key removes
// it. It is how the publish gate puts back a key that only it may change.
//
// **Ensures:** every byte outside the key is unchanged, so the fingerprint is
// the same.
// **On a page the key cannot be written to:** the errors of WriteSigned;
// ErrUnreadable when the page holds the key in a form only a YAML parser sees
// (see hiddenSigned).
func KeepSigned(page, from []byte) ([]byte, error) {
	if !DiffSigned(from, page).Tampered() {
		return page, nil
	}
	out, err := setSigned(page, strings.ReplaceAll(signedText(from), "\r\n", "\n"))
	if err == nil && hiddenSigned(out) && !hiddenSigned(from) {
		return nil, ErrUnreadable
	}
	return out, err
}

// setSigned replaces the page's `signed:` key with text, a rendering with "\n"
// line endings that is empty to remove the key.
func setSigned(page []byte, text string) ([]byte, error) {
	l := split(page)
	if !l.has {
		if text == "" {
			return page, nil
		}
		return nil, ErrNoFrontMatter
	}
	spans := l.signedSpans()
	if len(spans) > 1 {
		return nil, ErrDuplicateSigned
	}
	if err := checkMapping(withoutSpans(l.inner, spans)); err != nil {
		return nil, err
	}
	text = withEOL(text, l.eol)
	if len(spans) == 0 {
		l.inner += text
	} else {
		l.inner = l.inner[:spans[0].start] + text + l.inner[spans[0].end:]
	}
	out := l.join()
	// A block of two YAML documents, say, can read well until a key is added.
	// Published like that, its signers could be shed by the next draft.
	if was := ParseRequirement(page); was.Status != Unknown && !was.same(ParseRequirement(out)) {
		return nil, ErrUnreadable
	}
	return out, nil
}

// checkMapping reports ErrUnreadable unless inner is empty or one block-style
// YAML mapping.
func checkMapping(inner string) error {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(inner), &doc); err != nil {
		return fmt.Errorf("%w: %v", ErrUnreadable, err)
	}
	if doc.Kind == 0 {
		return nil
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return ErrUnreadable
	}
	if m := doc.Content[0]; m.Kind != yaml.MappingNode || m.Style&yaml.FlowStyle != 0 {
		return ErrUnreadable
	}
	return nil
}

// renderSigned writes entries as a `signed:` key with "\n" line endings, or ""
// for none.
func renderSigned(entries []SignedEntry) string {
	if len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("signed:\n")
	for _, e := range entries {
		fields := [][2]string{
			{"email", e.Email}, {"name", e.Name}, {"title", e.Title}, {"signed_at", e.SignedAt},
		}
		if e.Meaning != "" {
			fields = append(fields, [2]string{"meaning", e.Meaning})
		}
		if e.Fingerprint != "" {
			fields = append(fields, [2]string{"fingerprint", e.Fingerprint})
		}
		for i, f := range fields {
			lead := "    "
			if i == 0 {
				lead = "  - "
			}
			b.WriteString(lead + f[0] + ": " + quoteYAML(f[1]) + "\n")
		}
	}
	return b.String()
}

// quoteYAML writes s as one YAML double-quoted scalar on one line.
func quoteYAML(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == 0x2028 || r == 0x2029 || r == 0xfeff:
			b.WriteString(`\u` + strings.Repeat("0", 4-len(strconv.FormatInt(int64(r), 16))) + strconv.FormatInt(int64(r), 16))
		case !utf8.ValidRune(r):
			b.WriteString(`\uFFFD`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// SignedChange says what a save did to the `signed:` key relative to its base.
type SignedChange uint8

// The ways a save can treat `signed:`.
const (
	// SignedSame: the key is byte for byte what it was, or absent from both.
	SignedSame SignedChange = iota
	// SignedAdded: the base had no `signed:` key and the save has one.
	SignedAdded
	// SignedRemoved: the base had one and the save has none.
	SignedRemoved
	// SignedChanged: the entries differ.
	SignedChanged
	// SignedReformatted: the bytes differ and the entries do not, such as a
	// change of line endings, quoting, indentation or a comment inside.
	SignedReformatted
)

// String names the change.
func (c SignedChange) String() string {
	switch c {
	case SignedSame:
		return "same"
	case SignedAdded:
		return "added"
	case SignedRemoved:
		return "removed"
	case SignedChanged:
		return "changed"
	case SignedReformatted:
		return "reformatted"
	}
	return "unknown(" + strconv.Itoa(int(c)) + ")"
}

// Tampered reports whether the save touched `signed:` at all. Only the publish
// gate may write the key, so any value other than SignedSame is refused.
func (c SignedChange) Tampered() bool { return c != SignedSame }

// DiffSigned compares the `signed:` key of a saved page with its base.
//
// The comparison is on bytes first, so an edit that only reformats the key is
// a change, reported as SignedReformatted to let a caller say so. Everything
// outside the key is ignored. A page with no front matter has no key.
//
// **Ensures:** SignedSame exactly when the key's bytes are equal and saved does
// not gain the key in a form only a YAML parser sees (see hiddenSigned); a page
// whose front matter cannot be parsed is still compared by its key lines.
func DiffSigned(base, saved []byte) SignedChange {
	b, s := signedText(base), signedText(saved)
	switch {
	case b == s && hiddenSigned(saved) && !hiddenSigned(base):
		return SignedAdded
	case b == s:
		return SignedSame
	case b == "":
		return SignedAdded
	case s == "":
		return SignedRemoved
	}
	be, berr := ReadSigned(base)
	se, serr := ReadSigned(saved)
	if berr == nil && serr == nil && (len(be) == 0 && len(se) == 0 || reflect.DeepEqual(be, se)) {
		return SignedReformatted
	}
	return SignedChanged
}

// signedText is the bytes of every `signed:` key of page.
func signedText(page []byte) string {
	l := split(page)
	if !l.has {
		return ""
	}
	var b strings.Builder
	for _, s := range l.signedSpans() {
		b.WriteString(l.inner[s.start:s.end])
	}
	return b.String()
}

// hiddenSigned reports whether page has a `signed` key that is not a line of
// its own saying so, such as one written with an escape, inside braces or
// brought in by a YAML merge. WriteSigned never makes one, and a reader that
// parses the YAML would take it for an approval.
func hiddenSigned(page []byte) bool {
	l := split(page)
	if !l.has {
		return false
	}
	var m map[any]any
	if yaml.Unmarshal([]byte(withoutSpans(l.inner, l.signedSpans())), &m) != nil {
		return false
	}
	_, ok := m[signedKey]
	return ok
}
