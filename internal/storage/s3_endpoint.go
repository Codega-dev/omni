package storage

import (
	"context"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithyendpoints "github.com/aws/smithy-go/endpoints"
)

// virtualHostResolver forces virtual-hosted addressing (bucket.host)
// even when the AWS SDK would fall back to path style because the bucket
// name is not a valid DNS label (e.g. shorter than 3 characters). The
// default endpoint resolver only virtual-hosts DNS-compatible bucket
// names; the rest get path style regardless of UsePathStyle. Backends
// that expect virtual hosting (AWS S3, R2, Backblaze B2) need the bucket
// in the host, and BrowserOrigins relies on the real presigned host.
type virtualHostResolver struct {
	next s3.EndpointResolverV2
}

func newVirtualHostResolver() s3.EndpointResolverV2 {
	return &virtualHostResolver{next: s3.NewDefaultEndpointResolverV2()}
}

func (r *virtualHostResolver) ResolveEndpoint(ctx context.Context, params s3.EndpointParameters) (smithyendpoints.Endpoint, error) {
	ep, err := r.next.ResolveEndpoint(ctx, params)
	if err != nil {
		return ep, err
	}
	if params.ForcePathStyle != nil && *params.ForcePathStyle {
		return ep, nil
	}
	if params.Bucket == nil || *params.Bucket == "" {
		return ep, nil
	}
	bucket := *params.Bucket
	if strings.HasPrefix(ep.URI.Host, bucket+".") {
		return ep, nil
	}
	ep.URI.Host = bucket + "." + ep.URI.Host
	// Strip a leading /bucket from the resolved path; the request path
	// (key) is joined by the middleware after resolution.
	for _, field := range []*string{&ep.URI.Path, &ep.URI.RawPath} {
		if *field == "/"+bucket {
			*field = "/"
		} else if strings.HasPrefix(*field, "/"+bucket+"/") {
			*field = (*field)[len(bucket)+1:]
		}
	}
	return ep, nil
}
