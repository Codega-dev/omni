package storage

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"example.com/omni/platform"
)

// LocalStorage backs files with the developer's filesystem. Files live
// under <root>/<key>; presigned URLs are HMAC-signed query parameters
// that a small HTTP handler in this package verifies and serves.
//
// **invariant:** the secret used to sign URLs is process-local; a
// presigned URL minted on one process is rejected by any other
// process. That's intentional — restarting the dev server invalidates
// outstanding presigns, which is the right behaviour for a dev tool.
type LocalStorage struct {
	root    string
	baseURL string
	secret  []byte
	mu      sync.Mutex
}

const localAdapterName = "local"

func init() {
	Register(localAdapterName, func(config map[string]string, _ Credentials) (Storage, error) {
		return newLocalStorage(config)
	})
}

// newLocalStorage is the Adapter factory. config keys:
//   - root: directory where bytes land (required for production-ish
//     dev; defaults to a per-OS user data dir).
//   - base_url: the URL the serve handler is mounted at, e.g.
//     "http://localhost:8080/_local". Default: same shape on
//     localhost:8080.
//   - secret: HMAC secret. Default: a per-process random.
func newLocalStorage(config map[string]string) (Storage, error) {
	root := config["root"]
	if root == "" {
		dir, err := defaultRoot()
		if err != nil {
			return nil, fmt.Errorf("local storage: pick root: %w", err)
		}
		root = dir
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("local storage: mkdir %s: %w", root, err)
	}
	base := config["base_url"]
	if base == "" {
		base = "http://localhost:8080/_local"
	}
	secret := []byte(config["secret"])
	if len(secret) == 0 {
		secret = randomSecret()
	}
	return &LocalStorage{root: root, baseURL: strings.TrimRight(base, "/"), secret: secret}, nil
}

// PresignedUpload builds a PUT URL with HMAC-signed expiry and the
// allowed MIME / max-size constraints. The serve handler verifies the
// signature and enforces the constraints before writing.
func (s *LocalStorage) PresignedUpload(_ context.Context, key string, opt UploadOptions) (PresignedURL, error) {
	ttl := opt.TTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	exp := time.Now().Add(ttl).UTC()
	q := url.Values{}
	q.Set("op", "put")
	q.Set("exp", strconv.FormatInt(exp.Unix(), 10))
	if opt.MimeType != "" {
		q.Set("mime", opt.MimeType)
	}
	// The declared size is the tighter ceiling, as S3 signs it; an upload
	// shorter than declared is confirmUpload's to refuse.
	limit := opt.MaxSizeBytes
	if opt.ExpectedSize > 0 && (limit <= 0 || opt.ExpectedSize < limit) {
		limit = opt.ExpectedSize
	}
	if limit > 0 {
		q.Set("max", strconv.FormatInt(limit, 10))
	}
	q.Set("sig", s.sign(key, q))
	headers := map[string]string{}
	if opt.MimeType != "" {
		headers["Content-Type"] = opt.MimeType
	}
	return PresignedURL{
		URL:     s.baseURL + "/" + key + "?" + q.Encode(),
		Headers: headers,
		Method:  http.MethodPut,
		Expires: exp,
	}, nil
}

// PresignedDownload mints a GET URL with the same HMAC scheme as
// PresignedUpload.
func (s *LocalStorage) PresignedDownload(_ context.Context, key string, ttl time.Duration) (PresignedURL, error) {
	if ttl <= 0 {
		ttl = time.Hour
	}
	exp := time.Now().Add(ttl).UTC()
	q := url.Values{}
	q.Set("op", "get")
	q.Set("exp", strconv.FormatInt(exp.Unix(), 10))
	q.Set("sig", s.sign(key, q))
	return PresignedURL{
		URL:     s.baseURL + "/" + key + "?" + q.Encode(),
		Method:  http.MethodGet,
		Expires: exp,
	}, nil
}

// Stat returns the file's size + a content-hash etag (sha256 hex,
// truncated).
func (s *LocalStorage) Stat(_ context.Context, key string) (int64, string, error) {
	full := filepath.Join(s.root, filepath.FromSlash(key))
	st, err := os.Stat(full)
	if err != nil {
		return 0, "", err
	}
	f, err := os.Open(full)
	if err != nil {
		return st.Size(), "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return st.Size(), "", err
	}
	return st.Size(), hex.EncodeToString(h.Sum(nil))[:32], nil
}

