package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
)

type recordedRequest struct {
	Method        string
	Path          string
	Authorization string
	Query         string
	Variables     map[string]any
	Body          []byte
}

type appPublishTestServer struct {
	t              *testing.T
	key            string
	server         *httptest.Server
	versionID      string
	publishStatus  int
	publishMessage string

	mu             sync.Mutex
	requests       []recordedRequest
	createdBy      string
	groupID        string
	label          string
	requestedPaths []string
	putPaths       []string
	confirmedPaths []string
	uploadPaths    map[string]string
	uploadSizes    map[string]int
	putBodies      map[string]string
	nextFile       int
	publishBodies  []map[string]any
}

func newAppPublishTestServer(t *testing.T, key string) *appPublishTestServer {
	t.Helper()
	s := &appPublishTestServer{
		t:             t,
		key:           key,
		versionID:     "version-1",
		publishStatus: http.StatusOK,
		uploadPaths:   map[string]string{},
		uploadSizes:   map[string]int{},
		putBodies:     map[string]string{},
	}
	s.server = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	t.Cleanup(s.server.Close)
	return s
}

func (s *appPublishTestServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rec := recordedRequest{
		Method:        r.Method,
		Path:          r.URL.Path,
		Authorization: r.Header.Get("Authorization"),
		Body:          body,
	}
	if r.URL.Path == "/query" {
		var payload struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			http.Error(w, "bad graphql body", http.StatusBadRequest)
			return
		}
		rec.Query = payload.Query
		rec.Variables = payload.Variables
	}
	s.mu.Lock()
	s.requests = append(s.requests, rec)
	s.mu.Unlock()

	switch {
	case r.URL.Path == "/query":
		s.serveQuery(w, r, rec)
	case r.URL.Path == "/apps/publish":
		s.servePublish(w, r, body)
	case strings.HasPrefix(r.URL.Path, "/presigned/"):
		s.servePresignedPUT(w, r, strings.TrimPrefix(r.URL.Path, "/presigned/"), body)
	default:
		http.NotFound(w, r)
	}
}

func writeGraphQLData(w http.ResponseWriter, data map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func writeGraphQLError(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"errors": []map[string]string{{"message": msg}},
	})
}

