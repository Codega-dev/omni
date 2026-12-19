package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"example.com/omni/plugin"
)

// fileMeta is the slice of a Files row the image handler needs: the group
// that owns the upload, its declared size and whether its bytes landed.
type fileMeta struct {
	groupID   string
	size      int64
	confirmed bool
}

// fileStore reads Files uploads on the wiki plugin's behalf. The production
// implementation goes through the plugin's own GraphQL client (so the
// plugin's grants and identity apply); tests substitute a fake.
type fileStore interface {
	// meta looks a Files row up and reports its group, size and whether
	// the upload is confirmed.
	meta(ctx context.Context, id string) (fileMeta, error)
	// fetch downloads id's bytes through a presigned GET, requiring
	// exactly size of them.
	fetch(ctx context.Context, id string, size int64) ([]byte, error)
}

// pluginFileStore is the production fileStore: it talks to the Files table
// through the plugin's own GraphQL client, so every read carries the
// plugin's grants and identity.
type pluginFileStore struct {
	p *plugin.Plugin
}

func (f pluginFileStore) meta(ctx context.Context, id string) (fileMeta, error) {
	var res struct {
		FilesByID *struct {
			GroupID     string  `json:"groupId"`
			SizeBytes   int64   `json:"sizeBytes"`
			ConfirmedAt *string `json:"confirmedAt"`
		} `json:"filesByID"`
	}
	if err := f.p.Query(ctx,
		`query($id: ID!) { filesByID(id: $id) { groupId sizeBytes confirmedAt } }`,
		map[string]any{"id": id}, &res); err != nil {
		return fileMeta{}, fmt.Errorf("wiki: file %s: %w", id, err)
	}
	if res.FilesByID == nil {
		return fileMeta{}, fmt.Errorf("wiki: no file %s", id)
	}
	return fileMeta{
		groupID:   res.FilesByID.GroupID,
		size:      res.FilesByID.SizeBytes,
		confirmed: res.FilesByID.ConfirmedAt != nil,
	}, nil
}

func (f pluginFileStore) fetch(ctx context.Context, id string, size int64) ([]byte, error) {
	var res struct {
		FilesDownloadURL string `json:"filesDownloadURL"`
	}
	if err := f.p.Query(ctx,
		`query($id: ID!) { filesDownloadURL(id: $id) }`,
		map[string]any{"id": id}, &res); err != nil {
		return nil, fmt.Errorf("wiki: download url for %s: %w", id, err)
	}
	if res.FilesDownloadURL == "" {
		return nil, fmt.Errorf("wiki: no download url for %s", id)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, res.FilesDownloadURL, nil)
	if err != nil {
		return nil, fmt.Errorf("wiki: fetch %s: %w", id, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("wiki: fetch %s: %w", id, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil, fmt.Errorf("wiki: fetch %s: HTTP %d", id, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, size+1))
	if err != nil {
		return nil, fmt.Errorf("wiki: fetch %s: %w", id, err)
	}
	if int64(len(data)) != size {
		return nil, fmt.Errorf("wiki: fetch %s: got %d bytes, want %d", id, len(data), size)
	}
	return data, nil
}
