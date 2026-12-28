// Package storage is the file-byte storage abstraction for the codegen
// engine's `file` DSL blocks. One Storage implementation backs each
// declared @storage adapter — `local` (filesystem, dev), `backblaze`
// (B2 via the S3-compatible API), and future S3 / GCS impls.
//
// The engine never streams bytes through itself: requestUpload returns a
// presigned PUT URL the client uses directly against the backend; downloads
// follow the same pattern. The server's job is just metadata, auth, and
// presigning.
//
// **invariant:** every Storage implementation honours UploadOptions.
// MaxSizeBytes and MimeType inside the presigned URL itself, so the
// backend rejects a non-conforming PUT before the bytes land — the
// server can't be the only enforcement layer because it never sees the
// upload.
package storage

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Storage is the file-byte persistence port.
type Storage interface {
	// PresignedUpload returns a URL the client PUTs raw bytes to. The
	// URL embeds size and MIME constraints that the storage backend
	// enforces server-side.
	PresignedUpload(ctx context.Context, key string, opt UploadOptions) (PresignedURL, error)

	// PresignedDownload returns a short-TTL URL the client GETs to
	// stream bytes. ttl is the presigned URL's validity window.
	PresignedDownload(ctx context.Context, key string, ttl time.Duration) (PresignedURL, error)

	// Stat returns size and etag for confirmUpload validation —
	// confirmUpload asserts the uploaded bytes match what
	// requestUpload reserved.
	Stat(ctx context.Context, key string) (size int64, etag string, err error)

	// Delete removes the object. Called when a file row is deleted
	// and by the orphan-row garbage collector.
	Delete(ctx context.Context, key string) error
}

// UploadOptions configures one presigned upload.
type UploadOptions struct {
	// MimeType is the expected Content-Type the client must send.
	// Empty means "no MIME restriction" (rare; only when the file
	// block declared no @mimetypes directive).
	MimeType string

	// MaxSizeBytes is the upper bound on the PUT body length. Adapters
	// that can express a size *ceiling* (e.g. a POST policy) use this.
	// S3-style presigned PUTs can't express a ceiling, only an exact
	// length — those adapters use ExpectedSize instead and fall back to
	// confirmUpload's HeadObject for enforcement. Zero means "no limit".
	MaxSizeBytes int64

	// ExpectedSize is the exact byte length the client declared in
	// requestUpload. S3-compatible adapters sign Content-Length to this
	// value so an upload of any other size is rejected at the door
	// (before the bytes — and the storage bill — land). Zero means the
	// caller didn't declare a size; the adapter skips length signing.
	ExpectedSize int64

	// TTL is the presigned URL's validity window. Default ~1 hour.
	TTL time.Duration

	// FileName is the human filename (e.g. "report.pdf"). Adapters that
	// create backend-side objects at presign time (Drive) use it as the
	// display name; key-addressed backends (B2, S3, local) ignore it.
	FileName string
}

// PresignedURL is the wire shape a resolver returns to the client.
type PresignedURL struct {
	URL string

	// Headers are required headers the client must send on the PUT/GET.
	// Backblaze-specific examples: x-bz-content-sha1, x-bz-info-*.
	Headers map[string]string

	// FormParams carries form-body fields for POST-based adapters (Cloudinary)
	// and picker configuration for reference adapters (Drive, OneDrive, Dropbox).
	// Non-nil only when Method is "POST" or "PICKER".
	FormParams map[string]string

	// Method is "PUT" for S3-style upload, "POST" for form-based upload
	// (Cloudinary), "GET" for download, or "PICKER" for reference adapters
	// where the client opens a native file picker instead of uploading bytes.
	Method string

	// Expires is when the URL stops working.
	Expires time.Time
}

// ReferenceStorage is an optional interface implemented by storage adapters
// that store external file references (Google Drive, OneDrive, Dropbox) rather
// than controlling the bytes themselves. The engine uses this to skip byte-level
// size verification in confirmUpload and to allow an externalKey to be provided.
type ReferenceStorage interface {
	Storage
	IsReference() bool
}