func (s *appPublishTestServer) serveQuery(w http.ResponseWriter, r *http.Request, rec recordedRequest) {
	if r.Header.Get("Authorization") != "Bearer "+s.key {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	q := rec.Query
	switch {
	case strings.Contains(q, "createWebAppVersions"):
		if !strings.Contains(q, "WebAppVersionsCreateInput") {
			writeGraphQLError(w, "create mutation must use WebAppVersionsCreateInput")
			return
		}
		if !strings.Contains(q, "createWebAppVersions(input: $input)") {
			writeGraphQLError(w, "create mutation must call createWebAppVersions(input: $input)")
			return
		}
		input, _ := rec.Variables["input"].(map[string]any)
		createdBy, _ := input["createdBy"].(string)
		groupID, _ := input["groupId"].(string)
		label, _ := input["label"].(string)
		if createdBy != "viewer-1" {
			writeGraphQLError(w, fmt.Sprintf("create input createdBy = %q, want viewer-1", createdBy))
			return
		}
		if groupID != "root-group-id" {
			writeGraphQLError(w, fmt.Sprintf("create input groupId = %q, want root-group-id", groupID))
			return
		}
		s.mu.Lock()
		s.createdBy, s.groupID, s.label = createdBy, groupID, label
		s.mu.Unlock()
		writeGraphQLData(w, map[string]any{
			"createWebAppVersions": map[string]any{"id": s.versionID},
		})
	case strings.Contains(q, "requestUploadWebAppFiles"):
		if !strings.Contains(q, "RequestUploadWebAppFilesInput") {
			writeGraphQLError(w, "upload mutation must use RequestUploadWebAppFilesInput")
			return
		}
		input, _ := rec.Variables["input"].(map[string]any)
		path, _ := input["path"].(string)
		groupID, _ := input["groupId"].(string)
		versionID, _ := input["versionId"].(string)
		size, _ := input["sizeBytes"].(float64)
		if path == "" {
			writeGraphQLError(w, "upload input missing path")
			return
		}
		if groupID != "root-group-id" {
			writeGraphQLError(w, fmt.Sprintf("upload input groupId = %q, want root-group-id", groupID))
			return
		}
		if versionID != s.versionID {
			writeGraphQLError(w, fmt.Sprintf("upload input versionId = %q, want %q", versionID, s.versionID))
			return
		}
		s.mu.Lock()
		s.nextFile++
		id := fmt.Sprintf("file-%d", s.nextFile)
		s.uploadPaths[id] = path
		s.uploadSizes[id] = int(size)
		s.requestedPaths = append(s.requestedPaths, path)
		s.mu.Unlock()
		writeGraphQLData(w, map[string]any{
			"requestUploadWebAppFiles": map[string]any{
				"id":           id,
				"presignedURL": s.server.URL + "/presigned/" + id,
				"method":       http.MethodPut,
				"headers": []map[string]string{
					{"name": "Content-Type", "value": "application/octet-stream"},
				},
			},
		})
	case strings.Contains(q, "confirmUploadWebAppFiles"):
		id, _ := rec.Variables["id"].(string)
		s.mu.Lock()
		path, ok := s.uploadPaths[id]
		if ok {
			s.confirmedPaths = append(s.confirmedPaths, path)
		}
		s.mu.Unlock()
		if !ok {
			writeGraphQLError(w, fmt.Sprintf("confirm unknown upload %q", id))
			return
		}
		writeGraphQLData(w, map[string]any{
			"confirmUploadWebAppFiles": map[string]any{"id": id},
		})
	case strings.Contains(q, "viewer"):
		writeGraphQLData(w, map[string]any{
			"viewer": map[string]any{"id": "viewer-1"},
		})
	case strings.Contains(q, "groups"):
		if !strings.Contains(q, "path") {
			writeGraphQLError(w, "root group query must read path")
			return
		}
		writeGraphQLData(w, map[string]any{
			"groups": []map[string]any{
				{"id": "decoy-group-id", "path": "acme.system"},
				{"id": "root-group-id", "path": "system"},
			},
		})
	default:
		writeGraphQLError(w, "unexpected graphql query: "+q)
	}
}

func (s *appPublishTestServer) servePresignedPUT(w http.ResponseWriter, r *http.Request, id string, body []byte) {
	if r.Method != http.MethodPut {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	path, ok := s.uploadPaths[id]
	size, sized := s.uploadSizes[id]
	if !ok {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if sized && len(body) != size {
		s.mu.Unlock()
		http.Error(w, "size mismatch", http.StatusBadRequest)
		return
	}
	s.putPaths = append(s.putPaths, path)
	s.putBodies[path] = string(body)
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (s *appPublishTestServer) servePublish(w http.ResponseWriter, r *http.Request, body []byte) {
	if r.Header.Get("Authorization") != "Bearer "+s.key {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var payload map[string]any
	_ = json.Unmarshal(body, &payload)
	s.mu.Lock()
	s.publishBodies = append(s.publishBodies, payload)
	status := s.publishStatus
	message := s.publishMessage
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if status != http.StatusOK {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]string{
		"version_id": s.versionID,
		"group_id":   "root-group-id",
		"url":        "https://app.example.test/",
	})
}

func (s *appPublishTestServer) allRequests() []recordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recordedRequest(nil), s.requests...)
}

func (s *appPublishTestServer) requestedPathsSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requestedPaths...)
}

func (s *appPublishTestServer) putPathsSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.putPaths...)
}

func (s *appPublishTestServer) confirmedPathsSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.confirmedPaths...)
}