// Delete removes the file. Missing files are not an error — the
// orphan-row collector calls Delete unconditionally and shouldn't fail
// when the file never made it.
func (s *LocalStorage) Delete(_ context.Context, key string) error {
	full := filepath.Join(s.root, filepath.FromSlash(key))
	err := os.Remove(full)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ServeMount returns the URL path prefix this LocalStorage signs its
// presigned URLs against, plus the handler that serves them. cmd/server
// mounts the handler at the prefix (with a trailing slash) so that the
// presigned local URLs resolve. The prefix is the path component of
// base_url — e.g. base_url "http://localhost:8080/_local" → "/_local".
func (s *LocalStorage) ServeMount() (string, http.Handler) {
	return urlPath(s.baseURL), s
}

// ServeHTTP is the HTTP handler the dev server mounts at baseURL.
// Verifies the HMAC signature, enforces expiry / MIME / max-size, then
// serves or writes the file.
func (s *LocalStorage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Strip the leading prefix to recover the key. Caller is expected
	// to mount at the same path that baseURL ends with, so the URL
	// "/_local/<group>/<file>" → key "<group>/<file>".
	key := strings.TrimPrefix(r.URL.Path, urlPath(s.baseURL))
	key = strings.TrimPrefix(key, "/")
	q := r.URL.Query()
	expectedSig := q.Get("sig")
	q.Del("sig")
	if !hmac.Equal([]byte(expectedSig), []byte(s.sign(key, q))) {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	expUnix, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil || time.Unix(expUnix, 0).Before(time.Now()) {
		http.Error(w, "presigned URL expired", http.StatusUnauthorized)
		return
	}
	switch q.Get("op") {
	case "put":
		s.servePut(w, r, key, q)
	case "get":
		s.serveGet(w, r, key)
	default:
		http.Error(w, "unknown op", http.StatusBadRequest)
	}
}

func (s *LocalStorage) servePut(w http.ResponseWriter, r *http.Request, key string, q url.Values) {
	if r.Method != http.MethodPut {
		http.Error(w, "method must be PUT", http.StatusMethodNotAllowed)
		return
	}
	if want := q.Get("mime"); want != "" {
		got := r.Header.Get("Content-Type")
		if !mimeAllowed(got, want) {
			http.Error(w, "content-type rejected", http.StatusBadRequest)
			return
		}
	}
	var max int64
	if v := q.Get("max"); v != "" {
		max, _ = strconv.ParseInt(v, 10, 64)
	}
	full := filepath.Join(s.root, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		http.Error(w, "mkdir: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Written beside the stored file and moved over it when whole: an upload
	// that is refused or breaks off leaves the file that was there.
	part := full + ".part"
	f, err := os.Create(part)
	if err != nil {
		http.Error(w, "create: "+err.Error(), http.StatusInternalServerError)
		return
	}
	body := r.Body
	if max > 0 {
		body = http.MaxBytesReader(w, body, max)
	}
	_, err = io.Copy(f, body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(part, full)
	}
	if err != nil {
		_ = os.Remove(part)
		http.Error(w, "write: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *LocalStorage) serveGet(w http.ResponseWriter, r *http.Request, key string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method must be GET", http.StatusMethodNotAllowed)
		return
	}
	// These bytes are somebody's upload served from omni's own origin, which a
	// real backend never does: nothing in them may run as script there.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "script-src 'none'")
	full := filepath.Join(s.root, filepath.FromSlash(key))
	http.ServeFile(w, r, full)
}

// sign computes the HMAC-SHA256 of the canonical signing string:
// "<key>\n<sorted-query>". query must not contain the "sig" parameter.
func (s *LocalStorage) sign(key string, query url.Values) string {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte(key))
	mac.Write([]byte{'\n'})
	mac.Write([]byte(query.Encode()))
	return hex.EncodeToString(mac.Sum(nil))
}

// mimeAllowed matches got against want where want may carry a "*"
// subtype ("image/*"). Used to verify a PUT's Content-Type against
// the @mimetypes directive.
func mimeAllowed(got, want string) bool {
	if got == want {
		return true
	}
	if strings.HasSuffix(want, "/*") {
		prefix := want[:len(want)-1]
		return strings.HasPrefix(got, prefix)
	}
	return false
}

// urlPath returns the path component of a URL, robust against missing
// schemes (callers may have stripped them).
func urlPath(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return s
	}
	return u.Path
}

// defaultRoot picks a user-data directory for dev storage when the
// caller didn't supply one. On Windows this is %LOCALAPPDATA%/garnish;
// on Unix it's ~/.garnish/files.
func defaultRoot() (string, error) {
	if runtime.GOOS == "windows" {
		dir, err := platform.UserCacheDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(dir, "garnish", "files"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".garnish", "files"), nil
}

// randomSecret picks 32 bytes of cryptographic entropy for HMAC
// signing. Reset on every process start so old presigns die with the
// previous server.
func randomSecret() []byte {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		// Should never happen on a sane OS, but fall back to a
		// process-derived seed rather than crashing dev tooling.
		seed := fmt.Sprintf("%d-%d", time.Now().UnixNano(), os.Getpid())
		mac := hmac.New(sha256.New, []byte(seed))
		mac.Write([]byte("randomSecret"))
		return mac.Sum(nil)[:32]
	}
	return b
}
