package storage

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// BackblazeStorage backs files with a Backblaze B2 bucket through B2's
// S3-compatible API. Bytes never transit the codegen server: the client
// PUTs to a presigned URL and GETs from another, both signed here with
// the server's B2 credentials.
//
// **invariant:** credentials come from the process environment
// (B2_KEY_ID / B2_APP_KEY), never from the DSL @storage config — the
// schema is checked into git, the secrets are not.
type BackblazeStorage struct {
	bucket  string
	client  *s3.Client
	presign *s3.PresignClient
	// keyPrefix is prepended (as "<prefix>/") to every object key. Set
	// it to match a B2 application key that carries a namePrefix
	// restriction, or to namespace garnish's objects inside a shared
	// bucket. Empty = keys land at the bucket root.
	keyPrefix string
	// signContentLength opts into signing Content-Length on presigned
	// PUTs. Off for B2 (which rejects it); a real-S3 adapter can flip it
	// on via @storage(..., sign_content_length=true).
	signContentLength bool
}

const backblazeAdapterName = "backblaze"

func init() {
	Register(backblazeAdapterName, newBackblazeStorage)
}

// newBackblazeStorage is the Adapter factory. config keys (from the DSL
// @storage(backblaze, ...) directive):
//
//   - bucket   (required) the B2 bucket name, e.g. "garnish"
//   - region   (required) the B2 region, e.g. "us-east-005"
//   - endpoint (optional) override; defaults to
//     "https://s3.<region>.backblazeb2.com"
//   - path_style (optional) "true" forces path-style addressing
//     (https://<endpoint>/<bucket>/<key>) instead of virtual-hosted
//     (https://<bucket>.<endpoint>/<key>). Default virtual-hosted,
//     which B2's wildcard cert covers.
//
// Credentials are creds["B2_KEY_ID"] and creds["B2_APP_KEY"].
func newBackblazeStorage(config map[string]string, creds Credentials) (Storage, error) {
	bucket, region, endpoint, err := resolveBackblazeConfig(config)
	if err != nil {
		return nil, err
	}
	keyID := creds["B2_KEY_ID"]
	appKey := creds["B2_APP_KEY"]
	if keyID == "" || appKey == "" {
		return nil, fmt.Errorf("backblaze storage: B2_KEY_ID and B2_APP_KEY must be set in the secrets file")
	}

	client := s3.New(s3.Options{
		Region:             region,
		BaseEndpoint:       aws.String(endpoint),
		Credentials:        credentials.NewStaticCredentialsProvider(keyID, appKey, ""),
		UsePathStyle:       config["path_style"] == "true",
		EndpointResolverV2: newVirtualHostResolver(),
	})
	return &BackblazeStorage{
		bucket:            bucket,
		client:            client,
		presign:           s3.NewPresignClient(client),
		keyPrefix:         strings.Trim(config["prefix"], "/"),
		signContentLength: config["sign_content_length"] == "true",
	}, nil
}

var (
	backblazeOverrideMu sync.RWMutex
	backblazeBucket     string
	backblazeRegion     string
)

// SetBackblazeOverride installs the deployment's bucket and region (the
// B2_BUCKET and B2_REGION ini keys). When set, they replace the bucket and
// region of every @storage(backblaze, ...) adapter, whatever the schema
// says; an empty value leaves the schema's. The server calls it once at
// startup, before the engine opens its storages.
func SetBackblazeOverride(bucket, region string) {
	backblazeOverrideMu.Lock()
	defer backblazeOverrideMu.Unlock()
	backblazeBucket, backblazeRegion = bucket, region
}

// resolveBackblazeConfig is the bucket, region and endpoint an adapter uses:
// the schema's config, with the deployment override applied. An overridden
// region derives its own endpoint, because a schema endpoint belongs to the
// schema's region.
func resolveBackblazeConfig(config map[string]string) (bucket, region, endpoint string, err error) {
	backblazeOverrideMu.RLock()
	ob, or := backblazeBucket, backblazeRegion
	backblazeOverrideMu.RUnlock()

	bucket, region, endpoint = config["bucket"], config["region"], config["endpoint"]
	if ob != "" {
		bucket = ob
	}
	if or != "" {
		region = or
		endpoint = ""
	}
	if bucket == "" {
		return "", "", "", fmt.Errorf("backblaze storage: 'bucket' config key is required")
	}
	if region == "" {
		return "", "", "", fmt.Errorf("backblaze storage: 'region' config key is required")
	}
	if endpoint == "" {
		endpoint = "https://s3." + region + ".backblazeb2.com"
	}
	return bucket, region, endpoint, nil
}

