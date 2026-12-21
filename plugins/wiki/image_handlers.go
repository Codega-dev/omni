package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"

	"example.com/omni-plugin-wiki/internal/images"
	"example.com/omni/plugin"
)

// maxImageNameTries caps the numbered-name search: a name already holding the
// same bytes is reused, one holding other bytes moves on to _1, _2, ...
const maxImageNameTries = 100

// imageSave commits an uploaded image into a draft. The upload's bytes stay in
// Files storage: the git plugin pulls them itself by file_id, so no image byte
// crosses the plugin channel.
//
// The request names the page (slug), the markdown reference the page will use
// (ref, images/<name> or /images/<name>) and the Files upload (file_id),
// optionally riding a draft. The answer is the draft the image landed in, the
// content-source path it took, the ref the page should use and whether a write
// happened (a name already holding the same bytes is reused, not written).
//
// **Requires:** slug names a loaded page; the upload is confirmed, belongs to
// one of the caller's groups and is within images.MaxBytes; ref resolves under
// an images/ folder or static/images/.
func (s *server) imageSave(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Slug   string `json:"slug"`
		Ref    string `json:"ref"`
		FileID string `json:"file_id"`
		Draft  string `json:"draft"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Slug) == "" {
		return nil, fmt.Errorf("wiki: slug is required")
	}
	s.mu.RLock()
	p := s.pages[req.Slug]
	s.mu.RUnlock()
	if p == nil {
		return nil, fmt.Errorf("wiki: page not found: %s", req.Slug)
	}
	if s.imgGit == nil {
		return nil, errors.New("wiki: images require the git backend")
	}
	if s.files == nil {
		return nil, errors.New("wiki: images require file storage")
	}
	repoPath, err := images.ResolveUploadRef(p.Path, req.Ref)
	if err != nil {
		return nil, fmt.Errorf("wiki: image %s: %w", req.Ref, err)
	}

	meta, err := s.files.meta(ctx, req.FileID)
	if err != nil {
		return nil, fmt.Errorf("wiki: image %s: %w", req.Ref, err)
	}
	if !meta.confirmed {
		return nil, fmt.Errorf("wiki: image %s: upload is not confirmed", req.Ref)
	}
	if !callerOwnsGroup(ctx, meta.groupID) {
		return nil, fmt.Errorf("wiki: image %s: that upload is not yours to use", req.Ref)
	}
	if meta.size > images.MaxBytes {
		return nil, fmt.Errorf("wiki: image %s: %w", req.Ref, images.ErrTooLarge)
	}
	data, err := s.files.fetch(ctx, req.FileID, meta.size)
	if err != nil {
		return nil, fmt.Errorf("wiki: image %s: %w", req.Ref, err)
	}
	if err := images.Check(path.Base(repoPath), data); err != nil {
		return nil, fmt.Errorf("wiki: image %s: %w", req.Ref, err)
	}
	sum := sha256.Sum256(data)
	want := hex.EncodeToString(sum[:])

	draft := strings.TrimSpace(req.Draft)
	dir := path.Dir(repoPath)
	base := path.Base(repoPath)
	prefix := "images/"
	if strings.HasPrefix(req.Ref, "/") {
		prefix = "/images/"
	}
	for n := 0; n < maxImageNameTries; n++ {
		candidate := path.Join(dir, images.NumberedName(base, n))
		exists, at, err := s.imgGit.Stat(ctx, draft, candidate)
		if err != nil {
			return nil, fmt.Errorf("wiki: image %s: %w", req.Ref, err)
		}
		if !exists {
			landed, err := s.imgGit.WriteFile(ctx, draft, candidate, req.FileID, "Add image "+candidate)
			if err != nil {
				return nil, fmt.Errorf("wiki: image %s: %w", req.Ref, err)
			}
			return imageAnswer(landed, candidate, prefix+path.Base(candidate), true)
		}
		if at == want {
			// Same bytes at this name: reuse it instead of writing a copy.
			return imageAnswer(draft, candidate, prefix+path.Base(candidate), false)
		}
	}
	return nil, fmt.Errorf("wiki: image %s: no free name", req.Ref)
}

// imageReadGit is the slice of the git backend an image read needs beyond
// imageSave's: Export turns a repository file into a Files row id without
// sending any byte over the plugin channel.
type imageReadGit interface {
	imageGit
	Export(ctx context.Context, worktree, path, groupID string) (fileID string, missing bool, err error)
}

// imageRead answers a Files id for a page image, from the default branch or
// a draft. The page's file path is its slug plus ".md", so no page lookup is
// needed and a page that exists only in a draft can still resolve its images.
//
// The request names the page (slug), the markdown reference the page uses
// (ref, images/<name> or /images/<name>) and, optionally, a draft worktree.
// Only references images.ResolveRef accepts are exported. The export lands in
// the caller's billing group when it has one, else the first of its groups in
// sorted order, so the caller can download it and repeated reads hit the same
// export. The answer is the resolved path and file_id, or { path, missing:
// true } when the image is absent. The caller then reads it through Files
// (filesDownloadURL) as the user.
//
// **Requires:** the git backend; an identity naming at least one group.
func (s *server) imageRead(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Slug  string `json:"slug"`
		Ref   string `json:"ref"`
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Slug) == "" {
		return nil, fmt.Errorf("wiki: slug is required")
	}
	if s.imgGit == nil {
		return nil, errors.New("wiki: images require the git backend")
	}
	git, ok := s.imgGit.(imageReadGit)
	if !ok {
		return nil, errors.New("wiki: images require the git backend")
	}
	repoPath, err := images.ResolveRef(req.Slug+".md", req.Ref)
	if err != nil {
		return nil, fmt.Errorf("wiki: image %s: %w", req.Ref, err)
	}
	group, err := callerReadGroup(ctx)
	if err != nil {
		return nil, err
	}
	fileID, missing, err := git.Export(ctx, strings.TrimSpace(req.Draft), repoPath, group)
	if err != nil {
		return nil, err
	}
	if missing {
		return json.Marshal(struct {
			Path    string `json:"path"`
			Missing bool   `json:"missing"`
		}{repoPath, true})
	}
	return json.Marshal(struct {
		Path   string `json:"path"`
		FileID string `json:"file_id"`
	}{repoPath, fileID})
}

// callerReadGroup chooses the group an image export lands in: the caller's
// billing group when it has one, else the smallest of its groups, so the
// caller can download the export and repeated reads reuse the same row. The
// server's group resolver hands a plugin caller every group, so the handler
// derives the group from the user's identity itself.
func callerReadGroup(ctx context.Context) (string, error) {
	id, _ := plugin.IdentityFromContext(ctx)
	if g := strings.TrimSpace(id.BillingGroupID); g != "" {
		return g, nil
	}
	best := ""
	for _, g := range id.GroupIDs {
		if g == "" {
			continue
		}
		if best == "" || g < best {
			best = g
		}
	}
	if best == "" {
		return "", errors.New("wiki: no group to read the image into")
	}
	return best, nil
}

// imageAnswer marshals imageSave's reply. ref is the request's prefix plus the
// saved name, so the page links to the file that actually landed.
func imageAnswer(draft, path, ref string, written bool) ([]byte, error) {
	return json.Marshal(struct {
		Draft   string `json:"draft"`
		Path    string `json:"path"`
		Ref     string `json:"ref"`
		Written bool   `json:"written"`
	}{draft, path, ref, written})
}

// callerOwnsGroup reports whether the caller's identity reaches groupID. The
// server's group resolver gives a plugin caller every group, so the handler
// checks the user's memberships itself rather than trusting the query scope.
func callerOwnsGroup(ctx context.Context, groupID string) bool {
	id, ok := plugin.IdentityFromContext(ctx)
	if !ok {
		return false
	}
	for _, g := range id.GroupIDs {
		if g == groupID {
			return true
		}
	}
	return false
}
