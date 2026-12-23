package b2

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeB2 is a B2 server whose sign-ins expire on demand: only the token of
// the latest sign-in, and an upload token issued since, are accepted.
type fakeB2 struct {
	*httptest.Server
	signIns  int
	expired  bool // every token issued so far is refused until a new sign-in
	refuse   bool // refuse API calls whatever the token
	uploaded map[string]string
}

func newFakeB2(t *testing.T) (*fakeB2, *Client) {
	t.Helper()
	f := &fakeB2{uploaded: map[string]string{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	c := New("id", "key", "bucket")
	c.authURL = f.URL + "/authorize"
	if err := c.Authorize(); err != nil {
		t.Fatal(err)
	}
	return f, c
}

func (f *fakeB2) serve(w http.ResponseWriter, r *http.Request) {
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if r.URL.Path == "/authorize" {
		f.signIns++
		f.expired = false
		answer(map[string]string{"apiUrl": f.URL, "downloadUrl": f.URL, "accountId": "acct",
			"authorizationToken": fmt.Sprintf("token-%d", f.signIns)})
		return
	}
	if f.refuse || f.expired || r.Header.Get("Authorization") != fmt.Sprintf("token-%d", f.signIns) {
		w.WriteHeader(http.StatusUnauthorized)
		answer(map[string]any{"code": "expired_auth_token", "status": 401})
		return
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/b2_list_buckets"):
		answer(map[string]any{"buckets": []map[string]string{{"bucketId": "b"}}})
	case strings.HasSuffix(r.URL.Path, "/b2_get_upload_url"):
		answer(map[string]string{"uploadUrl": f.URL + "/upload", "authorizationToken": fmt.Sprintf("token-%d", f.signIns)})
	case r.URL.Path == "/upload":
		body, _ := io.ReadAll(r.Body)
		f.uploaded[r.Header.Get("X-Bz-File-Name")] = string(body)
		answer(map[string]string{})
	case strings.HasSuffix(r.URL.Path, "/b2_list_file_names"):
		answer(map[string]any{"files": []map[string]any{{"fileName": "a", "uploadTimestamp": 1}}})
	case strings.HasPrefix(r.URL.Path, "/file/bucket/"):
		fmt.Fprint(w, "bytes")
	default:
		answer(map[string]string{})
	}
}

// TestClient_SignsInAgainWhenTheTokenExpires: on 2026-12-17 the live server's
// backups stopped for six days, 24 hours after the agent started, because an
// expired sign-in was never renewed.
func TestClient_SignsInAgainWhenTheTokenExpires(t *testing.T) {
	calls := map[string]func(c *Client) error{
		"upload":   func(c *Client) error { return c.Upload("second", []byte("2")) },
		"list":     func(c *Client) error { _, err := c.List(""); return err },
		"delete":   func(c *Client) error { return c.DeleteFile("1", "a") },
		"download": func(c *Client) error { _, err := c.Download("a"); return err },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			f, c := newFakeB2(t)
			if err := c.Upload("first", []byte("1")); err != nil {
				t.Fatal(err)
			}
			f.expired = true
			if err := call(c); err != nil {
				t.Fatalf("after the sign-in expired: %v", err)
			}
			if f.signIns != 2 {
				t.Errorf("signed in %d times, want 2", f.signIns)
			}
			if name == "upload" && f.uploaded["second"] != "2" {
				t.Errorf("uploaded = %v, want the second file stored", f.uploaded)
			}
		})
	}
}

// TestClient_RefusalIsAnError: a refused call names the refusal. It used to
// decode as an empty answer, so a listing read as "no backups" and an upload
// went to an empty address.
func TestClient_RefusalIsAnError(t *testing.T) {
	f, c := newFakeB2(t)
	f.refuse = true
	_, listErr := c.List("")
	for name, err := range map[string]error{"list": listErr, "upload": c.Upload("a", []byte("1"))} {
		if err == nil || !strings.Contains(err.Error(), "401") {
			t.Errorf("%s: err = %v, want the 401", name, err)
		}
	}
	if len(f.uploaded) != 0 {
		t.Errorf("uploaded = %v, want nothing", f.uploaded)
	}
}