func (s *appPublishTestServer) putBodiesSnapshot() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(s.putBodies))
	for k, v := range s.putBodies {
		out[k] = v
	}
	return out
}

func (s *appPublishTestServer) createInput() (createdBy, groupID, label string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.createdBy, s.groupID, s.label
}

func (s *appPublishTestServer) publishBodiesSnapshot() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]map[string]any, len(s.publishBodies))
	copy(out, s.publishBodies)
	return out
}

func envWithKey(key string) func(string) string {
	return func(name string) string {
		if name == "OMNI_API_KEY" {
			return key
		}
		return ""
	}
}

func writeAppDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	return dir
}

func checkKeyAbsent(t *testing.T, key, output string, err error) {
	t.Helper()
	if key == "" {
		return
	}
	if strings.Contains(output, key) {
		t.Errorf("captured output contains the API key")
	}
	if err != nil && strings.Contains(err.Error(), key) {
		t.Errorf("returned error contains the API key")
	}
}

func assertQueryAndPublishAuth(t *testing.T, requests []recordedRequest, key string) {
	t.Helper()
	seen := 0
	for _, req := range requests {
		if req.Path != "/query" && req.Path != "/apps/publish" {
			continue
		}
		seen++
		if req.Authorization != "Bearer "+key {
			t.Errorf("%s %s carried Authorization %q, want Bearer <key>", req.Method, req.Path, req.Authorization)
		}
	}
	if seen == 0 {
		t.Errorf("no /query or /apps/publish requests recorded")
	}
}

func TestAppPublishRefusesBeforeNetwork(t *testing.T) {
	const secretKey = "secret-refuse-key-2d8a"
	validDir := writeAppDir(t, map[string]string{"index.html": "<html></html>"})
	cases := []struct {
		name   string
		envKey string
		dir    string
		want   string
	}{
		{
			name:   "missing directory",
			envKey: secretKey,
			dir:    filepath.Join(t.TempDir(), "does-not-exist"),
			want:   "not a directory",
		},
		{
			name:   "no top-level index.html",
			envKey: secretKey,
			dir:    t.TempDir(),
			want:   "index.html",
		},
		{
			name:   "empty OMNI_API_KEY",
			envKey: "",
			dir:    validDir,
			want:   "OMNI_API_KEY",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newAppPublishTestServer(t, secretKey)
			var out strings.Builder
			err := runAppPublishWith(
				[]string{"-server", srv.server.URL, "-dir", tc.dir},
				envWithKey(tc.envKey),
				&out,
				srv.server.Client(),
			)
			if err == nil {
				t.Fatalf("expected refusal before network")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not name %q", err.Error(), tc.want)
			}
			if got := len(srv.allRequests()); got != 0 {
				t.Fatalf("server recorded %d requests, want 0", got)
			}
			checkKeyAbsent(t, secretKey, out.String(), err)
		})
	}
}

func TestAppPublishUploadsEveryFile(t *testing.T) {
	const key = "secret-upload-key-7c41"
	srv := newAppPublishTestServer(t, key)
	files := map[string]string{
		"index.html":    "<html><body>app</body></html>",
		"app.wasm":      "\x00asm\x01\x00\x00\x00",
		"assets/x/y.js": "console.log('hi');",
	}
	dir := writeAppDir(t, files)
	var out strings.Builder
	err := runAppPublishWith(
		[]string{"-server", srv.server.URL, "-dir", dir, "-label", "build-42"},
		envWithKey(key),
		&out,
		srv.server.Client(),
	)
	if err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	checkKeyAbsent(t, key, out.String(), err)

	want := []string{"index.html", "app.wasm", "assets/x/y.js"}
	sort.Strings(want)
	for name, got := range map[string][]string{
		"requested": srv.requestedPathsSnapshot(),
		"PUT":       srv.putPathsSnapshot(),
		"confirmed": srv.confirmedPathsSnapshot(),
	} {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s paths = %v, want %v", name, got, want)
		}
	}
	for _, rel := range want {
		if strings.Contains(rel, "\\") {
			t.Errorf("path %q does not use forward slashes", rel)
		}
	}
	if got := srv.putBodiesSnapshot(); !reflect.DeepEqual(got, files) {
		t.Errorf("PUT bodies = %v, want %v", got, files)
	}
	createdBy, groupID, label := srv.createInput()
	if createdBy != "viewer-1" {
		t.Errorf("createdBy = %q, want viewer-1", createdBy)
	}
	if groupID != "root-group-id" {
		t.Errorf("groupId = %q, want root-group-id", groupID)
	}
	if label != "build-42" {
		t.Errorf("label = %q, want build-42", label)
	}
	assertQueryAndPublishAuth(t, srv.allRequests(), key)
}

