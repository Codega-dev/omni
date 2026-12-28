// Package b2 is a minimal Backblaze B2 native-API client shared by the backup
// agent (dump upload / restore) and the server (file storage).
//
// **invariant:** none — see individual exported symbols.
package b2

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
)

// Client is a minimal Backblaze B2 native API client.
//
// **invariant:** Authorize must be called before Upload, Download,
// DownloadToFile, List, or DeleteFile.
type Client struct {
	keyID  string
	appKey string
	bucket string

	// authURL is where Authorize signs in; tests point it at a fake.
	authURL string

	apiURL      string
	dlURL       string
	s3URL       string
	s3Region    string
	authToken   string
	accountID   string
	bucketID    string
	uploadURL   string
	uploadToken string
}

// NewWithAuthURL is New with another sign-in address: a fake B2 in a test,
// or a different B2 realm.
func NewWithAuthURL(keyID, appKey, bucket, authURL string) *Client {
	c := New(keyID, appKey, bucket)
	c.authURL = authURL
	return c
}

// File is one entry returned by List / LatestFile.
type File struct {
	FileID          string `json:"fileId"`
	FileName        string `json:"fileName"`
	UploadTimestamp int64  `json:"uploadTimestamp"`
}

func New(keyID, appKey, bucket string) *Client {
	return &Client{keyID: keyID, appKey: appKey, bucket: bucket, authURL: authorizeURL}
}

const authorizeURL = "https://api.backblazeb2.com/b2api/v2/b2_authorize_account"

// send runs the request build makes. B2 sign-ins last 24 hours, so a 401
// signs in again and sends a newly built request once more; build must read
// the client's addresses and token each time it is called. Any status other
// than 200 is returned to the caller as a response, never as an empty result.
func (c *Client) send(build func() (*http.Request, error)) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		req, err := build()
		if err != nil {
			return nil, err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusUnauthorized || attempt > 0 {
			return resp, nil
		}
		resp.Body.Close()
		if err := c.Reauthorize(); err != nil {
			return nil, fmt.Errorf("sign in again after 401: %w", err)
		}
	}
}

// api posts a JSON call to the B2 API and decodes a 200 answer into out (nil
// to ignore it). body is called per attempt: a new sign-in can change it.
func (c *Client) api(name string, body func() any, out any) error {
	resp, err := c.send(func() (*http.Request, error) { return c.apiRequest(name, body()) })
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return readAPI(name, resp, out)
}

