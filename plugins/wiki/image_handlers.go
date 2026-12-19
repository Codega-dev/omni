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
