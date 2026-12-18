package main

import (
	"fmt"
	"sort"
	"strings"

	"example.com/omni-plugin-wiki/internal/validate"
)

// Enforcement (decision 4): every save and every publish is validated, and
// one that causes a new error anywhere is refused. Errors already present are
// reported but never block; the responsibility follows the change.

// pathFinding is a finding with the path of the page that holds it: the
// shape of a refusal's new_errors list.
type pathFinding struct {
	Path string `json:"path"`
	validate.Finding
}

// checkChange validates a change laid over snap: overlay (path to the whole
// new file) and removed. It is wiki.validate's scope "change".
//
// **Ensures:** the pages checked are the changed pages and every page with a
// link or image into a changed path, so the inbound links a delete breaks are
// new errors in the pages that hold them (decision 5); nothing is read.
func checkChange(snap *validate.Snapshot, overlay map[string]string, removed []string) validate.Result {
	seeds := make([]string, 0, len(overlay)+len(removed))
	for p := range overlay {
		seeds = append(seeds, p)
	}
	seeds = append(seeds, removed...)
	sort.Strings(seeds)
	return validate.Validate(validate.NewView(snap, nil, nil), validate.NewView(snap, overlay, removed), seeds)
}

// newErrors lists the errors a result marks new, in path order.
func newErrors(res validate.Result) []pathFinding {
	var out []pathFinding
	for _, f := range res.Files {
		for _, fd := range f.Findings {
			if fd.New {
				out = append(out, pathFinding{Path: f.Path, Finding: fd})
			}
		}
	}
	return out
}

// maxNamedErrors is how many new errors a refusal message names.
const maxNamedErrors = 3

// describeNewErrors is the text of a refusal for clients that read errors,
// not statuses: the count and the first few errors, each with its page.
func describeNewErrors(errs []pathFinding) string {
	noun := "errors"
	if len(errs) == 1 {
		noun = "error"
	}
	parts := make([]string, 0, maxNamedErrors)
	for i, e := range errs {
		if i == maxNamedErrors {
			parts = append(parts, fmt.Sprintf("and %d more", len(errs)-maxNamedErrors))
			break
		}
		parts = append(parts, e.Path+": "+e.Message)
	}
	return fmt.Sprintf("it would add %d new %s (%s)", len(errs), noun, strings.Join(parts, "; "))
}
