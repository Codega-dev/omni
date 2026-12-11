package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"example.com/omni/plugin"
)

// imageSource reads one Files row's bytes for a turn.
type imageSource interface {
	Fetch(ctx context.Context, userID, fileID string) ([]byte, error)
}

// maxImageBytes caps one downloaded image; imageCacheBytes caps the
// per-process cache of fetched images.
const (
	maxImageBytes   = 8 << 20
	imageCacheBytes = 64 << 20
)

// omniImages downloads a Files row's bytes the way every other omni client
// does: ask the server for a presigned URL with the caller's token, then
// GET the blob store directly.
type omniImages struct {
	client *plugin.Client
	http   *http.Client

	mu     sync.Mutex
	cache  map[string][]byte
	cached int
}

func newOmniImages(client *plugin.Client) *omniImages {
	return &omniImages{
		client: client,
		http:   &http.Client{Timeout: 5 * time.Minute},
		cache:  map[string][]byte{},
	}
}

// Fetch downloads the file with the given id as userID.
func (o *omniImages) Fetch(ctx context.Context, userID, fileID string) ([]byte, error) {
	key := userID + "/" + fileID
	o.mu.Lock()
	if data, ok := o.cache[key]; ok {
		o.mu.Unlock()
		return data, nil
	}
	o.mu.Unlock()

	raw, err := o.client.Execute(ctx, `query($id: ID!) { filesDownloadURL(id: $id) }`, map[string]any{"id": fileID})
	if err != nil {
		return nil, err
	}
	var resp struct {
		URL string `json:"filesDownloadURL"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode filesDownloadURL: %w", err)
	}
	if resp.URL == "" {
		return nil, fmt.Errorf("no file %s, or this plugin may not read it", fileID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resp.URL, nil)
	if err != nil {
		return nil, err
	}
	httpResp, err := o.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("blob store returned HTTP %d", httpResp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(httpResp.Body, maxImageBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxImageBytes {
		return nil, fmt.Errorf("image exceeds the %d-byte limit", maxImageBytes)
	}

	o.mu.Lock()
	defer o.mu.Unlock()
	if o.cached+len(data) > imageCacheBytes {
		o.cache = map[string][]byte{}
		o.cached = 0
	}
	o.cache[key] = data
	o.cached += len(data)
	return data, nil
}
