package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/validate"
)

// problems is wiki.problems: what is wrong in the whole wiki now, for whoever
// looks after it. wiki.validate answers for a change instead, and leaves out what
// was wrong before it.
//
// Request: { draft?, severity? }. draft "" is the published pages. severity "error"
// leaves out the warnings.
//
// Answer: { head, files: [{path, findings}], counts: {errors, warnings,
// new_errors} }: the pages that have findings, by path, each finding as
// wiki.validate has it, with new always false. counts has the warnings too, also
// when the files leave them out.
//
// With rows true it answers for the page problems.glimmer.go instead: see problemRows.
//
// **Requires:** a store with commits.
// **Ensures:** nothing is written. A commit is checked once, however often it is
// asked about.
func (s *server) problems(ctx context.Context, body []byte) ([]byte, error) {
	if s.val == nil {
		return nil, errNeeds(backend.CapVersions)
	}
	var req struct {
		Draft    string `json:"draft"`
		Severity string `json:"severity"`
		Rows     bool   `json:"rows"`
		problemWindow
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.Severity != "" && req.Severity != validate.SeverityError {
		return nil, fmt.Errorf("wiki: unknown severity %q (error, or none for all)", req.Severity)
	}
	snap, err := s.val.Snapshot(ctx, strings.TrimSpace(req.Draft))
	if err != nil {
		return nil, fmt.Errorf("wiki: problems: %w", err)
	}
	res := snap.Everything()
	if req.Rows {
		return json.Marshal(s.problemRows(ctx, snap, res, strings.TrimSpace(req.Draft) != "", req.problemWindow))
	}
	if req.Severity != "" {
		res.Files = onlyErrors(res.Files)
	}
	return json.Marshal(struct {
		Head string `json:"head"`
		validate.Result
	}{snap.Head, res})
}

// onlyErrors is files without their warnings, and without a file that had nothing
// else. files itself stays as it is.
func onlyErrors(files []validate.FileResult) []validate.FileResult {
	out := []validate.FileResult{}
	for _, f := range files {
		var errs []validate.Finding
		for _, fd := range f.Findings {
			if fd.Severity == validate.SeverityError {
				errs = append(errs, fd)
			}
		}
		if len(errs) > 0 {
			out = append(out, validate.FileResult{Path: f.Path, Findings: errs})
		}
	}
	return out
}
