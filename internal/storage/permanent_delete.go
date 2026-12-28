package storage

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// s3PermanentDelete lists every version and delete marker of the object at
// fullKey and deletes each by its version id. Shared by the S3 and
// Backblaze backends, which address objects through the same S3 client
// shape (bucket + client + fullKey).
//
// The listing takes a prefix, so it also returns sibling keys that merely
// start with the same string (a/b and a/b.br); only entries whose Key
// equals fullKey exactly are deleted. Pagination is followed to the end:
// a partial listing leaves versions behind, and a later call finishes the
// job. An object with no versions is success. Any failed list or delete is
// an error naming the caller-supplied key.
func s3PermanentDelete(ctx context.Context, client *s3.Client, bucket, key, fullKey string) error {
	p := s3.NewListObjectVersionsPaginator(client, &s3.ListObjectVersionsInput{
		Bucket: aws.String(bucket),
		Prefix: aws.String(fullKey),
	})
	for p.HasMorePages() {
		out, err := p.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("delete permanently %s: list versions: %w", key, err)
		}
		for _, v := range out.Versions {
			if v.Key == nil || *v.Key != fullKey || v.VersionId == nil {
				continue
			}
			if err := deleteVersion(ctx, client, bucket, fullKey, *v.VersionId); err != nil {
				return fmt.Errorf("delete permanently %s: %w", key, err)
			}
		}
		for _, m := range out.DeleteMarkers {
			if m.Key == nil || *m.Key != fullKey || m.VersionId == nil {
				continue
			}
			if err := deleteVersion(ctx, client, bucket, fullKey, *m.VersionId); err != nil {
				return fmt.Errorf("delete permanently %s: %w", key, err)
			}
		}
	}
	return nil
}

func deleteVersion(ctx context.Context, client *s3.Client, bucket, fullKey, versionID string) error {
	_, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket:    aws.String(bucket),
		Key:       aws.String(fullKey),
		VersionId: aws.String(versionID),
	})
	if err != nil {
		return fmt.Errorf("delete version %s of %s: %w", versionID, fullKey, err)
	}
	return nil
}
