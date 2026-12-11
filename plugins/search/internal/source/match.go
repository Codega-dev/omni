package source

import (
	"path"
	"strings"
)

// matchPath reports whether a slash-separated relative path matches a glob
// pattern.
//
// A pattern with no slash matches ANY SINGLE SEGMENT of the path, so "vendor"
// excludes a vendor directory wherever it sits. A pattern with a slash is
// matched against the whole path, where "**" spans any number of segments and
// every other segment follows path.Match rules.
func matchPath(pattern, p string) bool {
	pattern = strings.Trim(pattern, "/")
	p = strings.Trim(p, "/")
	if pattern == "" {
		return false
	}
	if !strings.Contains(pattern, "/") {
		for _, seg := range strings.Split(p, "/") {
			if ok, _ := path.Match(pattern, seg); ok {
				return true
			}
		}
		return false
	}
	return matchSegments(strings.Split(pattern, "/"), strings.Split(p, "/"))
}

// matchSegments matches a split pattern against a split path, treating "**" as
// "any number of segments, including none".
func matchSegments(pattern, segs []string) bool {
	for len(pattern) > 0 {
		if pattern[0] == "**" {
			// Trailing "**" swallows whatever is left, including nothing.
			if len(pattern) == 1 {
				return true
			}
			for i := 0; i <= len(segs); i++ {
				if matchSegments(pattern[1:], segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		if ok, _ := path.Match(pattern[0], segs[0]); !ok {
			return false
		}
		pattern, segs = pattern[1:], segs[1:]
	}
	return len(segs) == 0
}
