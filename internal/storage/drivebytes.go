package storage

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DriveBytesStorage is the byte-storage Google Drive backend, selected by
// `@storage(drive, mode=bytes)`. Unlike the reference Drive adapter (the
// PICKER flow, where the client attaches one of its own files), omni owns
// every byte here: files live in one service-account-owned Drive folder,
// created/read/deleted through the Drive v3 API. To the caller it behaves
// like B2 — presigned uploads, verified confirms, real deletes.
//
// Drive assigns file IDs at creation time, but the engine mints storage
// keys before the row exists — so this adapter implements KeyMinter:
// MintKey creates the (empty) Drive file and opens a resumable-upload
// session for it, returning the Drive file ID as the canonical
// storage_key. Abandoned placeholders are trashed by the orphan GC
// through the regular Delete path.
//
// Downloads are federated: PresignedDownload mints an HMAC-signed URL to
// the omni route this adapter serves (ServeMount, mounted behind omni
// auth like /files/), which attaches the service-account token
// server-side and streams the bytes. The browser never sees a Google
// token and the client needs no Google login. Download bytes transit
// omni — unlike B2 presigned GETs — which is the documented cost of
// federation; uploads stay direct via resumable session URIs.
//
// **invariant:** GOOGLE_SERVICE_ACCOUNT_JSON (inline) or
// GOOGLE_SERVICE_ACCOUNT_FILE (path) with the full Drive scope is
// required — construction fails loudly without it. Credentials never
// come from the DSL @storage config.
type DriveBytesStorage struct {
	folder     string // Drive folder ID owning omni's files
	baseURL    string // federated download base, e.g. http://host:8080/_drive
	secret     []byte // HMAC secret for federated URLs
	apiBase    string // Drive v3 base; override for tests
	uploadBase string // resumable-upload base; override for tests
	tokens     *saTokenCache
	client     *http.Client
}

// driveBytesScope is the full Drive scope: byte mode reads, writes, and
// trashes files, so readonly is not enough.
const driveBytesScope = "https://www.googleapis.com/auth/drive"

// newDriveBytesStorage is the Adapter factory behind mode=bytes. config keys:
//
//   - folder    (required) Drive folder ID omni's files live in
//   - base_url  (optional) federated download base; default
//     "http://localhost:8080/_drive"
//   - secret    (optional) HMAC secret; default creds["DRIVE_BYTES_SECRET"],
//     else a per-process random (restarts invalidate outstanding URLs)
//   - api_base / upload_base (optional) endpoint overrides for tests
func newDriveBytesStorage(config map[string]string, creds Credentials) (Storage, error) {
	folder := strings.TrimSpace(config["folder"])
	if folder == "" {
		return nil, fmt.Errorf("drive bytes storage: 'folder' config key (a Drive folder ID) is required")
	}
	base := strings.TrimRight(config["base_url"], "/")
	if base == "" {
		base = "http://localhost:8080/_drive"
	}
	var secret []byte
	if s := config["secret"]; s != "" {
		secret = []byte(s)
	} else if s := creds["DRIVE_BYTES_SECRET"]; s != "" {
		secret = []byte(s)
	} else {
		secret = randomSecret()
	}
	fetch := loadGoogleServiceAccount(creds, driveBytesScope)
	if fetch == nil {
		return nil, fmt.Errorf("drive bytes storage: GOOGLE_SERVICE_ACCOUNT_JSON or GOOGLE_SERVICE_ACCOUNT_FILE must be set in the secrets file")
	}
	apiBase := strings.TrimRight(config["api_base"], "/")
	if apiBase == "" {
		apiBase = "https://www.googleapis.com"
	}
	uploadBase := strings.TrimRight(config["upload_base"], "/")
	if uploadBase == "" {
		uploadBase = "https://www.googleapis.com"
	}
	return &DriveBytesStorage{
		folder:     folder,
		baseURL:    base,
		secret:     secret,
		apiBase:    apiBase,
		uploadBase: uploadBase,
		tokens:     &saTokenCache{fetch: fetch},
		client:     http.DefaultClient,
	}, nil
}

