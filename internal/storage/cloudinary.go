package storage

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// CloudinaryStorage backs files with Cloudinary. Unlike S3-compatible
// stores, Cloudinary uses a signed multipart POST rather than a presigned
// PUT — the client sends a form with api_key, timestamp, signature, and
// the file bytes directly to Cloudinary's upload API. Bytes never transit
// the server.
//
// **invariant:** CLOUDINARY_API_KEY and CLOUDINARY_API_SECRET are read
// from the environment; they are never stored in the DSL @storage config.
type CloudinaryStorage struct {
	cloudName    string
	resourceType string // "image", "video", "raw", or "auto"
	folder       string // optional key prefix
	delivery     string // "public" or "authenticated"
	apiKey       string
	apiSecret    string
}

const cloudinaryAdapterName = "cloudinary"

func init() {
	Register(cloudinaryAdapterName, newCloudinaryStorage)
}

// newCloudinaryStorage is the Adapter factory. config keys:
//
//   - cloud_name     (required) Cloudinary cloud name
//   - resource_type  (optional) "image", "video", "raw", or "auto" (default)
//   - folder         (optional) folder prefix prepended to the storage key
//   - delivery       (optional) "public" (default) or "authenticated"
//     (authenticated = signed download URL with expiry)
//
// Credentials are creds["CLOUDINARY_API_KEY"] and creds["CLOUDINARY_API_SECRET"].
func newCloudinaryStorage(config map[string]string, creds Credentials) (Storage, error) {
	cloudName := config["cloud_name"]
	if cloudName == "" {
		return nil, fmt.Errorf("cloudinary storage: 'cloud_name' config key is required")
	}
	apiKey := creds["CLOUDINARY_API_KEY"]
	apiSecret := creds["CLOUDINARY_API_SECRET"]
	if apiKey == "" || apiSecret == "" {
		return nil, fmt.Errorf("cloudinary storage: CLOUDINARY_API_KEY and CLOUDINARY_API_SECRET must be set in the secrets file")
	}
	rt := config["resource_type"]
	if rt == "" {
		rt = "auto"
	}
	delivery := config["delivery"]
	if delivery == "" {
		delivery = "public"
	}
	return &CloudinaryStorage{
		cloudName:    cloudName,
		resourceType: rt,
		folder:       strings.Trim(config["folder"], "/"),
		delivery:     delivery,
		apiKey:       apiKey,
		apiSecret:    apiSecret,
	}, nil
}

func (c *CloudinaryStorage) publicID(key string) string {
	if c.folder == "" {
		return key
	}
	return c.folder + "/" + key
}

// PresignedUpload returns a signed POST form for Cloudinary's upload API.
// The client assembles multipart/form-data with the returned FormParams
// (api_key, timestamp, public_id, signature) plus a "file" field containing
// the raw bytes, then POSTs to the returned URL.
func (c *CloudinaryStorage) PresignedUpload(_ context.Context, key string, opt UploadOptions) (PresignedURL, error) {
	ttl := opt.TTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	pid := c.publicID(key)

	// Cloudinary signature: sort params alphabetically, concat as
	// "key=value&key=value", then append the API secret and SHA-256.
	params := map[string]string{
		"public_id": pid,
		"timestamp": ts,
	}
	sig := cloudinarySign(params, c.apiSecret)

	uploadURL := fmt.Sprintf("https://api.cloudinary.com/v1_1/%s/%s/upload",
		c.cloudName, c.resourceType)

	return PresignedURL{
		URL:    uploadURL,
		Method: "POST",
		FormParams: map[string]string{
			"api_key":   c.apiKey,
			"timestamp": ts,
			"public_id": pid,
			"signature": sig,
		},
		Expires: time.Now().Add(ttl),
	}, nil
}

// PresignedDownload returns the Cloudinary CDN URL for the stored asset.
// For delivery=public this is a plain CDN URL (no expiry). For
// delivery=authenticated it is a signed URL with an expiry timestamp.
func (c *CloudinaryStorage) PresignedDownload(_ context.Context, key string, ttl time.Duration) (PresignedURL, error) {
	if ttl <= 0 {
		ttl = time.Hour
	}
	pid := c.publicID(key)

	if c.delivery == "authenticated" {
		exp := time.Now().Add(ttl).Unix()
		// Authenticated URL: https://res.cloudinary.com/<cloud>/<type>/authenticated/e_<exp>/<public_id>
		// Signature covers the transformation string + public_id + expiry.
		params := map[string]string{
			"public_id": pid,
			"timestamp": strconv.FormatInt(exp, 10),
		}
		sig := cloudinarySign(params, c.apiSecret)
		authURL := fmt.Sprintf(
			"https://res.cloudinary.com/%s/%s/authenticated/e_%d,s--%s--/%s",
			c.cloudName, c.resourceType, exp, sig[:8], url.PathEscape(pid),
		)
		return PresignedURL{
			URL:     authURL,
			Method:  "GET",
			Expires: time.Unix(exp, 0),
		}, nil
	}

	// Public delivery: bare CDN URL, always valid.
	cdnURL := fmt.Sprintf("https://res.cloudinary.com/%s/%s/upload/%s",
		c.cloudName, c.resourceType, url.PathEscape(pid))
	return PresignedURL{
		URL:     cdnURL,
		Method:  "GET",
		Expires: time.Now().Add(ttl),
	}, nil
}

// Stat calls the Cloudinary Admin API to retrieve the asset's byte size
// and version (used as etag). Requires the API secret.
func (c *CloudinaryStorage) Stat(ctx context.Context, key string) (int64, string, error) {
	pid := c.publicID(key)
	apiURL := fmt.Sprintf(
		"https://api.cloudinary.com/v1_1/%s/resources/%s/upload/%s",
		c.cloudName, c.resourceType, url.PathEscape(pid),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return 0, "", fmt.Errorf("cloudinary stat: build request: %w", err)
	}
	req.SetBasicAuth(c.apiKey, c.apiSecret)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("cloudinary stat: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return 0, "", fmt.Errorf("cloudinary stat: HTTP %d: %s", resp.StatusCode, b)
	}
	var body struct {
		Bytes   int64  `json:"bytes"`
		Version int64  `json:"version"`
		ETag    string `json:"etag"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return 0, "", fmt.Errorf("cloudinary stat: decode: %w", err)
	}
	etag := body.ETag
	if etag == "" {
		etag = strconv.FormatInt(body.Version, 10)
	}
	return body.Bytes, etag, nil
}

// Delete removes the asset via the Cloudinary Admin API.
func (c *CloudinaryStorage) Delete(ctx context.Context, key string) error {
	pid := c.publicID(key)
	apiURL := fmt.Sprintf(
		"https://api.cloudinary.com/v1_1/%s/resources/%s/upload",
		c.cloudName, c.resourceType,
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, apiURL, nil)
	if err != nil {
		return fmt.Errorf("cloudinary delete: build request: %w", err)
	}
	req.SetBasicAuth(c.apiKey, c.apiSecret)
	q := req.URL.Query()
	q.Set("public_ids[]", pid)
	req.URL.RawQuery = q.Encode()

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("cloudinary delete: %w", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("cloudinary delete: HTTP %d", resp.StatusCode)
	}
	return nil
}

// cloudinarySign produces the Cloudinary API signature: sort params
// alphabetically, join as "key=value&...", append the API secret, then
// return the hex SHA-256 of the result.
func cloudinarySign(params map[string]string, apiSecret string) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + params[k]
	}
	payload := strings.Join(parts, "&") + apiSecret
	sum := sha256.Sum256([]byte(payload))
	return fmt.Sprintf("%x", sum)
}
