package main

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"example.com/omni-plugin-wiki/internal/sign"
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
// new errors in the pages that hold them (decision 5); nothing is read. The
// rule of checkSigned is not among them.
func checkChange(snap *validate.Snapshot, overlay map[string]string, removed []string) validate.Result {
	seeds := make([]string, 0, len(overlay)+len(removed))
	for p := range overlay {
		seeds = append(seeds, p)
	}
	seeds = append(seeds, removed...)
	sort.Strings(seeds)
	return validate.Validate(validate.NewView(snap, nil, nil), validate.NewView(snap, overlay, removed), seeds)
}

// codeSignedChanged is the finding for a save that touches a page's `signed:`
// key.
const codeSignedChanged = "signed_changed"

// checkSigned adds a new error to res for every page of overlay whose
// `signed:` key is not the one the page has: changed, reformatted, removed, or
// brought by a new page. Only the publish gate writes the key.
//
// A page copied or renamed is a new page here, and is refused if it brings its
// `signed:` key along: the people on it approved that page where it was, not
// this one, and a copy is the easiest way to pass off other text as approved.
// The client takes the key out, and the new page is signed on its own account.
// The old approval stays in the records and the history of the old path.
//
// The key the published page has is always accepted, so a page can be put back
// to what is published, or a deleted one restored, even after a publish that
// did not finish wrote another key to the draft.
//
// **Requires:** res is the result of checking overlay on snap.
// **On error:** a page that cannot be read.
func (s *server) checkSigned(ctx context.Context, res *validate.Result, snap *validate.Snapshot, overlay map[string]string) error {
	for i := range res.Files {
		path := res.Files[i].Path
		saved, ok := overlay[path]
		if !ok {
			continue
		}
		now, err := s.pageCopy(ctx, snap.Files()[path])
		if err != nil {
			return fmt.Errorf("wiki: read %s: %w", path, err)
		}
		change := sign.DiffSigned(now.Bytes, []byte(saved))
		if !change.Tampered() {
			continue
		}
		if snap.Worktree != "" {
			trunk, err := s.val.Snapshot(ctx, "")
			if err != nil {
				return fmt.Errorf("wiki: read the published pages: %w", err)
			}
			published, err := s.pageCopy(ctx, trunk.Files()[path])
			if err != nil {
				return fmt.Errorf("wiki: read the published %s: %w", path, err)
			}
			if published.Exists && !sign.DiffSigned(published.Bytes, []byte(saved)).Tampered() {
				continue
			}
		}
		msg := "The signatures in signed: are written when the page is published, and can't be edited. Put signed: back as it was."
		if change == sign.SignedAdded {
			msg = "The signatures in signed: are written when the page is published. Take signed: out: a new, copied or renamed page needs signatures of its own."
		}
		res.Files[i].Findings = append(res.Files[i].Findings, validate.Finding{
			Severity: validate.SeverityError, Message: msg, Code: codeSignedChanged, New: true,
			Anchor: validate.Anchor{Kind: validate.AnchorKey, Key: "signed"},
		})
		res.Counts.Errors++
		res.Counts.NewErrors++
	}
	return nil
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
