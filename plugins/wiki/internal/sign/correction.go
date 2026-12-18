package sign

import (
	"fmt"
	"strings"

	"example.com/omni-plugin-wiki/internal/frontmatter"
)

// Page is one copy of a page, which may not exist.
type Page struct {
	Bytes  []byte
	Exists bool
}

// RefusalCode names a rule a minor correction broke.
type RefusalCode string

// The rules a minor correction can break.
const (
	// RefusedNotPublished: trunk has no copy, so there is nothing to keep.
	RefusedNotPublished RefusalCode = "not_published"
	// RefusedDeleted: the draft deletes the page, which one of its signers has to
	// approve.
	RefusedDeleted RefusalCode = "deleted"
	// RefusedVersionChanged: the draft changed the page's version.
	RefusedVersionChanged RefusalCode = "version_changed"
	// RefusedSignersUnreadable: a required-signers list could not be read.
	RefusedSignersUnreadable RefusalCode = "signers_unreadable"
	// RefusedSignersChanged: the draft changed who must sign.
	RefusedSignersChanged RefusalCode = "signers_changed"
	// RefusedNothingRequired: neither copy asks for signatures.
	RefusedNothingRequired RefusalCode = "nothing_required"
	// RefusedSignedUnreadable: trunk's `signed:` block could not be read, or not
	// be put into the draft's page.
	RefusedSignedUnreadable RefusalCode = "signed_unreadable"
	// RefusedNotSigned: trunk's copy lacks a required signer's signature.
	RefusedNotSigned RefusalCode = "not_signed"
)

// Refusal is one reason a page may not keep trunk's signatures.
type Refusal struct {
	Code RefusalCode
	// Message is for the person who asked, in a sentence.
	Message string
}

// Correction is the answer of MinorCorrection.
type Correction struct {
	// Refusals are the broken rules; empty when the page may keep trunk's
	// signatures.
	Refusals []Refusal
	// Page is the draft's page carrying trunk's approval; nil when refused.
	Page []byte
}

// Allowed reports whether the page may keep trunk's signatures.
func (c Correction) Allowed() bool { return len(c.Refusals) == 0 }

// MinorCorrection decides whether a draft's page may be published as a minor
// correction, keeping the signatures trunk's copy already has, and builds the
// page that ships.
//
// The signatures are trunk's, never the draft's, so a `signed:` block typed
// into a draft cannot pass for an approval. The correction may not change the
// approval itself, so all of these hold:
//
//   - trunk has the page, and so has the draft;
//   - the draft's version is trunk's, or is the version the page had where the
//     draft branched (base), meaning the draft left the version alone and only
//     trunk moved it on; versions are compared as written;
//   - both copies name the same required signers, and name some;
//   - trunk's `signed:` block names every one of them.
//
// Every broken rule gives a Refusal, in that order. When allowed, the page is
// the draft's body with trunk's approval:
//
//   - if the draft has no front matter edit of its own, a key other than
//     `signed:` whose value differs both from trunk's and from base's (any
//     difference from trunk when base does not exist), the page is trunk's
//     front matter block byte for byte, then the draft's text after it;
//   - otherwise it is the draft with its one-line `version:` entry replaced by
//     trunk's line, when each side has exactly one, and its `signed:` key
//     replaced by trunk's, as trunk wrote it.
//
// **Ensures:** the text after the front matter is the draft's, byte for byte;
// the page's version is trunk's whenever the first form applies or both sides
// hold a one-line entry; MinorCorrection of its own result returns that result.
//
// **On a draft or trunk copy with no front matter block:** the draft's
// required signers cannot match, so the correction is refused.
func MinorCorrection(trunk, draft, base Page) Correction {
	if !trunk.Exists {
		return refuse(RefusedNotPublished, "this page has not been published, so it has no previous signatures")
	}
	if !draft.Exists {
		return refuse(RefusedDeleted, "the draft deletes the page, so one of its signers has to sign that")
	}
	var out []Refusal
	add := func(c RefusalCode, format string, a ...any) {
		out = append(out, Refusal{Code: c, Message: fmt.Sprintf(format, a...)})
	}

	tv, dv := version(trunk.Bytes), version(draft.Bytes)
	if dv != tv && !(base.Exists && version(base.Bytes) == dv) {
		add(RefusedVersionChanged, "the version changed from %q to %q, so it needs new signatures", tv, dv)
	}
	treq, dreq := ParseRequirement(trunk.Bytes), ParseRequirement(draft.Bytes)
	switch {
	case treq.Status == Unknown || dreq.Status == Unknown:
		add(RefusedSignersUnreadable, "its required signers could not be read, so it needs new signatures")
	case treq.Status != dreq.Status || strings.Join(treq.Signers, ",") != strings.Join(dreq.Signers, ","):
		add(RefusedSignersChanged, "its required signers changed, so it needs new signatures")
	case dreq.Status == None:
		add(RefusedNothingRequired, "it needs no signatures")
	default:
		signed, err := ReadSigned(trunk.Bytes)
		if err != nil {
			add(RefusedSignedUnreadable, "the published page's signatures could not be read")
			break
		}
		by := map[string]bool{}
		for _, e := range signed {
			by[NormaliseEmail(e.Email)] = true
		}
		var missing []string
		for _, s := range dreq.Signers {
			if !by[s] {
				missing = append(missing, s)
			}
		}
		if len(missing) > 0 {
			add(RefusedNotSigned, "the published page is not signed by %s", strings.Join(missing, ", "))
		}
	}
	if len(out) > 0 {
		return Correction{Refusals: out}
	}
	page, ok := keptPage(trunk.Bytes, draft.Bytes, base)
	if !ok {
		return refuse(RefusedSignedUnreadable, "the published page's signatures can't be written in the draft's settings")
	}
	return Correction{Page: page}
}

