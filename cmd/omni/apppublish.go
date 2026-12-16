package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// runApp handles `omni app {publish}`.
func runApp(args []string) error {
	if len(args) == 0 {
		printAppUsage(os.Stderr)
		return fmt.Errorf("app: expected a subcommand (publish)")
	}
	if strings.HasPrefix(args[0], "-") {
		return runAppPublish(args)
	}
	switch args[0] {
	case "publish":
		return runAppPublish(args[1:])
	default:
		printAppUsage(os.Stderr)
		return fmt.Errorf("app: unknown subcommand %q", args[0])
	}
}

// printAppUsage prints the usage for `omni app publish`.
func printAppUsage(w io.Writer) {
	fmt.Fprintln(w, "usage: omni app publish -server <origin> -dir <directory> [-group <handle>] [-label <text>]")
	fmt.Fprintln(w, "  OMNI_API_KEY must be set in the environment.")
}

// runAppPublish implements `omni app publish` with the process environment,
// stdout and the default HTTP client.
func runAppPublish(args []string) error {
	return runAppPublishWith(args, os.Getenv, os.Stdout, http.DefaultClient)
}

// runAppPublishWith implements `omni app publish`, taking its environment,
// output writer and HTTP client from the caller so tests can drive it without
// touching the process environment or the network.
func runAppPublishWith(args []string, getenv func(string) string, out io.Writer, client *http.Client) error {
	fs := flag.NewFlagSet("app publish", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	server := fs.String("server", "", "server origin, e.g. https://codega.io")
	dir := fs.String("dir", "", "built app directory")
	group := fs.String("group", "", "group handle (empty = root group)")
	label := fs.String("label", "", "label stored on the version")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// Refuse before any network call.
	info, err := os.Stat(*dir)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("app publish: -dir %q is not a directory", *dir)
	}
	if _, err := os.Stat(filepath.Join(*dir, "index.html")); err != nil {
		return fmt.Errorf("app publish: %q has no top-level index.html", *dir)
	}
	apiKey := getenv("OMNI_API_KEY")
	if apiKey == "" {
		return fmt.Errorf("app publish: OMNI_API_KEY is empty")
	}
	if *server == "" {
		return fmt.Errorf("app publish: -server is required")
	}

	ctx := context.Background()
	c := &appPublishClient{server: strings.TrimRight(*server, "/"), apiKey: apiKey, http: client}

	groupID, err := c.resolveGroup(ctx, *group)
	if err != nil {
		return err
	}

	versionID, err := c.createVersion(ctx, groupID, *label)
	if err != nil {
		return err
	}

	// Collect regular files recursively.
	var rels []string
	err = filepath.WalkDir(*dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(*dir, p)
		if err != nil {
			return err
		}
		rels = append(rels, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(rels)

	for _, rel := range rels {
		full := filepath.Join(*dir, filepath.FromSlash(rel))
		data, err := os.ReadFile(full)
		if err != nil {
			return err
		}
		mimeType := mime.TypeByExtension(filepath.Ext(rel))
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		// strip params
		if i := strings.Index(mimeType, ";"); i >= 0 {
			mimeType = strings.TrimSpace(mimeType[:i])
		}
		if err := uploadFileWithRetry(ctx, c, versionID, groupID, rel, filepath.Base(rel), mimeType, int64(len(data)), data, 4); err != nil {
			return err
		}
	}

	u, err := c.publish(ctx, versionID)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, versionID)
	fmt.Fprintln(out, u)
	return nil
}

type appPublishClient struct {
	server string
	apiKey string
	http   *http.Client
}

func (c *appPublishClient) httpClient() *http.Client {
	if c.http != nil {
		return c.http
	}
	return http.DefaultClient
}

func (c *appPublishClient) graphql(ctx context.Context, query string, vars map[string]any) (map[string]any, error) {
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.server+"/query", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var env struct {
		Data   map[string]any `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("decode graphql: %w", err)
	}
	if len(env.Errors) > 0 {
		return nil, fmt.Errorf("%s", env.Errors[0].Message)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("http %d", resp.StatusCode)
	}
	return env.Data, nil
}

func (c *appPublishClient) resolveGroup(ctx context.Context, handle string) (string, error) {
	if handle == "" {
		q := `query { groups(filter: {kind: {_eq: "system"}}) { id path } }`
		data, err := c.graphql(ctx, q, nil)
		if err != nil {
			return "", err
		}
		for _, g := range extractList(data, "groups") {
			path, _ := g["path"].(string)
			if path != rootGroupPath {
				continue
			}
			id, _ := g["id"].(string)
			if id == "" {
				return "", fmt.Errorf("app publish: root group id missing")
			}
			return id, nil
		}
		return "", fmt.Errorf("app publish: root group not found")
	}
	q := `query($h: String!) { groups(filter: {handle: {_eq: $h}}) { id } }`
	data, err := c.graphql(ctx, q, map[string]any{"h": handle})
	if err != nil {
		return "", err
	}
	groups := extractList(data, "groups")
	if len(groups) == 0 {
		return "", fmt.Errorf("app publish: unknown group %q", handle)
	}
	id, _ := groups[0]["id"].(string)
	if id == "" {
		return "", fmt.Errorf("app publish: group %q not found", handle)
	}
	return id, nil
}

func extractList(data map[string]any, key string) []map[string]any {
	if data == nil {
		return nil
	}
	v, ok := data[key]
	if !ok {
		return nil
	}
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(arr))
	for _, e := range arr {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// viewerID reads the caller's id from the server. A null viewer means the API
// key was not accepted.
func (c *appPublishClient) viewerID(ctx context.Context) (string, error) {
	data, err := c.graphql(ctx, `query { viewer { id } }`, nil)
	if err != nil {
		return "", err
	}
	viewer, _ := data["viewer"].(map[string]any)
	id, _ := viewer["id"].(string)
	if id == "" {
		return "", fmt.Errorf("app publish: API key was not accepted")
	}
	return id, nil
}

func (c *appPublishClient) createVersion(ctx context.Context, groupID, label string) (string, error) {
	createdBy, err := c.viewerID(ctx)
	if err != nil {
		return "", err
	}
	input := map[string]any{"groupId": groupID, "createdBy": createdBy}
	if label != "" {
		input["label"] = label
	}
	q := `mutation($input: WebAppVersionsCreateInput!) { createWebAppVersions(input: $input) { id } }`
	data, err := c.graphql(ctx, q, map[string]any{"input": input})
	if err != nil {
		return "", err
	}
	v, ok := data["createWebAppVersions"].(map[string]any)
	if !ok {
		return "", fmt.Errorf("app publish: create version returned no id")
	}
	id, _ := v["id"].(string)
	if id == "" {
		return "", fmt.Errorf("app publish: create version returned no id")
	}
	return id, nil
}

func uploadFileWithRetry(ctx context.Context, c *appPublishClient, versionID, groupID, relPath, filename, mimeType string, size int64, data []byte, attempts int) error {
	var lastErr error
	for i := 0; i < attempts; i++ {
		if err := uploadOne(ctx, c, versionID, groupID, relPath, filename, mimeType, size, data); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("upload failed")
	}
	return lastErr
}

func uploadOne(ctx context.Context, c *appPublishClient, versionID, groupID, relPath, filename, mimeType string, size int64, data []byte) error {
	q := `mutation($input: RequestUploadWebAppFilesInput!) { requestUploadWebAppFiles(input: $input) { id presignedURL method headers { name value } } }`
	input := map[string]any{
		"groupId":   groupID,
		"versionId": versionID,
		"path":      relPath,
		"filename":  filename,
		"mimeType":  mimeType,
		"sizeBytes": size,
	}
	respData, err := c.graphql(ctx, q, map[string]any{"input": input})
	if err != nil {
		return err
	}
	res, ok := respData["requestUploadWebAppFiles"].(map[string]any)
	if !ok {
		return fmt.Errorf("no upload response")
	}
	id, _ := res["id"].(string)
	urlStr, _ := res["presignedURL"].(string)
	method, _ := res["method"].(string)
	if method == "" {
		method = http.MethodPut
	}
	req, err := http.NewRequestWithContext(ctx, method, urlStr, bytes.NewReader(data))
	if err != nil {
		return err
	}
	// headers
	if hs, ok := res["headers"].([]any); ok {
		for _, h := range hs {
			if hm, ok := h.(map[string]any); ok {
				name, _ := hm["name"].(string)
				value, _ := hm["value"].(string)
				if name != "" {
					req.Header.Set(name, value)
				}
			}
		}
	}
	// default content-type if not provided
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", mimeType)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("upload %s: HTTP %d", relPath, resp.StatusCode)
	}

	// confirm
	cq := `mutation($id: ID!) { confirmUploadWebAppFiles(id: $id) { id } }`
	_, err = c.graphql(ctx, cq, map[string]any{"id": id})
	return err
}

func (c *appPublishClient) publish(ctx context.Context, versionID string) (string, error) {
	body, _ := json.Marshal(map[string]string{"version_id": versionID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.server+"/apps/publish", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// try to extract message
		var e struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &e) == nil {
			if e.Error != "" {
				return "", fmt.Errorf("%s", e.Error)
			}
			if e.Message != "" {
				return "", fmt.Errorf("%s", e.Message)
			}
		}
		return "", fmt.Errorf("publish refused: HTTP %d", resp.StatusCode)
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if out.URL == "" {
		// maybe field named url
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil {
			if u, ok := m["url"].(string); ok {
				out.URL = u
			}
		}
	}
	return out.URL, nil
}
