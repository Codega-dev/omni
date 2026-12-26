package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"example.com/omni/plugin"
)

// stagingLife is how long an image upload for wiki.image.save lives before
// sweepStaging deletes it: a save copies the bytes into git, so a staging row
// older than a day is garbage, whether it was saved, abandoned or never sent.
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
	// listStaging returns every upload in every group's .wiki-images/uploads
	// folder, the unconfirmed ones too: nothing else ever removes those.
	listStaging(ctx context.Context) ([]stagingRow, error)
	// deleteStaging deletes one staged upload by id, its bytes included.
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
	// link is a presigned GET of id's bytes that works for ttl.
	link(ctx context.Context, id string, ttl time.Duration) (string, error)
	// stage makes a row for an upload of exactly size bytes in groupID's
	// .wiki-images/uploads folder, with a link to send them to that works for
	// ttl.
	stage(ctx context.Context, groupID, filename, mime string, size int64, ttl time.Duration) (stagedUpload, error)
	// confirm checks that a staged upload's bytes arrived, all of them, and
	// marks its row so. Confirming again changes nothing.
	confirm(ctx context.Context, id string) error
}

// stagedUpload is a reserved Files row and how to send its bytes: a PUT.
type stagedUpload struct {
	ID, URL, Method string
	Headers         []uploadHeader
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

func (f pluginFileStore) link(ctx context.Context, id string, ttl time.Duration) (string, error) {
	var res struct {
		FilesDownloadURL string `json:"filesDownloadURL"`
	}
	if err := f.p.Query(ctx,
		`query($id: ID!, $ttl: Int) { filesDownloadURL(id: $id, expiresIn: $ttl) }`,
		map[string]any{"id": id, "ttl": int(ttl / time.Second)}, &res); err != nil {
		return "", fmt.Errorf("wiki: download url for %s: %w", id, err)
	}
	if res.FilesDownloadURL == "" {
		return "", fmt.Errorf("wiki: no download url for %s", id)
	}
	return res.FilesDownloadURL, nil
}

// withoutURL is err without the address http.Client puts in its errors. A
// presigned address is all it takes to use the file, and errors are logged and
// answered to clients.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func (f pluginFileStore) fetch(ctx context.Context, id string, size int64) ([]byte, error) {
	link, err := f.link(ctx, id, imageLinkTTL)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, fmt.Errorf("wiki: fetch %s: %w", id, withoutURL(err))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("wiki: fetch %s: %w", id, withoutURL(err))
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

// listStaging returns every upload in every group's .wiki-images/uploads folder,
// confirmed or not, with its id and the time it was asked for.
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
				`query($f: UUID!) { files(filter: {folderId: {_eq: $f}}) { id uploadedAt } }`,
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

// deleteStaging deletes one staged upload by id. purge takes its bytes out of the
// storage backend with the row, which a plain delete does not.
func (f pluginFileStore) deleteStaging(ctx context.Context, id string) error {
	var res struct {
		DeleteFiles *bool `json:"deleteFiles"`
	}
	if err := f.p.Mutate(ctx,
		`mutation($id: ID!) { deleteFiles(id: $id, purge: true) }`,
		map[string]any{"id": id}, &res); err != nil {
		return fmt.Errorf("wiki: delete staging %s: %w", id, err)
	}
	if res.DeleteFiles == nil || !*res.DeleteFiles {
		return fmt.Errorf("wiki: delete staging %s: not deleted", id)
	}
	return nil
}

// folder finds or creates the folder called name in groupID, under parentID or,
// with "", at the root.
func (f pluginFileStore) folder(ctx context.Context, groupID, parentID, name string) (string, error) {
	doc := `query($g: UUID!, $n: String!) { folders(filter: {groupId: {_eq: $g}, name: {_eq: $n}, parentId: {_is_null: true}}, limit: 1) { id } }`
	vars := map[string]any{"g": groupID, "n": name}
	input := map[string]any{"groupId": groupID, "name": name}
	if parentID != "" {
		doc = `query($g: UUID!, $n: String!, $p: UUID!) { folders(filter: {groupId: {_eq: $g}, name: {_eq: $n}, parentId: {_eq: $p}}, limit: 1) { id } }`
		vars["p"], input["parentId"] = parentID, parentID
	}
	var res struct {
		Folders []struct {
			ID string `json:"id"`
		} `json:"folders"`
	}
	if err := f.p.Query(ctx, doc, vars, &res); err != nil {
		return "", fmt.Errorf("wiki: folder %s: %w", name, err)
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
		map[string]any{"input": input}, &created); err != nil {
		return "", fmt.Errorf("wiki: create folder %s: %w", name, err)
	}
	return created.CreateFolders.ID, nil
}

// pdfFolder finds or creates the group's root .wiki-pdf folder.
func (f pluginFileStore) pdfFolder(ctx context.Context, groupID string) (string, error) {
	return f.folder(ctx, groupID, "", pdfFolderName)
}

// requestUpload reserves a Files row in a folder and answers the PUT its bytes
// go to. The row's owner is the plugin's own account.
//
// **On a storage adapter that takes no plain PUT:** an error.
func (f pluginFileStore) requestUpload(ctx context.Context, groupID, folderID, filename, mime string, size int64, ttl time.Duration) (stagedUpload, error) {
	var up struct {
		RequestUploadFiles struct {
			ID           string         `json:"id"`
			PresignedURL string         `json:"presignedURL"`
			Method       string         `json:"method"`
			Headers      []uploadHeader `json:"headers"`
		} `json:"requestUploadFiles"`
	}
	if err := f.p.Mutate(ctx,
		`mutation($input: RequestUploadFilesInput!, $ttl: Int) { requestUploadFiles(input: $input, expiresIn: $ttl) { id presignedURL method headers { name value } } }`,
		map[string]any{"ttl": int(ttl / time.Second), "input": map[string]any{
			"filename": filename, "mimeType": mime, "sizeBytes": size,
			"groupId": groupID, "folderId": folderID,
		}}, &up); err != nil {
		return stagedUpload{}, fmt.Errorf("wiki: request an upload of %s: %w", filename, err)
	}
	r := up.RequestUploadFiles
	if r.Method != "" && r.Method != http.MethodPut {
		return stagedUpload{}, fmt.Errorf("wiki: uploading %s needs a PUT storage adapter", filename)
	}
	return stagedUpload{ID: r.ID, URL: r.PresignedURL, Method: http.MethodPut, Headers: r.Headers}, nil
}

// stage is fileStore's.
func (f pluginFileStore) stage(ctx context.Context, groupID, filename, mime string, size int64, ttl time.Duration) (stagedUpload, error) {
	root, err := f.folder(ctx, groupID, "", stagingFolderName)
	if err != nil {
		return stagedUpload{}, err
	}
	folderID, err := f.folder(ctx, groupID, root, uploadsFolderName)
	if err != nil {
		return stagedUpload{}, err
	}
	return f.requestUpload(ctx, groupID, folderID, filename, mime, size, ttl)
}

func (f pluginFileStore) confirm(ctx context.Context, id string) error {
	var conf struct {
		ConfirmUploadFiles struct {
			ID string `json:"id"`
		} `json:"confirmUploadFiles"`
	}
	if err := f.p.Mutate(ctx,
		`mutation($id: ID!) { confirmUploadFiles(id: $id) { id } }`,
		map[string]any{"id": id}, &conf); err != nil {
		return fmt.Errorf("wiki: confirm %s: %w", id, err)
	}
	return nil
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
	up, err := f.requestUpload(ctx, groupID, folderID, filename, "application/pdf", int64(len(data)), time.Hour)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, up.Method, up.URL, bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("wiki: pdf put %s: %w", filename, withoutURL(err))
	}
	req.Header.Set("Content-Type", "application/pdf")
	for _, h := range up.Headers {
		req.Header.Set(h.Name, h.Value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("wiki: pdf put %s: %w", filename, withoutURL(err))
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("wiki: pdf put %s: HTTP %d", filename, resp.StatusCode)
	}
	return up.ID, f.confirm(ctx, up.ID)
}
