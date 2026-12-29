package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/validate"
)

// gitValidateSource feeds the validation engine from a store with commits, the
// git plugin's: a worktree's head costs one cheap call, its listing one git.ls,
// and a blob is read by id.
type gitValidateSource struct {
	// at opens the store bound to a worktree ("" = trunk).
	at func(worktree string) (backend.Store, error)
}

func (g gitValidateSource) versions(worktree string) (backend.Versions, error) {
	s, err := g.at(worktree)
	if err != nil {
		return nil, err
	}
	return capable[backend.Versions](s, backend.CapVersions)
}

func (g gitValidateSource) Head(ctx context.Context, worktree string) (string, error) {
	s, err := g.versions(worktree)
	if err != nil {
		return "", err
	}
	return s.Head(ctx)
}

func (g gitValidateSource) Listing(ctx context.Context, worktree string) (validate.Listing, error) {
	s, err := g.at(worktree)
	if err != nil {
		return validate.Listing{}, err
	}
	blobs, err := capable[backend.Blobs](s, backend.CapBlobs)
	if err != nil {
		return validate.Listing{}, err
	}
	l, err := blobs.Listing(ctx)
	if err != nil {
		return validate.Listing{}, err
	}
	out := validate.Listing{Head: l.Head}
	for _, f := range l.Pages {
		out.Files = append(out.Files, validate.File{Path: f.Path, Version: f.Version})
	}
	for _, f := range l.Assets {
		out.Files = append(out.Files, validate.File{Path: f.Path, Version: f.Version})
	}
	return out, nil
}

func (g gitValidateSource) Blob(ctx context.Context, version string) ([]byte, error) {
	s, err := g.versions("")
	if err != nil {
		return nil, err
	}
	return s.ReadVersion(ctx, version)
}

// validate is wiki.validate: the findings of the pages a change touches: links,
// anchors, images and, from the engine's schema, front matter.
//
// Request: { draft?, files?: [{path, source}], removed?: [path],
// scope?: "change" | "draft" }. draft "" is trunk. files overlay unsaved page
// texts (path to full source, front matter included) on the draft's tree;
// removed lists pending deletes.
//
// Answer: { head, trunk, files: [{path, findings: [...]}], counts:
// {errors, warnings, new_errors} }. A finding is the editor host validator's
// shape, {severity, message, anchor:{kind, key, target, occurrence},
// fixes:[{label, replace}]}, plus code, line, column and new.
//
// Scope "change" (the default) reports the overlay files, the pages with a
// link into a changed path, and marks as new what the overlay and removals
// cause against the draft's head: exactly the check a save runs. Scope
// "draft" reports what publishing would produce, exactly the check the
// publish gate runs: trunk with the draft's own changes (git.changes) and
// then the overlay, against trunk, over the paths the draft and the overlay
// change. Errors already present are findings with new
// false.
//
// **Requires:** the git backend; every path a clean repo-relative one.
// **Ensures:** nothing is written; the cost is one head call per tree plus a
// read of each page blob not seen before.
func (s *server) validate(ctx context.Context, body []byte) ([]byte, error) {
	if s.val == nil {
		return nil, errNeeds(backend.CapVersions)
	}
	var req struct {
		Draft string `json:"draft"`
		Files []struct {
			Path   string `json:"path"`
			Source string `json:"source"`
		} `json:"files"`
		Removed []string `json:"removed"`
		Scope   string   `json:"scope"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	overlay := map[string]string{}
	for _, f := range req.Files {
		if err := checkRelPath(f.Path); err != nil {
			return nil, err
		}
		if _, dup := overlay[f.Path]; dup {
			return nil, fmt.Errorf("wiki: %s is listed twice", f.Path)
		}
		overlay[f.Path] = f.Source
	}
	for _, p := range req.Removed {
		if err := checkRelPath(p); err != nil {
			return nil, err
		}
		if _, clash := overlay[p]; clash {
			return nil, fmt.Errorf("wiki: %s is both saved and removed", p)
		}
	}
	scope := req.Scope
	switch scope {
	case "", "change", "draft":
	default:
		return nil, fmt.Errorf("wiki: unknown scope %q (change or draft)", scope)
	}
	draft := strings.TrimSpace(req.Draft)

	// Trunk has no changes of its own, so scope draft on trunk is scope
	// change on trunk.
	if scope == "draft" && draft != "" {
		if err := s.needDrafts(); err != nil {
			return nil, err
		}
		chk, err := s.checkDraft(ctx, draft, overlay, req.Removed)
		if err != nil {
			return nil, err
		}
		return json.Marshal(struct {
			Head  string `json:"head"`
			Trunk string `json:"trunk"`
			validate.Result
		}{chk.head, chk.trunk, chk.result})
	}
	trunk, err := s.val.Snapshot(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("wiki: validate: %w", err)
	}
	tree := trunk
	if draft != "" {
		if tree, err = s.val.Snapshot(ctx, draft); err != nil {
			return nil, fmt.Errorf("wiki: validate draft %s: %w", draft, err)
		}
	}
	res := checkChange(tree, overlay, req.Removed)
	if err := s.checkSigned(ctx, &res, tree, overlay); err != nil {
		return nil, err
	}
	if err := s.checkData(ctx, &res, tree, tree, nil, overlay, req.Removed); err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Head  string `json:"head"`
		Trunk string `json:"trunk"`
		validate.Result
	}{tree.Head, trunk.Head, res})
}

// inbound is wiki.inbound: the pages that link to a page, for the delete
// dialog.
//
// Request: { draft?, paths: [path] }. Answer: { links: [{from, to, target,
// occurrence, line, text}] }, one per link into any of paths, in the draft's
// tree (trunk when draft is ""). target is the link's destination exactly as
// written, so an editor can remove it; occurrence counts among links of that
// page with the same target. Links from pages that are themselves in paths
// are left out.
//
// **Requires:** the git backend; paths non-empty.
func (s *server) inbound(ctx context.Context, body []byte) ([]byte, error) {
	if s.val == nil {
		return nil, errNeeds(backend.CapVersions)
	}
	var req struct {
		Draft string   `json:"draft"`
		Paths []string `json:"paths"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if len(req.Paths) == 0 {
		return nil, errors.New("wiki: paths is required")
	}
	for _, p := range req.Paths {
		if err := checkRelPath(p); err != nil {
			return nil, err
		}
	}
	snap, err := s.val.Snapshot(ctx, strings.TrimSpace(req.Draft))
	if err != nil {
		return nil, fmt.Errorf("wiki: inbound: %w", err)
	}
	links := validate.InboundTo(validate.NewView(snap, nil, nil), req.Paths)
	return json.Marshal(struct {
		Links []validate.InboundLink `json:"links"`
	}{links})
}
