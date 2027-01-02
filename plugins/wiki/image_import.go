package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"example.com/omni-plugin-wiki/internal/images"
	"example.com/omni/plugin"
)

// imageImport is wiki.image.import: it gets a picture of another site and commits it
// into a draft. A page that is pasted from elsewhere brings its pictures as addresses
// there, which may ask for a sign-in, change or go away, and a browser may not read
// them for the person.
//
// Request: { slug, ref, url, draft? }, as for wiki.image.save, but ref has no
// extension: images/<name> gets the one of what is found. Answer: that of
// wiki.image.save.
//
// The picture is fetched as anybody would see it, see images.Fetcher for what is
// refused. It becomes an upload of the caller's and is saved as one, so the checks
// and the names are the same.
//
// **On a picture that cannot be had, or is none:** NOT_ALLOWED with the reason, and
// nothing is made.
func (s *server) imageImport(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Slug  string `json:"slug"`
		Ref   string `json:"ref"`
		URL   string `json:"url"`
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if _, err := s.blobs(); err != nil {
		return nil, err
	}
	if s.files == nil {
		return nil, errors.New("wiki: images require file storage")
	}
	id, _ := plugin.IdentityFromContext(ctx)
	if id.UserID == "" {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: only somebody with an account can add an image")
	}
	if _, err := images.ResolveUploadRef("page.md", req.Ref+".png"); err != nil {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: image %q: %v", req.Ref, err)
	}
	group, err := callerReadGroup(ctx)
	if err != nil {
		return nil, err
	}
	data, ext, err := s.fetcher.Fetch(ctx, req.URL)
	if err != nil {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: %v", err)
	}
	_, mediaType := images.KindOf(data)
	asked := time.Now()
	up, err := s.files.stage(ctx, group, "upload"+ext, mediaType, int64(len(data)), imageLinkTTL)
	if err != nil {
		return nil, err
	}
	if err := putStaged(ctx, up, mediaType, data); err != nil {
		log.Printf("wiki: storing a fetched picture as %s: %v", up.ID, err)
		return nil, errors.New("wiki: the picture could not be stored")
	}
	save, err := json.Marshal(map[string]string{"slug": req.Slug, "ref": req.Ref + ext, "draft": req.Draft,
		"upload": s.uploads.seal(uploadTicket{File: up.ID, User: id.UserID, Expires: asked.Add(uploadTicketTTL).Unix()})})
	if err != nil {
		return nil, err
	}
	return s.imageSave(ctx, save)
}

// putStaged sends the bytes of a staged upload. Its errors do not hold the link.
func putStaged(ctx context.Context, up stagedUpload, mediaType string, data []byte) error {
	req, err := http.NewRequestWithContext(ctx, up.Method, up.URL, bytes.NewReader(data))
	if err != nil {
		return withoutURL(err)
	}
	req.Header.Set("Content-Type", mediaType)
	for _, h := range up.Headers {
		req.Header.Set(h.Name, h.Value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return withoutURL(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}
