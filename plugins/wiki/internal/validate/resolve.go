package validate

import (
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/yuin/goldmark/util"
)

// schemeRE matches a URL scheme such as https:, mailto: or icon:.
var schemeRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

// external reports a target that names no file of the wiki: another site, a
// mail address, a data URI or any other scheme. An address of the application that
// shows the wiki ("#/yard/cranes/") is one too: it can lead to a page of another
// repository, which this one's files do not tell. No heading's anchor begins with "/".
func external(t string) bool {
	return strings.HasPrefix(t, "#/") || strings.HasPrefix(t, "//") || schemeRE.MatchString(t)
}

// splitTarget cuts a link target into its path as written (query removed)
// and its anchor, "#" excluded. hasAnchor tells "p" from "p#".
func splitTarget(t string) (pathPart, anchor string, hasAnchor bool) {
	pathPart = t
	if i := strings.IndexByte(t, '#'); i >= 0 {
		pathPart, anchor, hasAnchor = t[:i], t[i+1:], true
	}
	if i := strings.IndexByte(pathPart, '?'); i >= 0 {
		pathPart = pathPart[:i]
	}
	return
}

// decode reads a link's address as a reader's browser gets it: without the
// backslashes markdown needs before some characters, as in "scan-\(all\)", and
// with the percent codes resolved.
func decode(written string) string {
	plain := string(util.UnescapePunctuations([]byte(written)))
	if d, err := url.PathUnescape(plain); err == nil {
		return d
	}
	return plain
}

// fileSet is what link resolution needs to know about a tree.
type fileSet interface {
	has(p string) bool
	// foldMatches lists the existing paths equal to p ignoring case.
	foldMatches(p string) []string
	// byName lists the existing non-page files whose base name, lowercased,
	// is name.
	byName(name string) []string
	// languages is how the wiki keeps its languages.
	languages() Languages
	// byAddress lists the existing pages with this addressKey.
	byAddress(key string) []string
	// redirects are the wiki's own, nil for none.
	redirects() *Redirects
}

// resolution is where a link target leads.
type resolution struct {
	// File is the path of the file the target names ("" when none).
	File string
	// Away is the address of the application ("#/...") that a redirect gives for the
	// target, when File is "".
	Away string
	// Fixes are unambiguous replacements for the whole target when File is "".
	Fixes []Fix
}

// suffixes are the forms a page link may take: the file itself, a page
// without its extension, and a folder page. A deck of slides comes after the
// markdown page of the same address.
var suffixes = []string{"", ".md", "/_index.md", "/index.md", ".ss", "/_index.ss"}

// join resolves the path part of a link written in file from, to a clean
// repo-relative path. ok is false when it escapes the repo.
func join(from, written string) (string, bool) {
	var p string
	if strings.HasPrefix(written, "/") {
		p = path.Clean(written)
		p = strings.TrimPrefix(p, "/")
	} else {
		p = path.Join(path.Dir(from), written)
	}
	if p == ".." || strings.HasPrefix(p, "../") {
		return "", false
	}
	return p, true
}

// candidates lists the files a clean path may stand for, in order.
func candidates(p string) []string {
	if p == "." || p == "" {
		return []string{"_index.md", "index.md", "_index.ss"}
	}
	out := make([]string, len(suffixes))
	for i, s := range suffixes {
		out[i] = p + s
	}
	return out
}