func (c *Client) apiRequest(name string, body any) (*http.Request, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("POST", c.apiURL+"/b2api/v2/"+name, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", c.authToken)
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

// readAPI closes the answer, and turns any status but 200 into an error.
func readAPI(name string, resp *http.Response, out any) error {
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s: %s: %s", name, resp.Status, body)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) Authorize() error { return c.authorize(0) }

// authorize signs in. The API version is selected by the endpoint path:
// /b2api/v2/b2_authorize_account for the default answer and
// /b2api/v3/b2_authorize_account for version 3, whose answer nests the
// S3 address under apiInfo.storageApi (s3ApiUrl / s3ApiRegion).
func (c *Client) authorize(apiVersion int) error {
	url := c.authURL
	if apiVersion > 0 {
		// Swap the version segment of the auth URL: .../b2api/v2/... -> .../b2api/v3/...
		if i := strings.Index(url, "/b2api/v"); i >= 0 {
			url = url[:i] + "/b2api/v" + strconv.Itoa(apiVersion) + url[i+len("/b2api/v2"):]
		}
	}
	req, _ := http.NewRequest("GET", url, nil)
	req.SetBasicAuth(c.keyID, c.appKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("b2_authorize_account %s: %s", resp.Status, body)
	}
	var out struct {
		ApiURL             string `json:"apiUrl"`
		DownloadURL        string `json:"downloadUrl"`
		AuthorizationToken string `json:"authorizationToken"`
		AccountID          string `json:"accountId"`
		S3ApiURL           string `json:"s3ApiUrl"`
		S3ApiRegion        string `json:"s3ApiRegion"`
		ApiInfo            struct {
			StorageApi struct {
				ApiURL      string `json:"apiUrl"`
				DownloadURL string `json:"downloadUrl"`
				S3ApiURL    string `json:"s3ApiUrl"`
				S3ApiRegion string `json:"s3ApiRegion"`
			} `json:"storageApi"`
		} `json:"apiInfo"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return err
	}
	// A version-3 answer nests the API and download addresses under
	// apiInfo.storageApi; a version-2 answer has them at the top. Whatever
	// the answer lacks keeps its current value, so a version-3 sign-in
	// (for the S3 address) never blanks the endpoints the native calls use.
	keep := func(dst *string, vals ...string) {
		for _, v := range vals {
			if v != "" {
				*dst = v
				return
			}
		}
	}
	sa := out.ApiInfo.StorageApi
	keep(&c.apiURL, out.ApiURL, sa.ApiURL)
	keep(&c.dlURL, out.DownloadURL, sa.DownloadURL)
	keep(&c.authToken, out.AuthorizationToken)
	keep(&c.accountID, out.AccountID)
	keep(&c.s3URL, out.S3ApiURL, sa.S3ApiURL)
	keep(&c.s3Region, out.S3ApiRegion, sa.S3ApiRegion)
	return c.resolveBucketID()
}

// AuthorizeS3 signs in requesting API version 3, whose answer carries
// s3ApiUrl and s3ApiRegion — the address and region pgBackRest's S3
// repository uses. It is the same sign-in as Authorize, only the API
// version is requested.
func (c *Client) AuthorizeS3() error { return c.authorize(3) }

// S3Endpoint returns the S3 API address and region from the last sign-in
// (empty until a version-3 sign-in). The address is B2's per-region S3
// endpoint; pgBackRest gets it verbatim.
func (c *Client) S3Endpoint() (url, region string) { return c.s3URL, c.s3Region }

// resolveBucketID is part of signing in, so it does not go through send: a
// 401 here must not sign in again.
func (c *Client) resolveBucketID() error {
	const name = "b2_list_buckets"
	req, err := c.apiRequest(name, map[string]string{"accountId": c.accountID, "bucketName": c.bucket})
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	var out struct {
		Buckets []struct {
			BucketID string `json:"bucketId"`
		} `json:"buckets"`
	}
	if err := readAPI(name, resp, &out); err != nil {
		return err
	}
	if len(out.Buckets) == 0 {
		return fmt.Errorf("bucket %q not found", c.bucket)
	}
	c.bucketID = out.Buckets[0].BucketID
	return nil
}

func (c *Client) refreshUploadURL() error {
	var out struct {
		UploadURL          string `json:"uploadUrl"`
		AuthorizationToken string `json:"authorizationToken"`
	}
	err := c.api("b2_get_upload_url", func() any { return map[string]string{"bucketId": c.bucketID} }, &out)
	if err != nil {
		return err
	}
	if out.UploadURL == "" {
		return fmt.Errorf("b2_get_upload_url: the answer names no upload address")
	}
	c.uploadURL = out.UploadURL
	c.uploadToken = out.AuthorizationToken
	return nil
}

// Upload stores data under key. The upload address has a token of its own
// that expires too: a 401 gets a new address and tries once more.
func (c *Client) Upload(key string, data []byte) error {
	sha1hex := fmt.Sprintf("%x", sha1.Sum(data))
	for attempt := 0; ; attempt++ {
		if c.uploadURL == "" {
			if err := c.refreshUploadURL(); err != nil {
				return err
			}
		}
		status, err := c.uploadOnce(key, data, sha1hex)
		if err == nil {
			return nil
		}
		c.uploadURL = "" // a failed address is not used again
		if status != http.StatusUnauthorized || attempt > 0 {
			return err
		}
	}
}

// uploadOnce sends data to the current upload address and returns the status
// (0 when no answer came).
func (c *Client) uploadOnce(key string, data []byte, sha1hex string) (int, error) {
	req, err := http.NewRequest("POST", c.uploadURL, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", c.uploadToken)
	req.Header.Set("X-Bz-File-Name", key)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Bz-Content-Sha1", sha1hex)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	return resp.StatusCode, readAPI("b2 upload "+key, resp, nil)
}

func (c *Client) downloadRequest(ctx context.Context, key string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.dlURL+"/file/"+c.bucket+"/"+key, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", c.authToken)
	return req, nil
}

func (c *Client) Download(key string) ([]byte, error) {
	resp, err := c.send(func() (*http.Request, error) { return c.downloadRequest(context.Background(), key) })
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return nil, nil
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("b2 download %s: %s", key, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

// DownloadToFile streams an object to dest rather than buffering it in memory —
// used for plugin RPMs, which are far larger than the DB dumps Download handles.
func (c *Client) DownloadToFile(ctx context.Context, key, dest string) error {
	resp, err := c.send(func() (*http.Request, error) { return c.downloadRequest(ctx, key) })
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("b2 download %s: %s: %s", key, resp.Status, body)
	}
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.Copy(f, resp.Body); err != nil {
		return err
	}
	return nil
}

func (c *Client) List(prefix string) ([]File, error) {
	var out struct {
		Files []File `json:"files"`
	}
	err := c.api("b2_list_file_names", func() any {
		return map[string]any{"bucketId": c.bucketID, "prefix": prefix, "maxFileCount": 1000}
	}, &out)
	if err != nil {
		return nil, err
	}
	return out.Files, nil
}

func (c *Client) DeleteFile(fileID, fileName string) error {
	err := c.api("b2_delete_file_version", func() any {
		return map[string]string{"fileId": fileID, "fileName": fileName}
	}, nil)
	if err != nil {
		return fmt.Errorf("b2 delete %s: %w", fileName, err)
	}
	return nil
}

// FileVersion is one version of a file, as returned by
// b2_list_file_versions. Action is "upload", "hide" or "start": B2 does
// not report which version is visible. An upload is visible only when it
// is the newest upload for its name and no hide marker is newer than it;
// older uploads and uploads hidden by a newer hide marker are hidden but
// still billed until deleted.
type FileVersion struct {
	FileID     string `json:"fileId"`
	FileName   string `json:"fileName"`
	Action     string `json:"action"`
	UploadTime int64  `json:"uploadTimestamp"`
}

// VisibleFileVersion returns, for each name, the single visible upload
// version (if any). Hide and start markers are never visible.
func VisibleFileVersion(versions []FileVersion) map[string]FileVersion {
	visible := map[string]FileVersion{}
	newestHide := map[string]int64{}
	for _, v := range versions {
		if v.Action == "hide" && v.UploadTime > newestHide[v.FileName] {
			newestHide[v.FileName] = v.UploadTime
		}
	}
	for _, v := range versions {
		if v.Action != "upload" {
			continue
		}
		cur, ok := visible[v.FileName]
		if !ok || v.UploadTime > cur.UploadTime {
			visible[v.FileName] = v
		}
	}
	for name, v := range visible {
		if h, ok := newestHide[name]; ok && h > v.UploadTime {
			delete(visible, name)
		}
	}
	return visible
}

// ListFileVersions lists every version of every file under prefix, paging
// with nextFileName/nextFileId until the answer is exhausted. B2 pages
// through the versions of a single name with nextFileId, so both cursors
// must be carried forward. Unlike List (which returns only the latest
// version of each name), this sees the hidden versions a delete only hid.
func (c *Client) ListFileVersions(prefix string) ([]FileVersion, error) {
	var all []FileVersion
	var startName, startID string
	for {
		var out struct {
			Files        []FileVersion `json:"files"`
			NextFileName string        `json:"nextFileName"`
			NextFileID   string        `json:"nextFileId"`
		}
		body := func() any {
			m := map[string]any{"bucketId": c.bucketID, "prefix": prefix, "maxFileCount": 1000}
			if startName != "" {
				m["startFileName"] = startName
			}
			if startID != "" {
				m["startFileId"] = startID
			}
			return m
		}
		if err := c.api("b2_list_file_versions", body, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Files...)
		if out.NextFileName == "" && out.NextFileID == "" {
			return all, nil
		}
		if out.NextFileName == startName && out.NextFileID == startID {
			return all, nil // no progress: avoid looping forever
		}
		startName, startID = out.NextFileName, out.NextFileID
	}
}

// LatestFile returns the most recently uploaded file whose name starts with
// prefix, or nil if none exist.
func (c *Client) LatestFile(prefix string) (*File, error) {
	files, err := c.List(prefix)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, nil
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].UploadTimestamp > files[j].UploadTimestamp
	})
	return &files[0], nil
}

// Reauthorize signs in again. Every call does this by itself on a 401.
func (c *Client) Reauthorize() error {
	c.uploadURL = ""
	return c.Authorize()
}
