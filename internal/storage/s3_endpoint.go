package storage

import (
	"context"
	"net"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithyendpoints "github.com/aws/smithy-go/endpoints"
)

// virtualHostResolver virtual-hosts (bucket.host) only the one case the
// AWS SDK's default resolver gets wrong for this server: a single
// lowercase DNS label bucket (^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$, no
// dots) shorter than 3 characters, on a hostname endpoint, when the SDK
// returned a path-style endpoint. The SDK falls back to path style for
// DNS-safe names shorter than 3 characters, such as the test bucket 'b',
// even though virtual-hosting them is safe.
//
// Every other bucket keeps the SDK's addressing unchanged: dotted,
// uppercase, or underscored names, buckets already virtual-hosted by the
// SDK, IP-address endpoints, and ForcePathStyle (path_style=true).
// Backends that expect virtual hosting (AWS S3, R2, Backblaze B2) get
// the bucket in the host for the short-label case, and BrowserOrigins
// relies on the real presigned host.
type virtualHostResolver struct {
	next s3.EndpointResolverV2
}

var singleLabelBucket = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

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
	if !singleLabelBucket.MatchString(bucket) {
		return ep, nil
	}
	if strings.HasPrefix(ep.URI.Host, bucket+".") {
		return ep, nil
	}
	host := ep.URI.Hostname()
	if net.ParseIP(host) != nil {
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