// fullKey prepends the configured prefix (if any) to an engine-supplied
// object key. Applied uniformly across upload / download / stat / delete
// so the prefixed name is the single addressable identity.
func (b *BackblazeStorage) fullKey(key string) string {
	if b.keyPrefix == "" {
		return key
	}
	return b.keyPrefix + "/" + key
}

// PresignedUpload signs a PUT URL. ContentType (when the file block
// declared @mimetypes) and ContentLength (the client-declared size) are
// signed so B2 rejects a non-matching upload before the bytes land —
// the client must echo both headers. confirmUpload's HeadObject is the
// belt-and-suspenders second check.
func (b *BackblazeStorage) PresignedUpload(ctx context.Context, key string, opt UploadOptions) (PresignedURL, error) {
	ttl := opt.TTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	in := &s3.PutObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(b.fullKey(key)),
	}
	if opt.MimeType != "" {
		in.ContentType = aws.String(opt.MimeType)
	}
	// Content-Length is deliberately NOT signed by default. B2's
	// S3-compatible presigned-PUT validation rejects a signed
	// content-length with a misleading "InvalidAccessKeyId: Malformed
	// Access Key Id" error. Size enforcement lives in confirmUpload's
	// HeadObject instead. Set sign_content_length=true on @storage only
	// for a backend (real AWS S3) that handles it.
	if b.signContentLength && opt.ExpectedSize > 0 {
		in.ContentLength = aws.Int64(opt.ExpectedSize)
	}
	req, err := b.presign.PresignPutObject(ctx, in, s3.WithPresignExpires(ttl))
	if err != nil {
		return PresignedURL{}, fmt.Errorf("backblaze presign put: %w", err)
	}
	return PresignedURL{
		URL:     req.URL,
		Headers: flattenHeaders(req.SignedHeader),
		Method:  req.Method,
		Expires: time.Now().Add(ttl),
	}, nil
}

// PresignedDownload signs a GET URL.
func (b *BackblazeStorage) PresignedDownload(ctx context.Context, key string, ttl time.Duration) (PresignedURL, error) {
	if ttl <= 0 {
		ttl = time.Hour
	}
	req, err := b.presign.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(b.fullKey(key)),
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return PresignedURL{}, fmt.Errorf("backblaze presign get: %w", err)
	}
	return PresignedURL{
		URL:     req.URL,
		Headers: flattenHeaders(req.SignedHeader),
		Method:  req.Method,
		Expires: time.Now().Add(ttl),
	}, nil
}

// Stat HEADs the object to recover its size and ETag — confirmUpload
// asserts the size matches the row's declared size_bytes.
func (b *BackblazeStorage) Stat(ctx context.Context, key string) (int64, string, error) {
	out, err := b.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(b.fullKey(key)),
	})
	if err != nil {
		return 0, "", err
	}
	var size int64
	if out.ContentLength != nil {
		size = *out.ContentLength
	}
	etag := ""
	if out.ETag != nil {
		etag = strings.Trim(*out.ETag, `"`)
	}
	return size, etag, nil
}

// DeletePermanently removes every stored version of the object, including
// delete markers, so its bytes stop being billed. Requires the application
// key to list and delete object versions. See s3PermanentDelete.
func (b *BackblazeStorage) DeletePermanently(ctx context.Context, key string) error {
	return s3PermanentDelete(ctx, b.client, b.bucket, key, b.fullKey(key))
}

// Delete removes the object. On a versioned bucket this writes a delete
// marker (the object becomes invisible), which is the right behaviour
// for the orphan-row GC — the bytes stop counting against listings, and
// the bucket's lifecycle rules reclaim old versions.
func (b *BackblazeStorage) Delete(ctx context.Context, key string) error {
	_, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(b.fullKey(key)),
	})
	return err
}

// flattenHeaders collapses a signed-header multimap into the single-
// value map PresignedURL carries. SigV4 never signs a header more than
// once, so taking the first value is lossless.
func flattenHeaders(h http.Header) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string]string, len(h))
	for k, vs := range h {
		if len(vs) > 0 {
			out[k] = vs[0]
		}
	}
	return out
}
