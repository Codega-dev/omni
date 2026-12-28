package b2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestListFileVersions_Pages: more than one page of versions, paging via
// nextFileName/nextFileId. The first page holds only the older version of
// a name; paging continues through that same name with startFileId.
// Real B2 answers carry action/uploadTimestamp, not isLatest.
func TestListFileVersions_Pages(t *testing.T) {
	var starts []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/b2_list_file_versions") {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			starts = append(starts, body)
			switch body["startFileId"] {
			case nil, "":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{"fileId": "1", "fileName": "p/a", "action": "upload", "uploadTimestamp": 100},
						{"fileId": "2", "fileName": "p/a", "action": "upload", "uploadTimestamp": 200},
					},
					"nextFileName": "p/a", "nextFileId": "2",
				})
			case "2":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{"fileId": "3", "fileName": "p/a", "action": "upload", "uploadTimestamp": 300},
						{"fileId": "4", "fileName": "p/a", "action": "hide", "uploadTimestamp": 400},
					},
				})
			default:
				t.Errorf("unexpected startFileId %v", body["startFileId"])
				_ = json.NewEncoder(w).Encode(map[string]any{})
			}
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{})
	}))
	t.Cleanup(srv.Close)
	c := New("id", "key", "bucket")
	c.apiURL = srv.URL
	c.authToken = "tok"
	c.accountID = "acct"
	c.bucketID = "b"
	vs, err := c.ListFileVersions("p/")
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 4 || vs[0].FileID != "1" || vs[3].Action != "hide" {
		t.Fatalf("versions = %+v", vs)
	}
	if len(starts) != 2 || starts[1]["startFileName"] != "p/a" || starts[1]["startFileId"] != "2" {
		t.Fatalf("starts = %v", starts)
	}
	// Hide marker newer than every upload: no visible version.
	if v := VisibleFileVersion(vs); len(v) != 0 {
		t.Errorf("visible = %v, want none", v)
	}
	// Without the hide, the newest upload (3) is the visible one.
	if v := VisibleFileVersion(vs[:3]); v["p/a"].FileID != "3" {
		t.Errorf("visible = %v, want file 3", v)
	}
}

func TestVisibleFileVersion_HideThenReupload(t *testing.T) {
	vs := []FileVersion{
		{FileID: "1", FileName: "p/a", Action: "upload", UploadTime: 100},
		{FileID: "2", FileName: "p/a", Action: "hide", UploadTime: 200},
		{FileID: "3", FileName: "p/a", Action: "upload", UploadTime: 300},
	}
	if v := VisibleFileVersion(vs); v["p/a"].FileID != "3" {
		t.Errorf("visible = %v, want file 3", v)
	}
}
