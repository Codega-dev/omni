// Package upload stores attachment bytes as Files rows through the
// engine's two-phase flow: lookup-by-filename (content-hash names
// dedup), requestUploadFiles for a presigned URL, PUT the bytes,
// confirmUploadFiles. It mirrors garnish's labelfeed row-file flow —
// the reference implementation — so the plugin and the designer agree
// on how a file comes to exist.
//
// **invariant:** Upload is idempotent per filename: the same bytes
// under the same hashed name upload once and link twice.
package upload

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
)

// Do posts one GraphQL document and decodes into out.
type Do interface {
	Do(ctx context.Context, query string, vars map[string]any, out any) error
}

// Client is the upload HTTP transport for presigned PUTs.
type Client struct {
	GraphQL Do
	HTTP    *http.Client
}

// Upload stores data as filename/mime and returns the Files row id,
// uploading only when no row with this name exists yet.
func (c Client) Upload(ctx context.Context, filename, mime string, data []byte) (string, error) {
	if id, ok, err := c.lookup(ctx, filename); err != nil || ok {
		return id, err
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
	if err := c.GraphQL.Do(ctx,
		`mutation($input: RequestUploadFilesInput!) { requestUploadFiles(input: $input) { id presignedURL method headers { name value } } }`,
		map[string]any{"input": map[string]any{
			"filename": filename, "mimeType": mime, "sizeBytes": len(data),
		}}, &up); err != nil {
		return "", fmt.Errorf("upload: request %s: %w", filename, err)
	}
	method := up.RequestUploadFiles.Method
	if method == "" {
		method = http.MethodPut
	}
	req, err := http.NewRequestWithContext(ctx, method, up.RequestUploadFiles.PresignedURL, bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("upload: build %s: %w", filename, err)
	}
	req.Header.Set("Content-Type", mime)
	for _, h := range up.RequestUploadFiles.Headers {
		req.Header.Set(h.Name, h.Value)
	}
	httpc := c.HTTP
	if httpc == nil {
		httpc = http.DefaultClient
	}
	resp, err := httpc.Do(req)
	if err != nil {
		return "", fmt.Errorf("upload: put %s: %w", filename, err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("upload: put %s: HTTP %d", filename, resp.StatusCode)
	}
	var conf struct {
		ConfirmUploadFiles struct {
			ID string `json:"id"`
		} `json:"confirmUploadFiles"`
	}
	if err := c.GraphQL.Do(ctx,
		`mutation($id: ID!) { confirmUploadFiles(id: $id) { id } }`,
		map[string]any{"id": up.RequestUploadFiles.ID}, &conf); err != nil {
		return "", fmt.Errorf("upload: confirm %s: %w", filename, err)
	}
	return conf.ConfirmUploadFiles.ID, nil
}

func (c Client) lookup(ctx context.Context, filename string) (string, bool, error) {
	var found struct {
		Files []struct {
			ID string `json:"id"`
		} `json:"files"`
	}
	if err := c.GraphQL.Do(ctx,
		`query($fn: String!) { files(filter: {filename: {_eq: $fn}}) { id } }`,
		map[string]any{"fn": filename}, &found); err != nil {
		return "", false, fmt.Errorf("upload: lookup %s: %w", filename, err)
	}
	if len(found.Files) > 0 {
		return found.Files[0].ID, true, nil
	}
	return "", false, nil
}