// KeyMinter is an optional interface for byte-storage adapters whose
// backend assigns object IDs at creation time (Google Drive). The engine
// mints storage keys before the row exists, which such backends cannot
// address — so instead of PresignedUpload, the engine calls MintKey: the
// adapter creates the (empty) backend object, starts the upload session,
// and returns the canonical key alongside the presigned upload.
type KeyMinter interface {
	Storage
	MintKey(ctx context.Context, opt UploadOptions) (key string, upload PresignedURL, err error)
}

// PermanentDeleter is an optional interface for storage backends that can
// remove every stored version of an object, not just hide it. Delete on a
// versioned bucket writes a delete marker and leaves the bytes stored (and
// billed) until lifecycle rules reclaim them; DeletePermanently removes
// each version and delete marker by its version id, so the bytes are gone.
// Backends without versions (local, reference backends) do not implement it.
type PermanentDeleter interface {
	Storage
	DeletePermanently(ctx context.Context, key string) error
}

// DeletePermanently removes key from st, using the backend's
// DeletePermanently when it has one and falling back to Delete otherwise.
// A backend without permanent deletion still removes the object as far as
// its Delete goes (for local storage, that is the bytes themselves).
func DeletePermanently(ctx context.Context, st Storage, key string) error {
	if pd, ok := st.(PermanentDeleter); ok {
		return pd.DeletePermanently(ctx, key)
	}
	return st.Delete(ctx, key)
}

// Credentials is the secrets the storage backends authenticate with, keyed by
// secrets-file name (B2_KEY_ID, AWS_ACCESS_KEY_ID, ...). The server fills it
// from its secrets file; an adapter reads only the names it documents, and
// nothing here ever comes from the process environment.
type Credentials map[string]string

// Adapter is the factory signature every storage backend registers. creds is
// the only place an adapter gets a secret from.
type Adapter func(config map[string]string, creds Credentials) (Storage, error)

var (
	adaptersMu sync.RWMutex
	adapters   = map[string]Adapter{}
)

// Register installs a new adapter by name. Called from each adapter's
// init() so the engine can look the adapter up by the name the DSL
// uses in @storage(name, ...).
func Register(name string, factory Adapter) {
	adaptersMu.Lock()
	defer adaptersMu.Unlock()
	if _, dup := adapters[name]; dup {
		panic("storage: duplicate adapter " + name)
	}
	adapters[name] = factory
}

var (
	credsMu sync.RWMutex
	creds   Credentials
)

// SetCredentials installs the credentials Open hands every adapter. The
// server calls it once at startup with the secrets it loaded from its
// secrets file, before the engine builds its file storages; code that can
// pass credentials explicitly uses OpenWith instead.
func SetCredentials(c Credentials) {
	credsMu.Lock()
	defer credsMu.Unlock()
	creds = c
}

// Open constructs a Storage by adapter name with the credentials installed by
// SetCredentials. config is the key=value map the DSL parser extracted from
// @storage(adapter, key=val, ...). Unknown adapter returns an error suitable
// for surfacing at server startup.
func Open(name string, config map[string]string) (Storage, error) {
	credsMu.RLock()
	c := creds
	credsMu.RUnlock()
	return OpenWith(name, config, c)
}

// OpenWith is Open with explicit credentials.
func OpenWith(name string, config map[string]string, c Credentials) (Storage, error) {
	adaptersMu.RLock()
	factory, ok := adapters[name]
	adaptersMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("storage: unknown adapter %q (available: %v)", name, AdapterNames())
	}
	return factory(config, c)
}

// AdapterNames lists every registered adapter. Used in error messages
// and (eventually) in the schema's documentation.
func AdapterNames() []string {
	adaptersMu.RLock()
	defer adaptersMu.RUnlock()
	out := make([]string, 0, len(adapters))
	for name := range adapters {
		out = append(out, name)
	}
	return out
}