// refuse is a Correction with one Refusal.
func refuse(c RefusalCode, msg string) Correction {
	return Correction{Refusals: []Refusal{{Code: c, Message: msg}}}
}

// version is the page's version as written.
func version(page []byte) string {
	meta, _, _ := frontmatter.Extract(page)
	return meta.Version
}

// keptPage builds the page a correction ships; ok is false when trunk's
// `signed:` key cannot take the place of the draft's.
//
// **Requires:** trunk and draft each have a front matter block (the signer
// rules guarantee it).
func keptPage(trunk, draft []byte, base Page) (page []byte, ok bool) {
	tl, dl := split(trunk), split(draft)
	if !tl.has || !dl.has {
		return nil, false
	}
	if !ownFrontMatterEdits(dl, tl, base) {
		return []byte(tl.bom + tl.open + tl.inner + tl.closing + dl.rest), true
	}
	if line, ok := versionLine(tl); ok {
		dl = replaceVersionLine(dl, line)
	}
	var kept strings.Builder
	for _, s := range tl.signedSpans() {
		kept.WriteString(tl.inner[s.start:s.end])
	}
	out, err := setSigned(dl.join(), kept.String())
	if err != nil || hiddenSigned(out) && !hiddenSigned(trunk) {
		return nil, false
	}
	return out, true
}

// ownFrontMatterEdits reports whether the draft's block holds a value that is
// the draft's own: a key other than `signed`, whose text differs from trunk's
// and also from the base's. With no base every difference from trunk counts.
func ownFrontMatterEdits(draft, trunk layout, base Page) bool {
	d, t := keyTexts(draft), keyTexts(trunk)
	var b map[string]string
	if base.Exists {
		if bl := split(base.Bytes); bl.has {
			b = keyTexts(bl)
		}
	}
	differs := func(x, y map[string]string, key string) bool {
		xv, xok := x[key]
		yv, yok := y[key]
		return xok != yok || xv != yv
	}
	keys := map[string]bool{}
	for k := range d {
		keys[k] = true
	}
	for k := range t {
		keys[k] = true
	}
	for k := range keys {
		if k == signedKey || !differs(d, t, k) {
			continue
		}
		if b == nil || differs(d, b, k) {
			return true
		}
	}
	return false
}

// keyTexts maps each top-level key to its trimmed text; a repeated key keeps
// the last.
func keyTexts(l layout) map[string]string {
	m := map[string]string{}
	for _, s := range scanKeys(l.inner) {
		m[s.name] = strings.TrimSpace(l.inner[s.start:s.end])
	}
	return m
}

// versionLine finds the block's single one-line `version:` entry and returns
// its text without the line ending.
func versionLine(l layout) (string, bool) {
	s, ok := versionSpan(l)
	if !ok {
		return "", false
	}
	return strings.TrimRight(l.inner[s.start:s.end], "\r\n"), true
}

// versionSpan finds the block's single `version:` key when it is one line with
// its value written on it, not a block scalar.
func versionSpan(l layout) (span, bool) {
	var found []span
	for _, s := range scanKeys(l.inner) {
		if s.name == "version" {
			found = append(found, s)
		}
	}
	if len(found) != 1 {
		return span{}, false
	}
	s := found[0]
	text := l.inner[s.start:s.end]
	if strings.Count(strings.TrimRight(text, "\r\n"), "\n") != 0 {
		return span{}, false
	}
	_, value, _ := strings.Cut(strings.TrimRight(text, "\r\n"), ":")
	value = strings.TrimSpace(value)
	if value == "" || value[0] == '|' || value[0] == '>' {
		return span{}, false
	}
	return s, true
}

// replaceVersionLine swaps the draft's one-line version entry for line, keeping
// the draft's own line ending; the layout is unchanged when it has none.
func replaceVersionLine(l layout, line string) layout {
	s, ok := versionSpan(l)
	if !ok {
		return l
	}
	text := l.inner[s.start:s.end]
	eol := text[len(strings.TrimRight(text, "\r\n")):]
	l.inner = l.inner[:s.start] + line + eol + l.inner[s.end:]
	return l
}
