// Package b2 is a minimal Backblaze B2 native-API client shared by the backup
// agent (dump upload / restore) and the provisioner (plugin RPM download).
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
)

// Client is a minimal Backblaze B2 native API client.
//
// **invariant:** Authorize must be called before Upload, Download,
// DownloadToFile, List, or DeleteFile.
type Client struct {
	keyID  string
	appKey string
	bucket string

	apiURL      string
	dlURL       string
	authToken   string
	accountID   string
	bucketID    string
	uploadURL   string
	uploadToken string
}

// File is one entry returned by List / LatestFile.
type File struct {
	FileID          string `json:"fileId"`
	FileName        string `json:"fileName"`
	UploadTimestamp int64  `json:"uploadTimestamp"`
}

func New(keyID, appKey, bucket string) *Client {
	return &Client{keyID: keyID, appKey: appKey, bucket: bucket}
}

func (c *Client) Authorize() error {
	req, _ := http.NewRequest("GET", "https://api.backblazeb2.com/b2api/v2/b2_authorize_account", nil)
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
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return err
	}
	c.apiURL = out.ApiURL
	c.dlURL = out.DownloadURL
	c.authToken = out.AuthorizationToken
	c.accountID = out.AccountID
	return c.resolveBucketID()
}

func (c *Client) resolveBucketID() error {
	body, _ := json.Marshal(map[string]string{
		"accountId":  c.accountID,
		"bucketName": c.bucket,
	})
	req, _ := http.NewRequest("POST", c.apiURL+"/b2api/v2/b2_list_buckets", bytes.NewReader(body))
	req.Header.Set("Authorization", c.authToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var out struct {
		Buckets []struct {
			BucketID string `json:"bucketId"`
		} `json:"buckets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return err
	}
	if len(out.Buckets) == 0 {
		return fmt.Errorf("bucket %q not found", c.bucket)
	}
	c.bucketID = out.Buckets[0].BucketID
	return nil
}

func (c *Client) refreshUploadURL() error {
	body, _ := json.Marshal(map[string]string{"bucketId": c.bucketID})
	req, _ := http.NewRequest("POST", c.apiURL+"/b2api/v2/b2_get_upload_url", bytes.NewReader(body))
	req.Header.Set("Authorization", c.authToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var out struct {
		UploadURL          string `json:"uploadUrl"`
		AuthorizationToken string `json:"authorizationToken"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return err
	}
	c.uploadURL = out.UploadURL
	c.uploadToken = out.AuthorizationToken
	return nil
}

func (c *Client) Upload(key string, data []byte) error {
	if c.uploadURL == "" {
		if err := c.refreshUploadURL(); err != nil {
			return err
		}
	}
	h := sha1.New()
	h.Write(data)
	sha1hex := fmt.Sprintf("%x", h.Sum(nil))

	req, _ := http.NewRequest("POST", c.uploadURL, bytes.NewReader(data))
	req.Header.Set("Authorization", c.uploadToken)
	req.Header.Set("X-Bz-File-Name", key)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Bz-Content-Sha1", sha1hex)
	req.ContentLength = int64(len(data))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.uploadURL = "" // force refresh on next call
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		c.uploadURL = ""
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("b2 upload %s: %s: %s", key, resp.Status, body)
	}
	return nil
}

func (c *Client) Download(key string) ([]byte, error) {
	req, _ := http.NewRequest("GET", c.dlURL+"/file/"+c.bucket+"/"+key, nil)
	req.Header.Set("Authorization", c.authToken)
	resp, err := http.DefaultClient.Do(req)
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
	req, _ := http.NewRequestWithContext(ctx, "GET", c.dlURL+"/file/"+c.bucket+"/"+key, nil)
	req.Header.Set("Authorization", c.authToken)
	resp, err := http.DefaultClient.Do(req)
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
	body, _ := json.Marshal(map[string]interface{}{
		"bucketId":     c.bucketID,
		"prefix":       prefix,
		"maxFileCount": 1000,
	})
	req, _ := http.NewRequest("POST", c.apiURL+"/b2api/v2/b2_list_file_names", bytes.NewReader(body))
	req.Header.Set("Authorization", c.authToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Files []File `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out.Files, nil
}

func (c *Client) DeleteFile(fileID, fileName string) error {
	body, _ := json.Marshal(map[string]string{"fileId": fileID, "fileName": fileName})
	req, _ := http.NewRequest("POST", c.apiURL+"/b2api/v2/b2_delete_file_version", bytes.NewReader(body))
	req.Header.Set("Authorization", c.authToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("b2 delete %s: %s: %s", fileName, resp.Status, body)
	}
	return nil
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

// Reauthorize refreshes the auth token; call when requests start returning 401.
func (c *Client) Reauthorize() error {
	c.uploadURL = ""
	return c.Authorize()
}
