package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"example.com/omni/plugin"
)

// maxFileBytes is the largest file this plugin moves through Files
// storage in one call: the Files block's @maxsize(50mb), omni's hard
// limit for one upload (schema/core-files.dsl).
const maxFileBytes = 50 << 20

// fileMeta is what the plugin needs to know about a Files row before
// fetching its bytes.
type fileMeta struct {
	groupID   string
	size      int64
	confirmed bool
}

// fileStore is the Files-storage surface the handlers use: read a row's
// metadata, pull its bytes, export bytes into a group's storage, list
// the export rows of every group, and delete an export row.
// The production implementation is pluginFileStore; tests use a fake.
type fileStore interface {
	meta(ctx context.Context, id string) (fileMeta, error)
	fetch(ctx context.Context, id string, size int64) ([]byte, error)
	export(ctx context.Context, groupID, filename, mime string, data []byte) (string, error)
	listExports(ctx context.Context) ([]exportRow, error)
	deleteExport(ctx context.Context, id string) error
}

// exportRow is one row in a group's .git-export folder as the sweep sees
// it: the row id and when its bytes were uploaded.
type exportRow struct {
	ID         string
	UploadedAt time.Time
}

// callerMayAccess enforces the caller rule for a file's group: a caller
// whose kind is plugin or the server is trusted to have checked its own
// user (the server hands plugin callers every group); any other caller
// must belong to the group in question.
func callerMayAccess(ctx context.Context, groupID string) error {
	id, ok := plugin.IdentityFromContext(ctx)
	if ok && (id.Kind == "plugin" || id.Kind == plugin.KindServer) {
		return nil
	}
	if ok {
		for _, g := range id.GroupIDs {
			if g == groupID {
				return nil
			}
		}
	}
	return fmt.Errorf("git: that file belongs to a group you are not in")
}

// mimeForExt maps a lower-cased file extension (with the dot) to the
// MIME type an export stores. Unknown extensions are opaque bytes.
func mimeForExt(ext string) string {
	switch ext {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".svg":
		return "image/svg+xml"
	case ".bmp":
		return "image/bmp"
	case ".avif":
		return "image/avif"
	case ".ico":
		return "image/x-icon"
	default:
		return "application/octet-stream"
	}
}

// sha256Hex is the lower-case hex digest of data.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// exportFolderName is the per-group root folder exports land in,
// exportLife is how long an exported copy lives before the sweep
// (sweepExports) deletes it, and exportReuseWindow is how long an
// exported row is reused: the sweep deletes copies 7 days after upload,
// so answering only rows younger than 6 days leaves every answered id a
// day before the next sweep would take it.
const (
	exportFolderName  = ".git-export"
	exportLife        = 7 * 24 * time.Hour
	exportReuseWindow = 6 * 24 * time.Hour
)

// pluginFileStore is the production fileStore: it talks to Files and
// Folders through the plugin's own GraphQL client, so every read and
// write carries the plugin's grants and identity.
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
		return fileMeta{}, fmt.Errorf("git: file %s: %w", id, err)
	}
	if res.FilesByID == nil {
		return fileMeta{}, fmt.Errorf("git: no file %s", id)
	}
	return fileMeta{
		groupID:   res.FilesByID.GroupID,
		size:      res.FilesByID.SizeBytes,
		confirmed: res.FilesByID.ConfirmedAt != nil,
	}, nil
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
	var res struct {
		FilesDownloadURL string `json:"filesDownloadURL"`
	}
	if err := f.p.Query(ctx,
		`query($id: ID!) { filesDownloadURL(id: $id) }`,
		map[string]any{"id": id}, &res); err != nil {
		return nil, fmt.Errorf("git: download url for %s: %w", id, err)
	}
	if res.FilesDownloadURL == "" {
		return nil, fmt.Errorf("git: no download url for %s", id)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, res.FilesDownloadURL, nil)
	if err != nil {
		return nil, fmt.Errorf("git: fetch %s: %w", id, withoutURL(err))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("git: fetch %s: %w", id, withoutURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil, fmt.Errorf("git: fetch %s: HTTP %d", id, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, size+1))
	if err != nil {
		return nil, fmt.Errorf("git: fetch %s: %w", id, err)
	}
	if int64(len(data)) != size {
		return nil, fmt.Errorf("git: fetch %s: got %d bytes, want %d", id, len(data), size)
	}
	return data, nil
}

