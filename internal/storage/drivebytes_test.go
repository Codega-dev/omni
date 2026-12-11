package storage

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeGoogle is a stub of the three Google surfaces the byte adapter
// touches: the OAuth2 token endpoint, Drive v3, and the resumable-upload
// endpoint. It records what the adapter sent so tests assert the wire
// contract, not just happy paths.
type fakeGoogle struct {
	t *testing.T

	createdMeta map[string]any
	sessionFor  string
	putBody     []byte
	putCTYPE    string
	trashed     []string
	media       map[string][]byte
	nextID      int
}

func newFakeGoogle(t *testing.T) (*fakeGoogle, *httptest.Server) {
	t.Helper()
	fg := &fakeGoogle{t: t, media: map[string][]byte{}, nextID: 1}
	mux := http.NewServeMux()

	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"fake-token","expires_in":3600}`)
	})

	mux.HandleFunc("/drive/v3/files", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fake-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var meta map[string]any
		if err := json.NewDecoder(r.Body).Decode(&meta); err != nil {
			http.Error(w, "bad meta: "+err.Error(), http.StatusBadRequest)
			return
		}
		fg.createdMeta = meta
		id := fmt.Sprintf("drv-%d", fg.nextID)
		fg.nextID++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":%q}`, id)
	})

	mux.HandleFunc("/drive/v3/files/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fake-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Get("alt") == "media":
			body, ok := fg.media[id]
			if !ok {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/pdf")
			w.Write(body)
		case r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"size":%q,"md5Checksum":"md5-%s"}`, fmt.Sprint(len(fg.media[id])), id)
		case r.Method == http.MethodPatch:
			var patch map[string]any
			json.NewDecoder(r.Body).Decode(&patch)
			if trashed, _ := patch["trashed"].(bool); trashed {
				fg.trashed = append(fg.trashed, id)
				w.WriteHeader(http.StatusOK)
				return
			}
			http.Error(w, "expected trashed:true", http.StatusBadRequest)
		default:
			http.Error(w, "method", http.StatusMethodNotAllowed)
		}
	})

	mux.HandleFunc("/upload/drive/v3/files/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fake-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("uploadType") != "resumable" {
			http.Error(w, "want resumable", http.StatusBadRequest)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/upload/drive/v3/files/")
		fg.sessionFor = id
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		w.Header().Set("Location", fmt.Sprintf("%s://%s/session/%s", scheme, r.Host, id))
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("/session/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		body, _ := io.ReadAll(r.Body)
		fg.putBody = body
		fg.putCTYPE = r.Header.Get("Content-Type")
		id := strings.TrimPrefix(r.URL.Path, "/session/")
		fg.media[id] = body
		w.WriteHeader(http.StatusOK)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return fg, srv
}

// driveBytesSAJSON mints a throwaway RSA service-account JSON whose
// token_uri points at the fake, so the adapter's JWT flow runs for real
// (signed with a genuine key) without network or fixtures.
func driveBytesSAJSON(t *testing.T, tokenURL string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	sa := map[string]string{
		"client_email": "test@example.iam.gserviceaccount.com",
		"token_uri":    tokenURL,
		"private_key":  string(pemBytes),
	}
	b, _ := json.Marshal(sa)
	return string(b)
}

func TestDriveBytesRequiresFolder(t *testing.T) {
	creds := Credentials{"GOOGLE_SERVICE_ACCOUNT_JSON": `{"client_email":"a","token_uri":"http://x","private_key":"y"}`}
	if _, err := OpenWith("drive", map[string]string{"mode": "bytes"}, creds); err == nil {
		t.Fatal("expected folder-required error")
	} else if !strings.Contains(err.Error(), "folder") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDriveBytesRequiresServiceAccount(t *testing.T) {
	// A service account set only in the environment is not a credential.
	t.Setenv("GOOGLE_SERVICE_ACCOUNT_JSON", `{"client_email":"a","token_uri":"http://x","private_key":"y"}`)
	if _, err := OpenWith("drive", map[string]string{"mode": "bytes", "folder": "parent-1"}, nil); err == nil {
		t.Fatal("expected service-account-required error")
	}
	// Ensure a bogus file path can't accidentally resolve.
	creds := Credentials{"GOOGLE_SERVICE_ACCOUNT_FILE": "/nonexistent/sa.json"}
	if _, err := OpenWith("drive", map[string]string{"mode": "bytes", "folder": "parent-1"}, creds); err == nil {
		t.Fatal("expected service-account-required error")
	} else if !strings.Contains(err.Error(), "GOOGLE_SERVICE_ACCOUNT") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDriveBytesRoundTrip(t *testing.T) {
	fg, gsrv := newFakeGoogle(t)
	creds := Credentials{"GOOGLE_SERVICE_ACCOUNT_JSON": driveBytesSAJSON(t, gsrv.URL+"/token")}
	st, err := OpenWith("drive", map[string]string{
		"mode":        "bytes",
		"folder":      "parent-1",
		"base_url":    gsrv.URL + "/_drive",
		"api_base":    gsrv.URL,
		"upload_base": gsrv.URL,
	}, creds)
	if err != nil {
		t.Fatalf("Open drive bytes: %v", err)
	}
	mk, ok := st.(KeyMinter)
	if !ok {
		t.Fatal("drive bytes storage does not implement KeyMinter")
	}
	if ref, ok := st.(ReferenceStorage); ok && ref.IsReference() {
		t.Fatal("drive bytes storage must NOT be a reference adapter")
	}
	ctx := context.Background()

	// Mint: creates the Drive file, opens the session.
	key, up, err := mk.MintKey(ctx, UploadOptions{
		FileName: "report.pdf", MimeType: "application/pdf",
		ExpectedSize: 11, TTL: time.Hour,
	})
	if err != nil {
		t.Fatalf("MintKey: %v", err)
	}
	if key == "" || up.Method != "PUT" || !strings.Contains(up.URL, "/session/") {
		t.Fatalf("bad mint: key=%q up=%+v", key, up)
	}
	if fg.createdMeta["name"] != "report.pdf" {
		t.Errorf("created name = %v, want report.pdf", fg.createdMeta["name"])
	}
	parents, _ := fg.createdMeta["parents"].([]any)
	if len(parents) != 1 || parents[0] != "parent-1" {
		t.Errorf("created parents = %v, want [parent-1]", fg.createdMeta["parents"])
	}

	// Client PUTs bytes to the session URI (omni not in path).
	req, _ := http.NewRequest(http.MethodPut, up.URL, strings.NewReader("hello world"))
	req.Header.Set("Content-Type", "application/pdf")
	if r, err := http.DefaultClient.Do(req); err != nil || r.StatusCode != http.StatusOK {
		code := -1
		if r != nil {
			code = r.StatusCode
		}
		t.Fatalf("session PUT: status=%d err=%v", code, err)
	}
	if string(fg.putBody) != "hello world" || fg.putCTYPE != "application/pdf" {
		t.Errorf("session got body=%q ctype=%q", fg.putBody, fg.putCTYPE)
	}

	// Stat verifies size (hard — byte mode controls the bytes).
	size, etag, err := st.Stat(ctx, key)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if size != 11 || etag == "" {
		t.Errorf("Stat = (%d,%q), want (11, non-empty)", size, etag)
	}

	// Federated download: URL points at omni, handler streams Drive bytes.
	dn, err := st.PresignedDownload(ctx, key, time.Hour)
	if err != nil {
		t.Fatalf("PresignedDownload: %v", err)
	}
	if !strings.HasPrefix(dn.URL, gsrv.URL+"/_drive/") || dn.Method != "GET" {
		t.Fatalf("federated URL = %+v", dn)
	}
	dbs := st.(*DriveBytesStorage)
	prefix, h := dbs.ServeMount()
	if prefix != "/_drive" {
		t.Fatalf("ServeMount prefix = %q, want /_drive", prefix)
	}
	dlReq, _ := http.NewRequest(http.MethodGet, dn.URL, nil)
	rec := httptest.NewRecorder()
	// Strip the server host: handler sees the path only.
	dlReq.URL.Host, dlReq.URL.Scheme = "", ""
	dlReq.RequestURI = dlReq.URL.RequestURI()
	h.ServeHTTP(rec, dlReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("federated GET status = %d body = %q", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "hello world" {
		t.Errorf("federated GET body = %q", rec.Body.String())
	}

	// Delete trashes (reversible), not purges.
	if err := st.Delete(ctx, key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(fg.trashed) != 1 || fg.trashed[0] != key {
		t.Errorf("trashed = %v, want [%s]", fg.trashed, key)
	}
}