// resolve finds the file the link target (in file from) names.
//
// In a wiki with languages the page's own decides where a link that starts with
// "/" leads, and file names may end in theirs: see Languages.places and
// Languages.files.
//
// **Requires:** target has a non-empty path part and is not external.
// **Ensures:** an exact match wins, then the wiki's redirects (RedirectsFile).
// Otherwise Fixes lists the unambiguous repairs: a unique case-only correction, or a
// leading "/" on a multi-segment relative path that only resolves from the root.
// Without one, File is the only page whose address is the same as a site generator
// writes it (addressKey), so "/first-steps/" finds "First Steps.md".
func resolve(fs fileSet, from, target string) resolution {
	written, anchor, hasAnchor := splitTarget(target)
	suffix := ""
	if hasAnchor {
		suffix = "#" + anchor
	}
	decoded := decode(written)
	p, ok := join(from, decoded)
	if !ok {
		return resolution{}
	}
	lang := fs.languages()
	find := func(places []string) string {
		for _, at := range places {
			for _, c := range lang.files(from, at) {
				if fs.has(c) {
					return c
				}
			}
		}
		return ""
	}
	places := lang.places(from, p, strings.HasPrefix(decoded, "/"))
	if file := find(places); file != "" {
		return resolution{File: file}
	}
	for _, at := range places {
		to := fs.redirects().to(at)
		if strings.HasPrefix(to, "#/") {
			return resolution{Away: to}
		}
		if to == "" {
			continue
		}
		dest, _, _ := splitTarget(to)
		if dp, ok := join("", unescaped(dest)); ok {
			dests := lang.places(from, dp, true)
			if file := find(dests); file != "" {
				return resolution{File: file}
			}
			if file := byAddress(fs, dests); file != "" {
				return resolution{File: file}
			}
		}
	}
	var res resolution
	// A relative path of several segments that resolves from the root only.
	if !strings.HasPrefix(written, "/") && strings.Contains(strings.Trim(written, "/"), "/") {
		if rp, ok := join("", "/"+decoded); ok {
			if find(lang.places(from, rp, true)) != "" {
				res.Fixes = append(res.Fixes, Fix{Label: "Change to /" + strings.TrimPrefix(written, "/"), Replace: "/" + written + suffix})
			}
		}
	}
	// A path that differs only in letter case.
	if len(res.Fixes) == 0 && !strings.Contains(written, "%") {
		for _, at := range places {
			if fix, ok := caseFixIn(fs, at, written, suffixes); ok {
				res.Fixes = append(res.Fixes, Fix{Label: "Change to " + fix, Replace: fix + suffix})
				break
			}
		}
	}
	if len(res.Fixes) == 0 {
		res.File = byAddress(fs, places)
	}
	return res
}

// byAddress is the page with the address of one of places, the first of them that has
// any, "" when that one has several.
func byAddress(fs fileSet, places []string) string {
	for _, at := range places {
		if found := fs.byAddress(addressKey(at)); len(found) > 0 {
			if len(found) == 1 {
				return found[0]
			}
			return ""
		}
	}
	return ""
}

// caseFixIn returns written with its segments' case corrected, when exactly
// one existing file matches p plus one of sfxs ignoring case.
func caseFixIn(fs fileSet, p, written string, sfxs []string) (string, bool) {
	var match, sfx string
	for _, s := range sfxs {
		c := p + s
		if p == "." || p == "" {
			continue
		}
		ms := fs.foldMatches(c)
		if len(ms) == 1 {
			if match != "" {
				return "", false
			}
			match, sfx = ms[0], s
		} else if len(ms) > 1 {
			return "", false
		}
	}
	if match == "" {
		return "", false
	}
	actual := strings.Split(strings.TrimSuffix(match, sfx), "/")
	// Written segments that name something: dots and empties name nothing.
	var idx []int
	segs := strings.Split(written, "/")
	for i, s := range segs {
		if s != "" && s != "." && s != ".." {
			idx = append(idx, i)
		}
	}
	if len(idx) > len(actual) {
		return "", false
	}
	tail := actual[len(actual)-len(idx):]
	changed := false
	for k, i := range idx {
		if !strings.EqualFold(segs[i], tail[k]) {
			return "", false
		}
		if segs[i] != tail[k] {
			segs[i] = tail[k]
			changed = true
		}
	}
	if !changed {
		return "", false
	}
	return strings.Join(segs, "/"), true
}