func TestAppPublishCallsPublish(t *testing.T) {
	const key = "secret-publish-key-5f93"
	srv := newAppPublishTestServer(t, key)
	dir := writeAppDir(t, map[string]string{"index.html": "<html></html>"})
	var out strings.Builder
	err := runAppPublishWith(
		[]string{"-server", srv.server.URL, "-dir", dir},
		envWithKey(key),
		&out,
		srv.server.Client(),
	)
	if err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	checkKeyAbsent(t, key, out.String(), err)

	pubs := srv.publishBodiesSnapshot()
	if len(pubs) != 1 {
		t.Fatalf("publish POST count = %d, want 1", len(pubs))
	}
	if got, _ := pubs[0]["version_id"].(string); got != "version-1" {
		t.Errorf("publish version_id = %q, want version-1", got)
	}
	if !strings.Contains(out.String(), "version-1") {
		t.Errorf("output %q does not print the version id", out.String())
	}
	if !strings.Contains(out.String(), "https://app.example.test/") {
		t.Errorf("output %q does not print the reply url", out.String())
	}
	requests := srv.allRequests()
	lastConfirm := -1
	publishAt := -1
	for i, req := range requests {
		if req.Path == "/query" && strings.Contains(req.Query, "confirmUploadWebAppFiles") {
			lastConfirm = i
		}
		if req.Path == "/apps/publish" {
			publishAt = i
		}
	}
	if lastConfirm < 0 || publishAt < 0 || publishAt < lastConfirm {
		t.Errorf("publish did not happen after the uploads: lastConfirm=%d publishAt=%d", lastConfirm, publishAt)
	}
	assertQueryAndPublishAuth(t, requests, key)
}

func TestAppPublishReportsRefusal(t *testing.T) {
	const key = "secret-refusal-key-1a6e"
	cases := []struct {
		name    string
		status  int
		message string
	}{
		{
			name:    "403 forbidden",
			status:  http.StatusForbidden,
			message: "caller lacks write on webapps",
		},
		{
			name:    "400 bad request",
			status:  http.StatusBadRequest,
			message: "version has no top-level index.html",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newAppPublishTestServer(t, key)
			srv.publishStatus = tc.status
			srv.publishMessage = tc.message
			dir := writeAppDir(t, map[string]string{"index.html": "<html></html>"})
			var out strings.Builder
			err := runAppPublishWith(
				[]string{"-server", srv.server.URL, "-dir", dir},
				envWithKey(key),
				&out,
				srv.server.Client(),
			)
			if err == nil {
				t.Fatalf("expected refusal from /apps/publish")
			}
			if !strings.Contains(err.Error(), tc.message) {
				t.Errorf("error %q does not contain server message %q", err.Error(), tc.message)
			}
			if got := len(srv.publishBodiesSnapshot()); got != 1 {
				t.Errorf("publish POST count = %d, want 1", got)
			}
			checkKeyAbsent(t, key, out.String(), err)
			assertQueryAndPublishAuth(t, srv.allRequests(), key)
		})
	}
}
