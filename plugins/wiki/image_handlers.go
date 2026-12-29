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
	"time"

	"example.com/omni-plugin-wiki/internal/images"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// maxImageNameTries caps the numbered-name search: a name already holding the
// same bytes is reused, one holding other bytes moves on to _1, _2, ...
const maxImageNameTries = 100

// imageSave commits an uploaded image into a draft. The bytes stay in Files
// storage: the git plugin pulls them itself by file_id, so no image byte crosses
// the plugin channel.
//
// The request names the page (slug), the markdown reference the page will use
// (ref, images/<name> or /images/<name>) and the image: either upload, the text
// wiki.image.upload answered this caller, or file_id, a confirmed Files upload
// the caller may read without the wiki. It may ride a draft. The answer is the
// draft the image landed in, the content-source path it took, the ref the page
// should use and whether a write happened (a name already holding the same bytes
// is reused, not written).
//
// The page is looked up where the image is going: in the draft when there is
// one, so a page that exists only there can have images.
//
// **invariant:** what is committed is what was checked. The upload link still
// works while the bytes are looked at, so the git plugin is told their sha256
// and refuses others.
//
// **Requires:** slug names a page of the draft, or of trunk without one; the
// image is within images.MaxBytes and is one images.CheckUploaded (upload) or
// images.Check (file_id) accepts; ref resolves under an images/ folder or
// static/images/.
// **On an upload of somebody else's, or a file the caller cannot read:** refused
// before a byte is read.
func (s *server) imageSave(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Slug   string `json:"slug"`
		Ref    string `json:"ref"`
		Upload string `json:"upload"`
		FileID string `json:"file_id"`
		Draft  string `json:"draft"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	pagePath, err := resolvePagePath(req.Slug, "")
	if err != nil {
		return nil, err
	}
	if (req.Upload == "") == (req.FileID == "") {
		return nil, errors.New("wiki: send exactly one of upload and file_id")
	}
	draft := strings.TrimSpace(req.Draft)
	if draft == "" {
		s.mu.RLock()
		p := s.pages[strings.TrimSuffix(pagePath, ".md")]
		s.mu.RUnlock()
		if p == nil {
			return nil, pageNotFound("wiki: page not found: %s", req.Slug)
		}
	}
	blobs, err := s.blobs()
	if err != nil {
		return nil, err
	}
	if s.files == nil {
		return nil, errors.New("wiki: images require file storage")
	}
	if draft != "" {
		there, _, err := blobs.Stat(ctx, draft, pagePath)
		if err != nil {
			return nil, fmt.Errorf("wiki: draft %s: %w", draft, err)
		}
		if !there {
			return nil, pageNotFound("wiki: page not found in draft %s: %s", draft, req.Slug)
		}
	}
	repoPath, err := images.ResolveUploadRef(pagePath, req.Ref)
	if err != nil {
		return nil, fmt.Errorf("wiki: image %s: %w", req.Ref, err)
	}

	var img uploadedImage
	if req.Upload != "" {
		img, err = s.ticketImage(ctx, req.Upload, path.Base(repoPath))
	} else {
		img, err = s.ownImage(ctx, req.FileID, path.Base(repoPath))
	}
	if err != nil {
		return nil, fmt.Errorf("wiki: image %s: %w", req.Ref, err)
	}
	sum := sha256.Sum256(img.data)
	want := hex.EncodeToString(sum[:])

	dir := path.Dir(repoPath)
	base := path.Base(repoPath)
	prefix := "images/"
	if strings.HasPrefix(req.Ref, "/") {
		prefix = "/images/"
	}
	for n := 0; n < maxImageNameTries; n++ {
		candidate := path.Join(dir, images.NumberedName(base, n))
		exists, at, err := blobs.Stat(ctx, draft, candidate)
		if err != nil {
			return nil, fmt.Errorf("wiki: image %s: %w", req.Ref, err)
		}
		if !exists {
			landed, err := blobs.WriteFile(ctx, draft, candidate, img.fileID, want, "Add image "+candidate)
			if err != nil {
				return nil, fmt.Errorf("wiki: image %s: %w", req.Ref, err)
			}
			s.announce(landed, "", []string{candidate})
			return imageAnswer(landed, candidate, prefix+path.Base(candidate), true)
		}
		if at == want {
			// Same bytes at this name: reuse it instead of writing a copy.
			return imageAnswer(draft, candidate, prefix+path.Base(candidate), false)
		}
	}
	return nil, fmt.Errorf("wiki: image %s: no free name", req.Ref)
}

// imageRead answers a short link to a page image, from the default branch or a
// draft. The page's file path is known from its slug (wikitree.File), so no page lookup is
// needed and a page that exists only in a draft can still resolve its images.
//
// The request names the page (slug), the markdown reference the page uses
// (ref, images/<name> or /images/<name>) and, optionally, a draft worktree.
// Only references images.ResolveRef accepts are exported. The answer is {path,
// file_id, url, expires_at}, or { path, missing: true } when the image is
// absent. A GET of url answers the bytes until expires_at, to whoever sends it
// and with no grant on Files: the plugin asks omni for it with its own key.
//
// file_id is for clients from before url, which read it through Files as the
// user. For them the export lands in the caller's billing group when it has
// one, else the first of its groups in sorted order; repeated reads hit the same
// export.
//
// **invariant:** the link is only ever to the export this call was answered, so
// who may invoke this handler reaches the images references name and nothing
// else of Files.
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
	blobs, err := s.blobs()
	if err != nil {
		return nil, err
	}
	if s.files == nil {
		return nil, errors.New("wiki: images require file storage")
	}
	repoPath, err := images.ResolveRef(wikitree.File(req.Slug), req.Ref)
	if err != nil {
		return nil, fmt.Errorf("wiki: image %s: %w", req.Ref, err)
	}
	group, err := callerReadGroup(ctx)
	if err != nil {
		return nil, err
	}
	fileID, missing, err := blobs.Export(ctx, strings.TrimSpace(req.Draft), repoPath, group)
	if err != nil {
		return nil, err
	}
	if missing {
		return json.Marshal(struct {
			Path    string `json:"path"`
			Missing bool   `json:"missing"`
		}{repoPath, true})
	}
	expires := time.Now().Add(imageLinkTTL)
	link, err := s.files.link(ctx, fileID, imageLinkTTL)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Path      string `json:"path"`
		FileID    string `json:"file_id"`
		URL       string `json:"url"`
		ExpiresAt string `json:"expires_at"`
	}{repoPath, fileID, link, expires.UTC().Format(time.RFC3339)})
}

// callerReadGroup chooses the group an image export or upload lands in: the
// repository's when it has one (repoGroup), else the
// caller's billing group when it has one, else the smallest of its groups, so
// that a group's bytes stay in the group and repeated reads reuse the same row. The
// server's group resolver hands a plugin caller every group, so the handler
// derives the group from the user's identity itself.
func callerReadGroup(ctx context.Context) (string, error) {
	if g := repoGroup(ctx); g != "" {
		return g, nil
	}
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
	if g := repoGroup(ctx); g != "" {
		return g == groupID
	}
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
