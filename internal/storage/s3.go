package storage

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// S3Storage backs files with any S3-compatible object store: AWS S3,
// Cloudflare R2, Wasabi, MinIO, and others. Bytes never transit the
// server — the client PUTs to a presigned URL signed here with the
// server's credentials.
//
// **invariant:** credentials come from the process environment (env
// var names are configurable via key_id_env / secret_key_env), never
// from the DSL @storage config — the schema is in git, secrets are not.
type S3Storage struct {
	bucket            string
	client            *s3.Client
	presign           *s3.PresignClient
	keyPrefix         string
	signContentLength bool
}

const s3AdapterName = "s3"

func init() {
	Register(s3AdapterName, newS3Storage)
}

// newS3Storage is the Adapter factory. config keys (from @storage(s3, ...)):
//
//   - bucket            (required) the bucket name
//   - region            (required) AWS region or equivalent
//   - endpoint          (optional) custom endpoint for R2/Wasabi/MinIO;
//     omit to use the AWS SDK default for the region
//   - prefix            (optional) key namespace inside the bucket
//   - path_style        (optional) "true" for path-style addressing (MinIO)
//   - key_id_env        (optional) secrets-file key holding the access key
//     ID; defaults to AWS_ACCESS_KEY_ID
//   - secret_key_env    (optional) secrets-file key holding the secret
//     access key; defaults to AWS_SECRET_ACCESS_KEY
//   - sign_content_length (optional) "false" to skip signing Content-Length
//     on presigned PUTs; defaults to "true" (real S3 supports it)
func newS3Storage(config map[string]string, creds Credentials) (Storage, error) {
	bucket := config["bucket"]
	if bucket == "" {
		return nil, fmt.Errorf("s3 storage: 'bucket' config key is required")
	}
	region := config["region"]
	if region == "" {
		return nil, fmt.Errorf("s3 storage: 'region' config key is required")
	}

	keyIDEnv := config["key_id_env"]
	if keyIDEnv == "" {
		keyIDEnv = "AWS_ACCESS_KEY_ID"
	}
	secretEnv := config["secret_key_env"]
	if secretEnv == "" {
		secretEnv = "AWS_SECRET_ACCESS_KEY"
	}
	keyID := creds[keyIDEnv]
	secret := creds[secretEnv]
	if keyID == "" || secret == "" {
		return nil, fmt.Errorf("s3 storage: %s and %s must be set in the secrets file", keyIDEnv, secretEnv)
	}

	opts := s3.Options{
		Region:             region,
		Credentials:        credentials.NewStaticCredentialsProvider(keyID, secret, ""),
		UsePathStyle:       config["path_style"] == "true",
		EndpointResolverV2: newVirtualHostResolver(),
	}
	if ep := config["endpoint"]; ep != "" {
		opts.BaseEndpoint = aws.String(ep)
	}

	client := s3.New(opts)
	signCL := config["sign_content_length"] != "false" // default true
	return &S3Storage{
		bucket:            bucket,
		client:            client,
		presign:           s3.NewPresignClient(client),
		keyPrefix:         strings.Trim(config["prefix"], "/"),
		signContentLength: signCL,
	}, nil
}

func (s *S3Storage) fullKey(key string) string {
	if s.keyPrefix == "" {
		return key
	}
	return s.keyPrefix + "/" + key
}

// PresignedUpload signs a PUT URL. Content-Length is signed by default
// so S3 rejects any upload of a different size before the bytes land.
// Set sign_content_length=false in @storage for endpoints that reject it.
func (s *S3Storage) PresignedUpload(ctx context.Context, key string, opt UploadOptions) (PresignedURL, error) {
	ttl := opt.TTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	in := &s3.PutObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.fullKey(key)),
	}
	if opt.MimeType != "" {
		in.ContentType = aws.String(opt.MimeType)
	}
	if s.signContentLength && opt.ExpectedSize > 0 {
		in.ContentLength = aws.Int64(opt.ExpectedSize)
	}
	req, err := s.presign.PresignPutObject(ctx, in, s3.WithPresignExpires(ttl))
	if err != nil {
		return PresignedURL{}, fmt.Errorf("s3 presign put: %w", err)
	}
	return PresignedURL{
		URL:     req.URL,
		Headers: flattenHeaders(req.SignedHeader),
		Method:  req.Method,
		Expires: time.Now().Add(ttl),
	}, nil
}

// PresignedDownload signs a GET URL.
func (s *S3Storage) PresignedDownload(ctx context.Context, key string, ttl time.Duration) (PresignedURL, error) {
	if ttl <= 0 {
		ttl = time.Hour
	}
	req, err := s.presign.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.fullKey(key)),
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return PresignedURL{}, fmt.Errorf("s3 presign get: %w", err)
	}
	return PresignedURL{
		URL:     req.URL,
		Headers: flattenHeaders(req.SignedHeader),
		Method:  req.Method,
		Expires: time.Now().Add(ttl),
	}, nil
}

// Stat HEADs the object to recover its size and ETag.
func (s *S3Storage) Stat(ctx context.Context, key string) (int64, string, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.fullKey(key)),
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
func (s *S3Storage) DeletePermanently(ctx context.Context, key string) error {
	return s3PermanentDelete(ctx, s.client, s.bucket, key, s.fullKey(key))
}

// Delete removes the object.
func (s *S3Storage) Delete(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.fullKey(key)),
	})
	return err
}
