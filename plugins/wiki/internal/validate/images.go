package validate

import (
	"fmt"
	"path"
	"sort"
	"strings"
)

// imageResolution is where an image address leads.
type imageResolution struct {
	// Named is false for an address that names no file of the wiki: empty,
	// another site, any scheme (icon:, data:, https:) or a bare #anchor.
	Named bool
	// File is the file the address names ("" when none exists).
	File string
	// Fixes are replacements for the whole address when File is "": a
	// case-only correction, a shared image the page reached the wrong way,
	// then files of the same name. At most maxImageFixes in all.
	Fixes []Fix
}

const maxImageFixes = 3

// sharedImages is where /images/... leads: the repository's shared image
// folder. /static/images/... names the same files by their path.
const sharedImages = "static/images/"

// imageCandidates are the files an image path may stand for: the path itself
// and, for images/..., the shared folder.
func imageCandidates(p string) []string {
	if strings.HasPrefix(p, "images/") {
		return []string{p, "static/" + p}
	}
	return []string{p}
}

// resolveImage finds the file an image address (written in page from) names.
//
// An address is a path to a file, not a page: it has no ".md" or folder-page
// forms. A relative one resolves from the page's own folder (a folder page
// from its folder), an absolute one from the repository root, and /images/x
// also leads to static/images/x. The query and fragment are ignored and the
// path may be percent-encoded. A path that leaves the repository names a file
// that does not exist.
//
// **Ensures:** an exact match wins; otherwise File is "" and, when wantFixes,
// Fixes lists the repairs.
func resolveImage(fs fileSet, from, target string, wantFixes bool) imageResolution {
	t := strings.TrimSpace(target)
	if t == "" || external(t) || strings.HasPrefix(t, "#") {
		return imageResolution{}
	}
	written, _, _ := splitTarget(t)
	if written == "" {
		return imageResolution{}
	}
	decoded := decode(written)
	res := imageResolution{Named: true}
	p, ok := join(from, decoded)
	if !ok {
		return res
	}
	for _, c := range imageCandidates(p) {
		if fs.has(c) {
			res.File = c
			return res
		}
	}
	if !wantFixes {
		return res
	}
	rest := t[len(written):] // query and fragment, kept by every fix
	add := func(replace string) {
		replace += rest
		for _, f := range res.Fixes {
			if f.Replace == replace {
				return
			}
		}
		if len(res.Fixes) < maxImageFixes {
			res.Fixes = append(res.Fixes, Fix{Label: "Change to " + replace, Replace: replace})
		}
	}
	absolute := strings.HasPrefix(written, "/")

	// A path that differs only in letter case.
	if !strings.Contains(written, "%") {
		for _, c := range imageCandidates(p) {
			if len(fs.foldMatches(c)) == 0 {
				continue
			}
			if fix, ok := caseFixIn(fs, c, written, []string{""}); ok {
				add(fix)
			}
			break
		}
	}
	// A shared image reached by a path that does not lead there.
	if !absolute {
		if i := indexComponent(decoded, "images/"); i >= 0 {
			tail := decoded[i+len("images/"):]
			if fs.has(sharedImages + tail) {
				add("/images/" + tail)
			}
		}
	}
	// Files of the same name elsewhere: nearest first, then the shared folder.
	cands := fs.byName(strings.ToLower(path.Base(p)))
	dir := path.Dir(from)
	sort.Slice(cands, func(i, j int) bool {
		a, b := sharedPrefix(dir, cands[i]), sharedPrefix(dir, cands[j])
		if a != b {
			return a > b
		}
		// Then the shared folder, then alphabetical.
		si, sj := strings.HasPrefix(cands[i], sharedImages), strings.HasPrefix(cands[j], sharedImages)
		if si != sj {
			return si
		}
		return cands[i] < cands[j]
	})
	for _, c := range cands {
		add(imageRef(from, c, absolute))
	}
	return res
}

// ResolveImage is where an image address written in page from leads in a tree,
// for callers outside the rules. has reports whether the tree holds a
// repository path. See resolveImage for how an address is read.
//
// **Requires:** from is the page's repository-relative path with "/"
// separators; has is not nil.
// **Ensures:** named is false for an address that names no repository file
// (another site, any scheme, a bare #anchor); otherwise file is the path it
// leads to, "" when the tree holds none. It is the answer the broken_image
// rule and the link index use, so the three cannot disagree.
func ResolveImage(has func(path string) bool, from, target string) (file string, named bool) {
	return linkedImage(pathSet(has), from, target)
}

// pathSet is a fileSet that only knows which paths exist: enough to resolve an
// address, with no repairs to offer.
type pathSet func(string) bool

func (h pathSet) has(p string) bool           { return h(p) }
func (h pathSet) foldMatches(string) []string { return nil }
func (h pathSet) byName(string) []string      { return nil }
func (h pathSet) languages() Languages        { return Languages{} }
func (h pathSet) byAddress(string) []string   { return nil }
func (h pathSet) redirects() *Redirects       { return nil }

// indexComponent is the index of sub in s where it starts a path component, or
// -1: "dm-images/x" does not hold "images/".
func indexComponent(s, sub string) int {
	for off := 0; off < len(s); {
		i := strings.Index(s[off:], sub)
		if i < 0 {
			return -1
		}
		i += off
		if i == 0 || s[i-1] == '/' {
			return i
		}
		off = i + 1
	}
	return -1
}

// sharedPrefix counts the leading folders dir and file have in common.
func sharedPrefix(dir, file string) int {
	n := 0
	d := strings.Split(dir, "/")
	f := strings.Split(file, "/")
	for n < len(d) && n < len(f)-1 && d[n] == f[n] && d[n] != "." {
		n++
	}
	return n
}

// imageRef writes the address of repo file f as seen from page from: a shared
// image as /images/..., any other file root-relative when the original was
// absolute and relative to the page otherwise.
func imageRef(from, f string, absolute bool) string {
	if tail, ok := strings.CutPrefix(f, sharedImages); ok {
		return "/images/" + tail
	}
	if absolute {
		return "/" + f
	}
	var d []string
	if dir := path.Dir(from); dir != "." {
		d = strings.Split(dir, "/")
	}
	parts := strings.Split(f, "/")
	n := 0
	for n < len(d) && n < len(parts)-1 && d[n] == parts[n] {
		n++
	}
	return strings.Repeat("../", len(d)-n) + strings.Join(parts[n:], "/")
}

// imageFindings runs the image rule over page pg at path p.
//
// **Ensures:** one broken_image error per image that names a file the tree
// does not hold, in document order, with the repairs of resolveImage.
func (v *View) imageFindings(p string, pg *Parsed) []Finding {
	var out []Finding
	for _, im := range pg.Images {
		r := resolveImage(v, p, im.Target, true)
		if !r.Named || r.File != "" {
			continue
		}
		written, _, _ := splitTarget(strings.TrimSpace(im.Target))
		out = append(out, Finding{
			Severity: SeverityError, Code: CodeBrokenImage,
			Message: fmt.Sprintf("This image points to %s, which doesn't exist.", written),
			Anchor:  Anchor{Kind: AnchorImage, Target: im.Target, Occurrence: im.Occurrence},
			Fixes:   r.Fixes, Line: im.Line, Column: im.Col,
		})
	}
	return out
}
