package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"example.com/omni/plugin"
)

// fileFetcher downloads a Files row's bytes the way every other omni client
// does: ask the server for a presigned URL, then GET the blob store directly.
//
// The split is the point. Audio is the one payload in this plugin's traffic
// that is measured in megabytes, and routing it through the reverse-RPC
// websocket would push every byte through the server twice — once from the
// caller, once back out to here — to move data neither of them needs to look
// at. The caller sends a file id; the bytes travel store-to-plugin, once.
//
// **invariant:** every attempt mints a FRESH presigned URL, so a retry can
// never replay an expired signature.
type fileFetcher struct {
	client   *plugin.Client
	http     *http.Client
	maxBytes int64
}

func newFileFetcher(client *plugin.Client, maxBytes int64) *fileFetcher {
	return &fileFetcher{
		client:   client,
		http:     &http.Client{Timeout: 5 * time.Minute},
		maxBytes: maxBytes,
	}
}

// fetchAttempts bounds the presign-and-GET retry. A presigned GET can come
// back 403 under a burst simply because the signature raced the store's clock,
// which a fresh signature fixes; anything that survives three tries is a real
// failure worth reporting to the caller.
const fetchAttempts = 3

// Fetch downloads the file with the given id.
func (f *fileFetcher) Fetch(ctx context.Context, id string) ([]byte, error) {
	var lastErr error
	for attempt := 1; attempt <= fetchAttempts; attempt++ {
		url, err := f.presign(ctx, id)
		if err != nil {
			// A failure to presign is an authorisation or existence problem;
			// retrying with the same identity will not change it.
			return nil, err
		}
		data, err := f.get(ctx, url)
		if err == nil {
			return data, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, fmt.Errorf("download file %s: %w", id, lastErr)
}

// presign asks omni for a download URL. The plugin's own identity authorises
// this, so it can only read audio it is permitted to read — the caller's
// identity got it as far as the handler, and this is the second, independent
// check on the bytes themselves.
func (f *fileFetcher) presign(ctx context.Context, id string) (string, error) {
	raw, err := f.client.Execute(ctx, `query($id: ID!) { filesDownloadURL(id: $id) }`, map[string]any{"id": id})
	if err != nil {
		return "", fmt.Errorf("presign file %s: %w", id, err)
	}
	var resp struct {
		URL string `json:"filesDownloadURL"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("decode filesDownloadURL: %w", err)
	}
	if resp.URL == "" {
		return "", fmt.Errorf("no file %s, or this plugin may not read it", id)
	}
	return resp.URL, nil
}

func (f *fileFetcher) get(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := f.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("blob store returned HTTP %d", resp.StatusCode)
	}
	// LimitReader caps what a hostile or corrupt row can make this process
	// allocate; the +1 lets the read distinguish "exactly at the cap" from
	// "over it".
	data, err := io.ReadAll(io.LimitReader(resp.Body, f.maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > f.maxBytes {
		return nil, fmt.Errorf("recording exceeds the %d-byte limit", f.maxBytes)
	}
	return data, nil
}