// MintKey creates the empty Drive file and opens a resumable-upload
// session for it. The returned key is the Drive file ID — the single
// addressable identity for Stat/Download/Delete.
func (d *DriveBytesStorage) MintKey(ctx context.Context, opt UploadOptions) (string, PresignedURL, error) {
	ttl := opt.TTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	tok, err := d.tokens.Token(ctx)
	if err != nil {
		return "", PresignedURL{}, fmt.Errorf("drive mint: token: %w", err)
	}
	name := opt.FileName
	if name == "" {
		name = "file"
	}
	meta := map[string]any{"name": name, "parents": []string{d.folder}}
	if opt.MimeType != "" {
		meta["mimeType"] = opt.MimeType
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := d.doJSON(ctx, http.MethodPost, d.apiBase+"/drive/v3/files?fields=id",
		tok, meta, &created); err != nil {
		return "", PresignedURL{}, fmt.Errorf("drive mint: create: %w", err)
	}
	if created.ID == "" {
		return "", PresignedURL{}, fmt.Errorf("drive mint: create returned no id")
	}
	// Open the resumable session against the new file ID. The client
	// PUTs raw bytes to the session URI; omni is not in that path.
	contentType := opt.MimeType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.uploadBase+"/upload/drive/v3/files/"+url.PathEscape(created.ID)+"?uploadType=resumable", nil)
	if err != nil {
		return "", PresignedURL{}, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	req.Header.Set("X-Upload-Content-Type", contentType)
	if opt.ExpectedSize > 0 {
		req.Header.Set("X-Upload-Content-Length", strconv.FormatInt(opt.ExpectedSize, 10))
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return "", PresignedURL{}, fmt.Errorf("drive mint: session: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", PresignedURL{}, fmt.Errorf("drive mint: session: HTTP %d", resp.StatusCode)
	}
	session := resp.Header.Get("Location")
	if session == "" {
		return "", PresignedURL{}, fmt.Errorf("drive mint: session returned no Location")
	}
	return created.ID, PresignedURL{
		URL:     session,
		Headers: map[string]string{"Content-Type": contentType},
		Method:  http.MethodPut,
		Expires: time.Now().Add(ttl),
	}, nil
}

// PresignedUpload is not the entry point for this adapter — the engine
// calls MintKey (see KeyMinter) because Drive assigns IDs at creation.
// It exists only to satisfy Storage.
func (d *DriveBytesStorage) PresignedUpload(_ context.Context, _ string, _ UploadOptions) (PresignedURL, error) {
	return PresignedURL{}, fmt.Errorf("drive bytes storage: engine must use MintKey (Drive assigns file IDs at creation)")
}

// PresignedDownload mints a federated URL: the client GETs it from omni
// (behind omni auth), and the serve handler attaches the service-account
// token server-side. Short-lived and HMAC-bound to the file ID.
func (d *DriveBytesStorage) PresignedDownload(_ context.Context, key string, ttl time.Duration) (PresignedURL, error) {
	if ttl <= 0 {
		ttl = time.Hour
	}
	exp := time.Now().Add(ttl).UTC()
	q := url.Values{}
	q.Set("op", "get")
	q.Set("exp", strconv.FormatInt(exp.Unix(), 10))
	q.Set("sig", d.sign(key, q))
	return PresignedURL{
		URL:     d.baseURL + "/" + url.PathEscape(key) + "?" + q.Encode(),
		Method:  http.MethodGet,
		Expires: exp,
	}, nil
}

// Stat returns the file's size + md5 — confirmUpload asserts the size
// matches the row's declared size_bytes. Errors propagate (hard
// verification: this adapter controls the bytes).
func (d *DriveBytesStorage) Stat(ctx context.Context, key string) (int64, string, error) {
	tok, err := d.tokens.Token(ctx)
	if err != nil {
		return 0, "", fmt.Errorf("drive stat: token: %w", err)
	}
	var body struct {
		Size        string `json:"size"`
		MD5Checksum string `json:"md5Checksum"`
	}
	if err := d.doJSON(ctx, http.MethodGet,
		d.apiBase+"/drive/v3/files/"+url.PathEscape(key)+"?fields=size,md5Checksum",
		tok, nil, &body); err != nil {
		return 0, "", fmt.Errorf("drive stat: %w", err)
	}
	var size int64
	fmt.Sscanf(body.Size, "%d", &size)
	return size, body.MD5Checksum, nil
}

// Delete trashes the file (the decided semantics: reversible for 30 days
// via Drive trash; backend lifecycle is not omni's to manage).
func (d *DriveBytesStorage) Delete(ctx context.Context, key string) error {
	tok, err := d.tokens.Token(ctx)
	if err != nil {
		return fmt.Errorf("drive delete: token: %w", err)
	}
	if err := d.doJSON(ctx, http.MethodPatch,
		d.apiBase+"/drive/v3/files/"+url.PathEscape(key),
		tok, map[string]any{"trashed": true}, nil); err != nil {
		return fmt.Errorf("drive delete: %w", err)
	}
	return nil
}

// ServeMount returns the URL path prefix federated download URLs are
// signed against, plus the handler serving them. Mount BEHIND omni auth
// (unlike the local adapter, which self-verifies outside it): the
// service-account token is server-held, so every download must pass the
// caller's omni identity first.
func (d *DriveBytesStorage) ServeMount() (string, http.Handler) {
	return urlPath(d.baseURL), d
}

// ServeHTTP verifies the HMAC + expiry, then streams the Drive bytes
// with the service-account token attached server-side.
func (d *DriveBytesStorage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, urlPath(d.baseURL))
	key, _ = url.PathUnescape(strings.TrimPrefix(key, "/"))
	q := r.URL.Query()
	expectedSig := q.Get("sig")
	q.Del("sig")
	if !hmac.Equal([]byte(expectedSig), []byte(d.sign(key, q))) {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	expUnix, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil || time.Unix(expUnix, 0).Before(time.Now()) {
		http.Error(w, "download URL expired", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet || q.Get("op") != "get" {
		http.Error(w, "method must be GET", http.StatusMethodNotAllowed)
		return
	}
	tok, err := d.tokens.Token(r.Context())
	if err != nil {
		http.Error(w, "token: "+err.Error(), http.StatusBadGateway)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet,
		d.apiBase+"/drive/v3/files/"+url.PathEscape(key)+"?alt=media", nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := d.client.Do(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		http.Error(w, "drive: HTTP "+strconv.Itoa(resp.StatusCode), http.StatusBadGateway)
		return
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		w.Header().Set("Content-Length", cl)
	}
	w.WriteHeader(http.StatusOK)
	io.Copy(w, resp.Body)
}

// sign computes the HMAC-SHA256 of "<key>\n<sorted-query>" (sig excluded).
func (d *DriveBytesStorage) sign(key string, query url.Values) string {
	mac := hmac.New(sha256.New, d.secret)
	mac.Write([]byte(key))
	mac.Write([]byte{'\n'})
	mac.Write([]byte(query.Encode()))
	return hex.EncodeToString(mac.Sum(nil))
}

// doJSON performs one authenticated Drive JSON call: optional request
// body, optional response decode. Non-2xx is an error carrying the body.
func (d *DriveBytesStorage) doJSON(ctx context.Context, method, rawURL, tok string, reqBody, respBody any) error {
	var rdr io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if respBody != nil {
		return json.NewDecoder(resp.Body).Decode(respBody)
	}
	io.Copy(io.Discard, resp.Body)
	return nil
}

// saTokenCache holds one service-account access token until shortly
// before its expiry, so Stat/Download/Delete storms don't mint a token
// per call.
type saTokenCache struct {
	fetch func(ctx context.Context) (string, error)
	mu    sync.Mutex
	tok   string
	exp   time.Time
}

func (c *saTokenCache) Token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tok != "" && time.Now().Before(c.exp) {
		return c.tok, nil
	}
	tok, err := c.fetch(ctx)
	if err != nil {
		return "", err
	}
	c.tok, c.exp = tok, time.Now().Add(50*time.Minute)
	return tok, nil
}
