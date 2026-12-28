package b2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestListFileVersions_Pages: more than one page of versions, paging via
// nextFileName / startFileName, hidden and visible versions both listed.
func TestListFileVersions_Pages(t *testing.T) {
	var starts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/b2_list_buckets") {
			_ = json.NewEncoder(w).Encode(map[string]any{"buckets": []map[string]string{{"bucketId": "b"}}})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/b2_list_file_versions") {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			start, _ := body["startFileName"].(string)
			starts = append(starts, start)
			if start == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files":        []map[string]any{{"fileId": "1", "fileName": "p/a", "isLatest": false}},
					"nextFileName": "p/a",
				})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{{"fileId": "2", "fileName": "p/a", "isLatest": true}},
				})
			}
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{})
	}))
	t.Cleanup(srv.Close)
	c := New("id", "key", "bucket")
	c.authURL = srv.URL + "/authorize"
	// Authorize against the fake: emulate the authorize answer.
	c.authURL = srv.URL + "/authorize"
	// Point authorize at a handler that returns a token: reuse srv by
	// adding an /authorize case via a wrapper server below.
	_ = c
	// Simpler: set fields directly after a manual authorize simulation.
	c.apiURL = srv.URL
	c.authToken = "tok"
	c.accountID = "acct"
	c.bucketID = "b"
	vs, err := c.ListFileVersions("p/")
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 2 || vs[0].FileID != "1" || vs[1].FileID != "2" {
		t.Errorf("versions = %+v", vs)
	}
	if len(starts) != 2 || starts[1] != "p/a" {
		t.Errorf("starts = %v", starts)
	}
}
