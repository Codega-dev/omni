package validate

import (
	"slices"
	"sync"
)

// everything is a snapshot's answer to Everything, worked out once.
type everything struct {
	once   sync.Once
	result Result
}

// Everything answers every finding of the tree, whoever caused it.
//
// **Ensures:** Files has the pages and other checked files with findings only, sorted by path. Nothing is
// New: there is no change to blame. The cost is one run of the rules per snapshot,
// which every later call shares, so the result must not be changed.
func (s *Snapshot) Everything() Result {
	s.all.once.Do(func() {
		v := NewView(s, nil, nil)
		res := Result{Files: []FileResult{}}
		paths := v.Pages()
		for p := range v.otherFindings() { // files that are no pages, such as guides
			if v.page(p) == nil {
				paths = append(paths, p)
			}
		}
		slices.Sort(paths)
		for _, p := range paths {
			fs := v.Findings(p)
			if len(fs) == 0 {
				continue
			}
			for _, f := range fs {
				res.Counts.add(f)
			}
			res.Files = append(res.Files, FileResult{Path: p, Findings: fs})
		}
		s.all.result = res
	})
	return s.all.result
}

// add counts one finding.
func (c *Counts) add(f Finding) {
	switch f.Severity {
	case SeverityError:
		c.Errors++
		if f.New {
			c.NewErrors++
		}
	case SeverityWarning:
		c.Warnings++
	}
}
