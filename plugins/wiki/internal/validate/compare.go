package validate

import (
	"slices"
	"sort"
)

// Validate answers the findings of the pages a change touches, marking the
// errors the change causes.
//
// before is the state without the change, after the state with it. seeds are
// the paths the change adds, edits or removes. The pages checked are:
//   - each seed that is a page of after;
//   - every page of after with a link into a seed, as resolved in before or
//     in after (so a deleted page's inbound links, which are broken only in
//     after, are included, and so is a page whose link a new file now
//     satisfies);
//   - every file of a FileKind that the change gives a new error, and those
//     among the seeds.
//
// A finding is New when its (path, code, key, target) occurs more often in
// after than in before: the highest occurrences are the new ones. Warnings are
// never New. Findings that vanish are not reported. An inline_image is reported
// only where the change brings it.
//
// **Ensures:** Files is sorted by path and holds every checked page, with an
// empty Findings when it is clean; Counts totals the whole Result.
func Validate(before, after *View, seeds []string) Result {
	paths := map[string]bool{}
	for _, s := range seeds {
		if after.page(s) != nil {
			paths[s] = true
		}
		for _, v := range []*View{before, after} {
			for _, r := range v.InboundAll(s) {
				if after.page(r.From) != nil {
					paths[r.From] = true
				}
			}
		}
	}
	for p := range after.otherFindings() {
		fs := after.Findings(p)
		if markNew(p, fs, before.Findings(p)); slices.ContainsFunc(fs, func(f Finding) bool { return f.New }) {
			paths[p] = true
		}
	}
	for _, p := range seeds {
		if _, ok := kindOf(after.snap.kinds, p); ok && after.has(p) {
			paths[p] = true
		}
	}
	sorted := make([]string, 0, len(paths))
	for p := range paths {
		sorted = append(sorted, p)
	}
	sort.Strings(sorted)

	res := Result{Files: []FileResult{}}
	for _, p := range sorted {
		fs := after.Findings(p)
		markNew(p, fs, before.Findings(p))
		fs = append(fs, inlineImages(before, after, p)...)
		if fs == nil {
			fs = []Finding{}
		}
		for _, f := range fs {
			res.Counts.add(f)
		}
		res.Files = append(res.Files, FileResult{Path: p, Findings: fs})
	}
	return res
}

// markNew sets New on the errors of after that exceed before's count of the
// same fingerprint, taking the latest occurrences.
func markNew(path string, after, before []Finding) {
	was := map[fingerprint]int{}
	for _, f := range before {
		if f.Severity == SeverityError {
			was[f.fingerprint(path)]++
		}
	}
	byFP := map[fingerprint][]int{}
	for i, f := range after {
		if f.Severity == SeverityError {
			fp := f.fingerprint(path)
			byFP[fp] = append(byFP[fp], i)
		}
	}
	for fp, idx := range byFP {
		n := len(idx) - was[fp]
		for k := 0; k < n; k++ {
			after[idx[len(idx)-1-k]].New = true
		}
	}
}

// InboundLink is one link into a page.
type InboundLink struct {
	From       string `json:"from"`
	To         string `json:"to"`
	Target     string `json:"target"`
	Occurrence int    `json:"occurrence"`
	Line       int    `json:"line"`
	Text       string `json:"text"`
}

// InboundTo lists the links of the view into each of paths, leaving out links
// that come from one of paths themselves (a page deleted with its links).
//
// **Ensures:** sorted by From, then document order, per path in the order
// given.
func InboundTo(v *View, paths []string) []InboundLink {
	skip := map[string]bool{}
	for _, p := range paths {
		skip[p] = true
	}
	out := []InboundLink{}
	for _, p := range paths {
		for _, r := range v.Inbound(p) {
			if skip[r.From] {
				continue
			}
			lk := v.Link(r)
			out = append(out, InboundLink{From: r.From, To: p, Target: lk.Target, Occurrence: lk.Occurrence, Line: lk.Line, Text: lk.Text})
		}
	}
	return out
}
