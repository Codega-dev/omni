package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"example.com/omni/plugin"
)

// stagingLife is how long an image upload staged by wiki.image.save lives
// before sweepStaging deletes it: the save copies the bytes into git, so a
// staging row older than a day is garbage.
const stagingLife = 24 * time.Hour

// stagingFolderName and uploadsFolderName are the group folder the staging
// upload lands in: a folder named uploads under every root folder named
// .wiki-images.
const (
	stagingFolderName = ".wiki-images"
	uploadsFolderName = "uploads"
	pdfFolderName     = ".wiki-pdf"
)

// stagingRow is one upload waiting in a group's .wiki-images/uploads folder
// as the sweep sees it: the row id and when its bytes were uploaded.
type stagingRow struct {
	ID         string
	UploadedAt time.Time
}

// stagingStore is the Files-storage surface the staging sweep uses: list the
// staged uploads and delete one. It is separate from fileStore, which the
// image handlers use, so a handler fake need not implement the sweep.
type stagingStore interface {
	// listStaging returns every confirmed upload in every group's
	// .wiki-images/uploads folder.
	listStaging(ctx context.Context) ([]stagingRow, error)
	// deleteStaging deletes one staged upload by id.
	deleteStaging(ctx context.Context, id string) error
}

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

// pdfStore is the Files-storage surface the pdf handlers use: find a
// previously stored PDF in a group's folder, and store a freshly drawn one.
// It is separate from fileStore, which the image handlers use.
type pdfStore interface {
	// findPDF returns the id of a confirmed PDF stored under filename in
	// groupID's .wiki-pdf folder.
	findPDF(ctx context.Context, groupID, filename string) (id string, ok bool, err error)
	// storePDF uploads data as filename into groupID's .wiki-pdf folder and
	// returns the new Files row id.
	storePDF(ctx context.Context, groupID, filename string, data []byte) (id string, err error)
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

// sweepStaging deletes every .wiki-images/uploads row older than
// stagingLife before now — the staging uploads wiki.image.save no longer
// needs, its bytes already copied into git — and answers how many it
// deleted. A failed delete is skipped and the sweep goes on with the rest;
// the failures are joined into the returned error, and the count covers
// only successful deletes.
func sweepStaging(ctx context.Context, fs stagingStore, now time.Time) (int, error) {
	rows, err := fs.listStaging(ctx)
	if err != nil {
		return 0, err
	}
	cutoff := now.Add(-stagingLife)
	var errs []error
	deleted := 0
	for _, row := range rows {
		if !row.UploadedAt.Before(cutoff) {
			continue
		}
		if err := fs.deleteStaging(ctx, row.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		deleted++
	}
	return deleted, errors.Join(errs...)
}

// listStaging returns every confirmed upload in every group's
// .wiki-images/uploads folder with its id and upload time.
func (f pluginFileStore) listStaging(ctx context.Context) ([]stagingRow, error) {
	var res struct {
		Folders []struct {
			ID string `json:"id"`
		} `json:"folders"`
	}
	if err := f.p.Query(ctx,
		`query($n: String!) { folders(filter: {name: {_eq: $n}, parentId: {_is_null: true}}) { id } }`,
		map[string]any{"n": stagingFolderName}, &res); err != nil {
		return nil, fmt.Errorf("wiki: list staging roots: %w", err)
	}
	var rows []stagingRow
	for _, root := range res.Folders {
		var up struct {
			Folders []struct {
				ID string `json:"id"`
			} `json:"folders"`
		}
		if err := f.p.Query(ctx,
			`query($p: UUID!, $n: String!) { folders(filter: {parentId: {_eq: $p}, name: {_eq: $n}}) { id } }`,
			map[string]any{"p": root.ID, "n": uploadsFolderName}, &up); err != nil {
			return nil, fmt.Errorf("wiki: list uploads under %s: %w", root.ID, err)
		}
		for _, folder := range up.Folders {
			var ex struct {
				Files []struct {
					ID         string `json:"id"`
					UploadedAt string `json:"uploadedAt"`
				} `json:"files"`
			}
			if err := f.p.Query(ctx,
				`query($f: UUID!) { files(filter: {folderId: {_eq: $f}, confirmedAt: {_is_null: false}}) { id uploadedAt } }`,
				map[string]any{"f": folder.ID}, &ex); err != nil {
				return nil, fmt.Errorf("wiki: list staging rows %s: %w", folder.ID, err)
			}
			for _, file := range ex.Files {
				uploadedAt, err := time.Parse(time.RFC3339, file.UploadedAt)
				if err != nil {
					return nil, fmt.Errorf("wiki: staging row %s uploadedAt %q: %w", file.ID, file.UploadedAt, err)
				}
				rows = append(rows, stagingRow{ID: file.ID, UploadedAt: uploadedAt})
			}
		}
	}
	return rows, nil
}

// deleteStaging deletes one staged upload by id.
func (f pluginFileStore) deleteStaging(ctx context.Context, id string) error {
	var res struct {
		DeleteFiles *bool `json:"deleteFiles"`
	}
	if err := f.p.Mutate(ctx,
		`mutation($id: ID!) { deleteFiles(id: $id) }`,
		map[string]any{"id": id}, &res); err != nil {
		return fmt.Errorf("wiki: delete staging %s: %w", id, err)
	}
	if res.DeleteFiles == nil || !*res.DeleteFiles {
		return fmt.Errorf("wiki: delete staging %s: not deleted", id)
	}
	return nil
}

// pdfFolder finds or creates the group's root .wiki-pdf folder.
func (f pluginFileStore) pdfFolder(ctx context.Context, groupID string) (string, error) {
	var res struct {
		Folders []struct {
			ID string `json:"id"`
		} `json:"folders"`
	}
	if err := f.p.Query(ctx,
		`query($g: UUID!, $n: String!) { folders(filter: {groupId: {_eq: $g}, name: {_eq: $n}, parentId: {_is_null: true}}, limit: 1) { id } }`,
		map[string]any{"g": groupID, "n": pdfFolderName}, &res); err != nil {
		return "", fmt.Errorf("wiki: pdf folder: %w", err)
	}
	if len(res.Folders) > 0 {
		return res.Folders[0].ID, nil
	}
	var created struct {
		CreateFolders struct {
			ID string `json:"id"`
		} `json:"createFolders"`
	}
	if err := f.p.Mutate(ctx,
		`mutation($input: FoldersCreateInput!) { createFolders(input: $input) { id } }`,
		map[string]any{"input": map[string]any{"groupId": groupID, "name": pdfFolderName}}, &created); err != nil {
		return "", fmt.Errorf("wiki: create pdf folder: %w", err)
	}
	return created.CreateFolders.ID, nil
}

// findPDF looks for a confirmed PDF stored under filename in groupID's
// .wiki-pdf folder.
func (f pluginFileStore) findPDF(ctx context.Context, groupID, filename string) (string, bool, error) {
	folderID, err := f.pdfFolder(ctx, groupID)
	if err != nil {
		return "", false, err
	}
	var res struct {
		Files []struct {
			ID string `json:"id"`
		} `json:"files"`
	}
	if err := f.p.Query(ctx,
		`query($g: UUID!, $f: UUID!, $fn: String!) { files(filter: {groupId: {_eq: $g}, folderId: {_eq: $f}, filename: {_eq: $fn}, confirmedAt: {_is_null: false}}, limit: 1) { id } }`,
		map[string]any{"g": groupID, "f": folderID, "fn": filename}, &res); err != nil {
		return "", false, fmt.Errorf("wiki: pdf lookup %s: %w", filename, err)
	}
	if len(res.Files) > 0 {
		return res.Files[0].ID, true, nil
	}
	return "", false, nil
}

// storePDF uploads data as filename into groupID's .wiki-pdf folder.
func (f pluginFileStore) storePDF(ctx context.Context, groupID, filename string, data []byte) (string, error) {
	folderID, err := f.pdfFolder(ctx, groupID)
	if err != nil {
		return "", err
	}
	var up struct {
		RequestUploadFiles struct {
			ID           string `json:"id"`
			PresignedURL string `json:"presignedURL"`
			Method       string `json:"method"`
			Headers      []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"headers"`
		} `json:"requestUploadFiles"`
	}
	if err := f.p.Mutate(ctx,
		`mutation($input: RequestUploadFilesInput!) { requestUploadFiles(input: $input) { id presignedURL method headers { name value } } }`,
		map[string]any{"input": map[string]any{
			"filename": filename, "mimeType": "application/pdf", "sizeBytes": len(data),
			"groupId": groupID, "folderId": folderID,
		}}, &up); err != nil {
		return "", fmt.Errorf("wiki: pdf request %s: %w", filename, err)
	}
	method := up.RequestUploadFiles.Method
	if method == "" {
		method = http.MethodPut
	}
	if method != http.MethodPut {
		return "", fmt.Errorf("wiki: pdf needs a PUT storage adapter")
	}
	req, err := http.NewRequestWithContext(ctx, method, up.RequestUploadFiles.PresignedURL, bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("wiki: pdf put %s: %w", filename, err)
	}
	req.Header.Set("Content-Type", "application/pdf")
	for _, h := range up.RequestUploadFiles.Headers {
		req.Header.Set(h.Name, h.Value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("wiki: pdf put %s: %w", filename, err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("wiki: pdf put %s: HTTP %d", filename, resp.StatusCode)
	}
	var conf struct {
		ConfirmUploadFiles struct {
			ID string `json:"id"`
		} `json:"confirmUploadFiles"`
	}
	if err := f.p.Mutate(ctx,
		`mutation($id: ID!) { confirmUploadFiles(id: $id) { id } }`,
		map[string]any{"id": up.RequestUploadFiles.ID}, &conf); err != nil {
		return "", fmt.Errorf("wiki: pdf confirm %s: %w", filename, err)
	}
	if conf.ConfirmUploadFiles.ID != "" {
		return conf.ConfirmUploadFiles.ID, nil
	}
	return up.RequestUploadFiles.ID, nil
}
