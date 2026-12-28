package b2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestAuthorizeS3_UsesV3Endpoint: version 3 is selected by the endpoint
// path (/b2api/v3/...), and the S3 address is read from the nested
// apiInfo.storageApi answer, not a top-level field.
func TestAuthorizeS3_UsesV3Endpoint(t *testing.T) {
	var paths []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch {
		case strings.Contains(r.URL.Path, "/b2api/v3/b2_authorize_account"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"apiUrl": srv.URL, "downloadUrl": srv.URL, "accountId": "acct",
				"authorizationToken": "tok3",
				"apiInfo": map[string]any{"storageApi": map[string]string{
					"s3ApiUrl": "https://s3.us-west-004.backblazeb2.com", "s3ApiRegion": "us-west-004",
				}},
			})
		case strings.Contains(r.URL.Path, "/b2api/v2/b2_authorize_account"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"apiUrl": srv.URL, "downloadUrl": srv.URL, "accountId": "acct",
				"authorizationToken": "tok2",
			})
		case strings.HasSuffix(r.URL.Path, "/b2_list_buckets"):
			_ = json.NewEncoder(w).Encode(map[string]any{"buckets": []map[string]string{{"bucketId": "b"}}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]string{})
		}
	}))
	t.Cleanup(srv.Close)
	c := New("id", "key", "bucket")
	c.authURL = srv.URL + "/b2api/v2/b2_authorize_account"
	if err := c.AuthorizeS3(); err != nil {
		t.Fatal(err)
	}
	url, region := c.S3Endpoint()
	if url != "https://s3.us-west-004.backblazeb2.com" || region != "us-west-004" {
		t.Fatalf("S3Endpoint = %q %q", url, region)
	}
	if len(paths) == 0 || !strings.Contains(paths[0], "/b2api/v3/b2_authorize_account") {
		t.Fatalf("sign-in paths = %v, want v3 endpoint first", paths)
	}
	for _, p := range paths {
		if strings.Contains(p, "apiVersion") {
			t.Fatalf("apiVersion query used: %v", paths)
		}
	}
}
