package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// OneDriveStorage stores references to Microsoft OneDrive files. Bytes
// never transit the server — the client opens the OneDrive Picker JS SDK
// using its own auth session, picks a file, and registers the item ID or
// share URL via requestUpload + confirmUpload.
//
// An Azure app registration (client ID + secret + tenant ID) is optional.
// When configured, the server can generate fresh share links via the
// Microsoft Graph API and stat file metadata. Without credentials it
// returns the stored URL directly and skips size verification.
//
// **invariant:** ONEDRIVE_CLIENT_ID, ONEDRIVE_CLIENT_SECRET, and
// ONEDRIVE_TENANT_ID are the only credential sources — never the DSL config.
type OneDriveStorage struct {
	appToken func(ctx context.Context) (string, error) // nil = no app credentials
}

const onedriveAdapterName = "onedrive"

func init() {
	Register(onedriveAdapterName, newOneDriveStorage)
}

// newOneDriveStorage is the Adapter factory. No required config keys.
// Credentials (all optional):
//   - ONEDRIVE_CLIENT_ID      Azure app client ID
//   - ONEDRIVE_CLIENT_SECRET  Azure app client secret
//   - ONEDRIVE_TENANT_ID      Azure tenant ID (use "common" for multi-tenant)
func newOneDriveStorage(_ map[string]string, creds Credentials) (Storage, error) {
	s := &OneDriveStorage{}
	if t := loadOneDriveAppToken(creds); t != nil {
		s.appToken = t
	}
	return s, nil
}

// IsReference satisfies ReferenceStorage.
func (s *OneDriveStorage) IsReference() bool { return true }

// PresignedUpload returns a PICKER response. The client opens the OneDrive
// File Picker v8 using its own Microsoft auth session, picks a file, and
// passes the resulting item ID or driveItem URL as externalKey to confirmUpload.
func (s *OneDriveStorage) PresignedUpload(_ context.Context, _ string, opt UploadOptions) (PresignedURL, error) {
	ttl := opt.TTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	return PresignedURL{
		URL:    "",
		Method: "PICKER",
		FormParams: map[string]string{
			"picker_type": "onedrive",
		},
		Expires: time.Now().Add(ttl),
	}, nil
}

// PresignedDownload returns a URL to open the OneDrive file. The key is the
// item ID or share URL stored at confirmUpload time.
// With app credentials the server requests a fresh sharing link via Graph API.
// Without credentials it returns the key as-is (expected to be a share URL).
func (s *OneDriveStorage) PresignedDownload(ctx context.Context, key string, ttl time.Duration) (PresignedURL, error) {
	if ttl <= 0 {
		ttl = time.Hour
	}
	if s.appToken != nil {
		if link, err := s.graphCreateLink(ctx, key); err == nil {
			return PresignedURL{URL: link, Method: "GET", Expires: time.Now().Add(ttl)}, nil
		}
	}
	// Fall back: key is the share URL the client stored.
	viewURL := key
	if !strings.HasPrefix(key, "http") {
		// Treat as a plain item ID — build a direct open URL.
		viewURL = "https://onedrive.live.com/?id=" + url.QueryEscape(key)
	}
	return PresignedURL{URL: viewURL, Method: "GET", Expires: time.Now().Add(ttl)}, nil
}

// Stat calls the Graph API to retrieve file size. Soft failure without creds.
func (s *OneDriveStorage) Stat(ctx context.Context, key string) (int64, string, error) {
	if s.appToken == nil {
		return 0, "", nil
	}
	tok, err := s.appToken(ctx)
	if err != nil {
		return 0, "", nil
	}
	// key is expected to be a driveItem ID in the form "<driveID>:<itemID>"
	// or a plain item ID on the user's default drive.
	apiURL := "https://graph.microsoft.com/v1.0/me/drive/items/" +
		url.PathEscape(key) + "?$select=size,eTag"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return 0, "", nil
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return 0, "", nil
	}
	defer resp.Body.Close()
	var body struct {
		Size int64  `json:"size"`
		ETag string `json:"eTag"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return 0, "", nil
	}
	return body.Size, body.ETag, nil
}

// Delete is a no-op.
func (s *OneDriveStorage) Delete(_ context.Context, _ string) error { return nil }

func (s *OneDriveStorage) graphCreateLink(ctx context.Context, itemID string) (string, error) {
	tok, err := s.appToken(ctx)
	if err != nil {
		return "", err
	}
	apiURL := "https://graph.microsoft.com/v1.0/me/drive/items/" +
		url.PathEscape(itemID) + "/createLink"
	body := `{"type":"view","scope":"organization"}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, strings.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("graph createLink: HTTP %d: %s", resp.StatusCode, b)
	}
	var out struct {
		Link struct {
			WebURL string `json:"webUrl"`
		} `json:"link"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	return out.Link.WebURL, nil
}

// loadOneDriveAppToken returns a client-credentials token factory using the
// Azure app registration in creds, or nil if unconfigured.
func loadOneDriveAppToken(creds Credentials) func(ctx context.Context) (string, error) {
	clientID := creds["ONEDRIVE_CLIENT_ID"]
	clientSecret := creds["ONEDRIVE_CLIENT_SECRET"]
	tenantID := creds["ONEDRIVE_TENANT_ID"]
	if clientID == "" || clientSecret == "" || tenantID == "" {
		return nil
	}
	return func(ctx context.Context) (string, error) {
		tokenURL := fmt.Sprintf(
			"https://login.microsoftonline.com/%s/oauth2/v2.0/token", tenantID)
		form := url.Values{
			"grant_type":    {"client_credentials"},
			"client_id":     {clientID},
			"client_secret": {clientSecret},
			"scope":         {"https://graph.microsoft.com/.default"},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL,
			strings.NewReader(form.Encode()))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		var tok struct {
			AccessToken string `json:"access_token"`
			Error       string `json:"error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
			return "", err
		}
		if tok.Error != "" {
			return "", fmt.Errorf("onedrive token: %s", tok.Error)
		}
		return tok.AccessToken, nil
	}
}
