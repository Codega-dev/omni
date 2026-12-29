package validate

import (
	"cmp"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/ricochet2200/glimmer/slidescript"

	"example.com/omni-plugin-wiki/internal/urlize"
	"example.com/omni-plugin-wiki/internal/wikitree"
)

// RedirectsFile is the file in the wiki's folder that says where addresses lead
// that no page has: those of pages that were moved, and those from before the wiki
// was here. Its form is the one that Netlify, Cloudflare Pages and GitLab Pages
// read, one redirect a line:
//
//	# from          to
//	/old/setup      /guides/setup
//	/staff/*        /people/:splat
//	/runbook/*      #/runbooks/:splat
//
// Both are addresses from the wiki's root, percent-encoded, so that neither holds a
// space. A "*" at the end stands for the rest of the address, which :splat puts into
// the other. A target that starts with "#/" is an address of the application, such as
// a page of another repository. What follows the target, a status or a comment, is
// not read.
//
// **invariant:** a page that exists is found before any redirect is looked at, and a
// redirect never leads to another one.
const RedirectsFile = "_redirects"

// Redirects are the lines of a RedirectsFile. nil has none.
type Redirects struct {
	exact map[string]string // by the address as written
	alike map[string]string // by addressKey
	rest  []splat           // as written; the first that fits counts
}

type splat struct{ from, to string } // from without its "*", lower-cased

// ParseRedirects reads a RedirectsFile. The first line for an address counts.
//
// **Ensures:** a line that is no redirect is left out and named in problems; the
// others count.
func ParseRedirects(text []byte) (r *Redirects, problems []string) {
	r = &Redirects{exact: map[string]string{}, alike: map[string]string{}}
	for i, line := range strings.Split(strings.TrimPrefix(string(text), "\ufeff"), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		bad := func(why string) {
			problems = append(problems, fmt.Sprintf("%s, line %d: %s", RedirectsFile, i+1, why))
		}
		if len(f) < 2 {
			bad("an address and where it leads belong on one line")
			continue
		}
		from, to := unescaped(f[0]), f[1]
		if !strings.HasPrefix(from, "/") || !strings.HasPrefix(to, "/") && !strings.HasPrefix(to, "#/") || strings.HasPrefix(to, "//") {
			bad("an address starts with /")
			continue
		}
		if head, ok := strings.CutSuffix(from, "/*"); ok {
			if strings.Contains(head, "*") {
				bad("a * stands at the end only")
				continue
			}
			r.rest = append(r.rest, splat{strings.ToLower(head) + "/", to})
			continue
		}
		if strings.Contains(from, "*") {
			bad("a * stands at the end only, after a /")
			continue
		}
		if at := strings.Trim(from, "/"); r.exact[at] == "" {
			r.exact[at] = to
		}
		if key := addressKey(from); r.alike[key] == "" {
			r.alike[key] = to
		}
	}
	return r, problems
}

// to is where the address p leads, "" when no line says.
func (r *Redirects) to(p string) string {
	if r == nil {
		return ""
	}
	if to := cmp.Or(r.exact[strings.Trim(p, "/")], r.alike[addressKey(p)]); to != "" {
		return to
	}
	at := "/" + strings.Trim(p, "/") + "/"
	for _, s := range r.rest {
		if len(at) >= len(s.from) && strings.EqualFold(at[:len(s.from)], s.from) {
			var kept []string
			for _, seg := range strings.Split(strings.TrimSuffix(at[len(s.from):], "/"), "/") {
				kept = append(kept, url.PathEscape(seg))
			}
			return strings.ReplaceAll(s.to, ":splat", strings.Join(kept, "/"))
		}
	}
	return ""
}

// addressKey is what two forms of one address have in common: letter case, a "/" at
// the end, ".md" or ".ss", the name of a folder's page, and what a site generator makes of a
// file's name (urlize) are left out of it. "Guides/First Steps.md",
// "/guides/first-steps/" and "guides/first-steps" are one.
func addressKey(p string) string {
	p = strings.TrimSuffix(strings.TrimSuffix(strings.Trim(path.Clean("/"+p), "/"), ".md"), slidescript.Extension)
	if b := path.Base(p); b == "_index" || b == "index" {
		p = strings.TrimSuffix(strings.TrimSuffix(p, b), "/")
	}
	if p == "" {
		return ""
	}
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = urlize.Slug(s)
	}
	return strings.Join(segs, "/")
}

// pageKey is the addressKey of the page at file, without the language its name ends in.
func (l Languages) pageKey(file string) string {
	stem := strings.TrimSuffix(strings.TrimSuffix(file, ".md"), slidescript.Extension)
	for _, e := range Endings(l.language(file)) {
		if s, ok := strings.CutSuffix(stem, e); ok {
			stem = s
			break
		}
	}
	return addressKey(stem)
}

// addresses are pages by their pageKey.
type addresses map[string][]string

func (l Languages) addressesOf(pages []string) addresses {
	out := addresses{}
	for _, p := range pages {
		if strings.HasSuffix(p, ".md") {
			k := l.pageKey(p)
			out[k] = append(out[k], p)
		}
	}
	for _, p := range pages {
		// A deck of slides comes after the markdown page of the same address.
		if k := l.pageKey(p); wikitree.IsDeck(p) && !slices.ContainsFunc(out[k], func(o string) bool { return !wikitree.IsDeck(o) }) {
			out[k] = append(out[k], p)
		}
	}
	return out
}

func unescaped(s string) string {
	if d, err := url.PathUnescape(s); err == nil {
		return d
	}
	return s
}
