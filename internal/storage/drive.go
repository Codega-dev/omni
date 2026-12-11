package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// DriveStorage stores references to Google Drive files. Bytes never
// transit the server — the client opens the Drive Picker JS SDK using
// its own OAuth session, picks a file, then registers the file ID via
// requestUpload + confirmUpload. The storage_key column holds the Drive
// file ID after confirmation.
//
// A Google service account is optional. When configured, the server can
// generate authenticated download URLs and stat files. Without one, the
// server returns a standard Drive view URL and skips size verification.
//
// **invariant:** GOOGLE_SERVICE_ACCOUNT_JSON (inline) or
// GOOGLE_SERVICE_ACCOUNT_FILE (path) are the only credential sources.
// They are never stored in the DSL @storage config.
type DriveStorage struct {
	folder      string
	saToken     func(ctx context.Context) (string, error) // nil = no service account
}

const driveAdapterName = "drive"

func init() {
	Register(driveAdapterName, newDriveStorage)
}

// newDriveStorage is the Adapter factory. config keys:
//
//   - folder  (optional) prefix prepended to the storage key in the public_id
//   - mode    (optional) "reference" (default) or "bytes". "bytes" selects
//     the byte-storage backend (DriveBytesStorage) where omni owns the
//     files; anything else keeps the reference behavior below.
//
// Credentials (all optional in reference mode):
//   - GOOGLE_SERVICE_ACCOUNT_JSON  inline service account JSON
//   - GOOGLE_SERVICE_ACCOUNT_FILE  path to a service account JSON file
func newDriveStorage(config map[string]string, creds Credentials) (Storage, error) {
	if config["mode"] == "bytes" {
		return newDriveBytesStorage(config, creds)
	}
	d := &DriveStorage{
		folder: strings.Trim(config["folder"], "/"),
	}
	if sa := loadGoogleServiceAccount(creds, "https://www.googleapis.com/auth/drive.readonly"); sa != nil {
		d.saToken = sa
	}
	return d, nil
}

// IsReference satisfies ReferenceStorage — signals the engine to skip
// byte-level size verification in confirmUpload.
func (d *DriveStorage) IsReference() bool { return true }

// PresignedUpload returns a PICKER response. The client uses the Drive
// Picker JS SDK with its own OAuth session to let the user select a file,
// then passes the resulting Drive file ID as externalKey to confirmUpload.
func (d *DriveStorage) PresignedUpload(_ context.Context, _ string, opt UploadOptions) (PresignedURL, error) {
	ttl := opt.TTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	return PresignedURL{
		URL:    "",
		Method: "PICKER",
		FormParams: map[string]string{
			"picker_type": "google-drive",
		},
		Expires: time.Now().Add(ttl),
	}, nil
}

// PresignedDownload returns a URL to open the Drive file. The key is the
// Drive file ID stored by the client at confirmUpload time.
// With a service account the server fetches a short-lived direct download
// link; without one it returns the standard Drive view URL.
func (d *DriveStorage) PresignedDownload(ctx context.Context, key string, ttl time.Duration) (PresignedURL, error) {
	if ttl <= 0 {
		ttl = time.Hour
	}
	if d.saToken != nil {
		link, err := d.driveDownloadURL(ctx, key)
		if err == nil {
			return PresignedURL{
				URL:     link,
				Method:  "GET",
				Expires: time.Now().Add(ttl),
			}, nil
		}
		// Fall through to public URL on auth failure.
	}
	return PresignedURL{
		URL:     "https://drive.google.com/file/d/" + url.PathEscape(key) + "/view",
		Method:  "GET",
		Expires: time.Now().Add(ttl),
	}, nil
}

// Stat retrieves the file's byte size from the Drive API using the service
// account. Returns (0, "", nil) when no service account is configured or
// when the file is not accessible — the engine treats this as a soft pass.
func (d *DriveStorage) Stat(ctx context.Context, key string) (int64, string, error) {
	if d.saToken == nil {
		return 0, "", nil
	}
	tok, err := d.saToken(ctx)
	if err != nil {
		return 0, "", nil // soft failure
	}
	apiURL := "https://www.googleapis.com/drive/v3/files/" +
		url.PathEscape(key) + "?fields=size,md5Checksum"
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
		Size        string `json:"size"`
		MD5Checksum string `json:"md5Checksum"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return 0, "", nil
	}
	var size int64
	fmt.Sscanf(body.Size, "%d", &size)
	return size, body.MD5Checksum, nil
}

// Delete is a no-op — the server has no permission to delete files from
// the user's Google Drive.
func (d *DriveStorage) Delete(_ context.Context, _ string) error { return nil }

// driveDownloadURL fetches a short-lived webContentLink from the Drive API.
func (d *DriveStorage) driveDownloadURL(ctx context.Context, fileID string) (string, error) {
	tok, err := d.saToken(ctx)
	if err != nil {
		return "", err
	}
	apiURL := "https://www.googleapis.com/drive/v3/files/" +
		url.PathEscape(fileID) + "?fields=webContentLink"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("drive API: HTTP %d: %s", resp.StatusCode, b)
	}
	var body struct {
		WebContentLink string `json:"webContentLink"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", err
	}
	return body.WebContentLink, nil
}

// loadGoogleServiceAccount reads service account credentials from creds and
// returns an access-token factory for scope, or nil if unconfigured.
func loadGoogleServiceAccount(creds Credentials, scope string) func(ctx context.Context) (string, error) {
	var saJSON []byte
	if inline := creds["GOOGLE_SERVICE_ACCOUNT_JSON"]; inline != "" {
		saJSON = []byte(inline)
	} else if path := creds["GOOGLE_SERVICE_ACCOUNT_FILE"]; path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		saJSON = b
	}
	if saJSON == nil {
		return nil
	}
	// Parse the service account to get the token endpoint and client_email.
	var sa struct {
		ClientEmail string `json:"client_email"`
		TokenURI    string `json:"token_uri"`
		PrivateKey  string `json:"private_key"`
	}
	if err := json.Unmarshal(saJSON, &sa); err != nil || sa.TokenURI == "" {
		return nil
	}
	// Return a simple two-legged OAuth2 token fetcher using the service
	// account's private key. For simplicity we use the Google token endpoint
	// directly with a JWT assertion (RFC 7523).
	return func(ctx context.Context) (string, error) {
		return googleServiceAccountToken(ctx, sa.ClientEmail, sa.PrivateKey, sa.TokenURI, scope)
	}
}

// googleServiceAccountToken obtains a Google OAuth2 access token using
// a service account JWT assertion. The JWT is RS256-signed with the
// private key. This is the standard two-legged server-to-server flow.
func googleServiceAccountToken(ctx context.Context, email, privateKeyPEM, tokenURI, scope string) (string, error) {
	jwt, err := buildServiceAccountJWT(email, privateKeyPEM, tokenURI, scope)
	if err != nil {
		return "", fmt.Errorf("google service account: build JWT: %w", err)
	}
	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {jwt},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI,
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
		return "", fmt.Errorf("google token endpoint: %s", tok.Error)
	}
	return tok.AccessToken, nil
}
