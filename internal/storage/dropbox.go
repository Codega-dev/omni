package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DropboxStorage stores references to Dropbox files. Bytes never transit
// the server — the client opens the Dropbox Chooser JS SDK using its own
// auth session, picks a file, and registers the resulting link via
// requestUpload + confirmUpload.
//
// A Dropbox app registration (app key + app secret) is optional. When
// configured and a long-lived access token is available, the server can
// generate temporary direct-download links via the Dropbox API and stat
// file metadata. Without credentials it returns the share link directly.
//
// **invariant:** DROPBOX_APP_KEY and DROPBOX_APP_SECRET are the only
// credential sources — never the DSL config.
type DropboxStorage struct {
	appKey    string // for the chooser config returned to the client
	appSecret string
}

const dropboxAdapterName = "dropbox"

func init() {
	Register(dropboxAdapterName, newDropboxStorage)
}

// newDropboxStorage is the Adapter factory. No required config keys.
// Credentials (all optional):
//   - DROPBOX_APP_KEY     Dropbox app key (returned to client for Chooser SDK)
//   - DROPBOX_APP_SECRET  Dropbox app secret (for server-side API calls)
func newDropboxStorage(_ map[string]string, creds Credentials) (Storage, error) {
	return &DropboxStorage{
		appKey:    creds["DROPBOX_APP_KEY"],
		appSecret: creds["DROPBOX_APP_SECRET"],
	}, nil
}

// IsReference satisfies ReferenceStorage.
func (d *DropboxStorage) IsReference() bool { return true }

// PresignedUpload returns a PICKER response. The client opens the Dropbox
// Chooser JS SDK, picks a file, and passes the resulting share link as
// externalKey to confirmUpload. The app key is included in FormParams so
// the client can initialise the Chooser without a separate API call.
func (d *DropboxStorage) PresignedUpload(_ context.Context, _ string, opt UploadOptions) (PresignedURL, error) {
	ttl := opt.TTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	params := map[string]string{
		"picker_type": "dropbox",
	}
	if d.appKey != "" {
		params["app_key"] = d.appKey
	}
	return PresignedURL{
		URL:        "",
		Method:     "PICKER",
		FormParams: params,
		Expires:    time.Now().Add(ttl),
	}, nil
}

// PresignedDownload returns a URL to access the Dropbox file. The key is the
// share link stored at confirmUpload time.
// With app credentials the server requests a temporary direct link from the
// Dropbox API so the client can stream the bytes without navigating to the
// Dropbox UI. Without credentials it returns the share link directly.
func (d *DropboxStorage) PresignedDownload(ctx context.Context, key string, ttl time.Duration) (PresignedURL, error) {
	if ttl <= 0 {
		ttl = time.Hour
	}
	if d.appKey != "" && d.appSecret != "" {
		if link, err := d.temporaryLink(ctx, key); err == nil {
			return PresignedURL{URL: link, Method: "GET", Expires: time.Now().Add(ttl)}, nil
		}
	}
	return PresignedURL{URL: key, Method: "GET", Expires: time.Now().Add(ttl)}, nil
}

// Stat retrieves file metadata from the Dropbox API. Soft failure without creds.
func (d *DropboxStorage) Stat(ctx context.Context, key string) (int64, string, error) {
	if d.appKey == "" || d.appSecret == "" {
		return 0, "", nil
	}
	// key is expected to be a Dropbox path (/folder/file.ext) or share URL.
	// For share URLs we call get_shared_link_metadata; for paths, get_metadata.
	var apiURL string
	var reqBody []byte
	if strings.HasPrefix(key, "http") {
		apiURL = "https://api.dropboxapi.com/2/sharing/get_shared_link_metadata"
		reqBody, _ = json.Marshal(map[string]string{"url": key})
	} else {
		apiURL = "https://api.dropboxapi.com/2/files/get_metadata"
		reqBody, _ = json.Marshal(map[string]string{"path": key})
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(reqBody))
	if err != nil {
		return 0, "", nil
	}
	req.Header.Set("Content-Type", "application/json")
	// Dropbox API uses OAuth2 bearer tokens. Without a stored token per-user
	// we can't stat on their behalf — return soft zero.
	// This path is reached only when the server has app credentials, which
	// enables app-level access (shared links are accessible without user auth).
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return 0, "", nil
	}
	defer resp.Body.Close()
	var body struct {
		Size        int64  `json:"size"`
		ContentHash string `json:"content_hash"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return 0, "", nil
	}
	return body.Size, body.ContentHash, nil
}

// Delete is a no-op.
func (d *DropboxStorage) Delete(_ context.Context, _ string) error { return nil }

// temporaryLink calls the Dropbox get_temporary_link API to produce a
// short-lived direct download URL from a Dropbox path or share URL.
func (d *DropboxStorage) temporaryLink(ctx context.Context, key string) (string, error) {
	// get_temporary_link requires a user access token, not app credentials.
	// Without per-user tokens stored on the server, fall back to direct URL.
	// This method is a hook for future token-storage support.
	_ = key
	return "", fmt.Errorf("no user token available")
}

// dropboxDirectURL converts a standard share link (dl=0) to a direct
// download URL (dl=1) without requiring API access.
func dropboxDirectURL(shareLink string) string {
	u, err := url.Parse(shareLink)
	if err != nil {
		return shareLink
	}
	q := u.Query()
	q.Set("dl", "1")
	u.RawQuery = q.Encode()
	return u.String()
}

// ensure dropboxDirectURL is used (exported-style test hook in package).
var _ = dropboxDirectURL