func (f pluginFileStore) export(ctx context.Context, groupID, filename, mime string, data []byte) (string, error) {
	folderID, err := f.exportFolder(ctx, groupID)
	if err != nil {
		return "", err
	}
	var existing struct {
		Files []struct {
			ID string `json:"id"`
		} `json:"files"`
	}
	cutoff := time.Now().Add(-exportReuseWindow).UTC().Format(time.RFC3339)
	if err := f.p.Query(ctx,
		`query($g: UUID!, $f: UUID!, $fn: String!, $cut: DateTime!) { files(filter: {groupId: {_eq: $g}, folderId: {_eq: $f}, filename: {_eq: $fn}, confirmedAt: {_is_null: false}, uploadedAt: {_gt: $cut}}, limit: 1) { id } }`,
		map[string]any{"g": groupID, "f": folderID, "fn": filename, "cut": cutoff}, &existing); err != nil {
		return "", fmt.Errorf("git: export lookup %s: %w", filename, err)
	}
	if len(existing.Files) > 0 {
		return existing.Files[0].ID, nil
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
			"filename": filename, "mimeType": mime, "sizeBytes": len(data),
			"groupId": groupID, "folderId": folderID,
		}}, &up); err != nil {
		return "", fmt.Errorf("git: export request %s: %w", filename, err)
	}
	method := up.RequestUploadFiles.Method
	if method == "" {
		method = http.MethodPut
	}
	if method != http.MethodPut {
		return "", fmt.Errorf("git: export needs a PUT storage adapter")
	}
	req, err := http.NewRequestWithContext(ctx, method, up.RequestUploadFiles.PresignedURL, bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("git: export put %s: %w", filename, withoutURL(err))
	}
	req.Header.Set("Content-Type", mime)
	for _, h := range up.RequestUploadFiles.Headers {
		req.Header.Set(h.Name, h.Value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("git: export put %s: %w", filename, withoutURL(err))
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("git: export put %s: HTTP %d", filename, resp.StatusCode)
	}
	var conf struct {
		ConfirmUploadFiles struct {
			ID string `json:"id"`
		} `json:"confirmUploadFiles"`
	}
	if err := f.p.Mutate(ctx,
		`mutation($id: ID!) { confirmUploadFiles(id: $id) { id } }`,
		map[string]any{"id": up.RequestUploadFiles.ID}, &conf); err != nil {
		return "", fmt.Errorf("git: export confirm %s: %w", filename, err)
	}
	if conf.ConfirmUploadFiles.ID != "" {
		return conf.ConfirmUploadFiles.ID, nil
	}
	return up.RequestUploadFiles.ID, nil
}

// exportFolder finds or creates the group's root .git-export folder.
func (f pluginFileStore) exportFolder(ctx context.Context, groupID string) (string, error) {
	var res struct {
		Folders []struct {
			ID string `json:"id"`
		} `json:"folders"`
	}
	if err := f.p.Query(ctx,
		`query($g: UUID!, $n: String!) { folders(filter: {groupId: {_eq: $g}, name: {_eq: $n}, parentId: {_is_null: true}}, limit: 1) { id } }`,
		map[string]any{"g": groupID, "n": exportFolderName}, &res); err != nil {
		return "", fmt.Errorf("git: export folder: %w", err)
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
		map[string]any{"input": map[string]any{"groupId": groupID, "name": exportFolderName}}, &created); err != nil {
		return "", fmt.Errorf("git: create export folder: %w", err)
	}
	return created.CreateFolders.ID, nil
}

// exportName is the content-addressed name an export stores: the
// sha256 hex of the bytes plus the lower-cased extension, so identical
// bytes share one row per group.
func exportName(path string, data []byte) string {
	return sha256Hex(data) + strings.ToLower(filepath.Ext(path))
}

// sweepExports deletes every .git-export row older than exportLife
// before now — the copies git.export stopped reusing — and answers how
// many it deleted. A failed delete is skipped and the sweep goes on with
// the rest; the failures are joined into the returned error, and the
// count covers only successful deletes.
func sweepExports(ctx context.Context, fs fileStore, now time.Time) (int, error) {
	rows, err := fs.listExports(ctx)
	if err != nil {
		return 0, err
	}
	cutoff := now.Add(-exportLife)
	var errs []error
	deleted := 0
	for _, row := range rows {
		if !row.UploadedAt.Before(cutoff) {
			continue
		}
		if err := fs.deleteExport(ctx, row.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		deleted++
	}
	return deleted, errors.Join(errs...)
}

// listExports returns every row in every group's .git-export folder with its id
// and upload time, the unconfirmed ones of an export that broke off included:
// nothing else ever removes those.
func (f pluginFileStore) listExports(ctx context.Context) ([]exportRow, error) {
	var res struct {
		Folders []struct {
			ID      string `json:"id"`
			GroupID string `json:"groupId"`
		} `json:"folders"`
	}
	if err := f.p.Query(ctx,
		`query($n: String!) { folders(filter: {name: {_eq: $n}, parentId: {_is_null: true}}) { id groupId } }`,
		map[string]any{"n": exportFolderName}, &res); err != nil {
		return nil, fmt.Errorf("git: list export folders: %w", err)
	}
	var rows []exportRow
	for _, folder := range res.Folders {
		var ex struct {
			Files []struct {
				ID         string `json:"id"`
				UploadedAt string `json:"uploadedAt"`
			} `json:"files"`
		}
		if err := f.p.Query(ctx,
			`query($f: UUID!) { files(filter: {folderId: {_eq: $f}}) { id uploadedAt } }`,
			map[string]any{"f": folder.ID}, &ex); err != nil {
			return nil, fmt.Errorf("git: list export rows %s: %w", folder.ID, err)
		}
		for _, file := range ex.Files {
			uploadedAt, err := time.Parse(time.RFC3339, file.UploadedAt)
			if err != nil {
				return nil, fmt.Errorf("git: export row %s uploadedAt %q: %w", file.ID, file.UploadedAt, err)
			}
			rows = append(rows, exportRow{ID: file.ID, UploadedAt: uploadedAt})
		}
	}
	return rows, nil
}

// deleteExport deletes one row by id. purge takes its bytes out of the storage
// backend with it, which a plain delete does not.
func (f pluginFileStore) deleteExport(ctx context.Context, id string) error {
	var res struct {
		DeleteFiles *bool `json:"deleteFiles"`
	}
	if err := f.p.Mutate(ctx,
		`mutation($id: ID!) { deleteFiles(id: $id, purge: true) }`,
		map[string]any{"id": id}, &res); err != nil {
		return fmt.Errorf("git: delete export %s: %w", id, err)
	}
	if res.DeleteFiles == nil || !*res.DeleteFiles {
		return fmt.Errorf("git: delete export %s: not deleted", id)
	}
	return nil
}
