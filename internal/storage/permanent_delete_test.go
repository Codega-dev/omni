package storage

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// fakeS3 is a minimal S3 server for permanent-delete tests. It serves
// ListObjectVersions from canned pages (keyed by the key-marker /
// version-id-marker query values), records every DeleteObject call, and
// can refuse listings or version deletes. It ignores SigV4 validation —
// the adapter signs correctly, the wire shape is what is under test.
type fakeS3 struct {
	t *testing.T

	// pages maps the (keyMarker, versionMarker) pair of a request to the
	// page to return. "" / "" is the first page.
	pages map[[2]string]*listVersionsPage
	// refuseList, when non-empty, makes every ListObjectVersions call fail
	// with that status code.
	refuseList int
	// refuseDeleteVersion, when non-empty, makes DeleteObject calls with
	// that version id fail with status 403.
	refuseDeleteVersion string

	listPrefixes []string
	deleted      []deletedVersion // in call order
	plainDeletes int
}

type listVersionsPage struct {
	isTruncated   bool
	nextKeyMarker string
	nextVersionID string
	versions      [][2]string // key, version id
	deleteMarkers [][2]string // key, version id
}

type deletedVersion struct {
	key       string
	versionID string
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodGet && q.Get("list-type") == "2" && q.Get("versions") == "":
		// ListObjectVersions: GET ?list-type=2&versions
		f.handleListVersions(w, r)
	case r.Method == http.MethodGet && q.Has("versions"):
		f.handleListVersions(w, r)
	case r.Method == http.MethodDelete:
		f.handleDelete(w, r)
	default:
		f.t.Errorf("fakeS3: unexpected request %s %s", r.Method, r.URL.String())
		w.WriteHeader(http.StatusBadRequest)
	}
}

func (f *fakeS3) handleListVersions(w http.ResponseWriter, r *http.Request) {
	if f.refuseList != 0 {
		w.WriteHeader(f.refuseList)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code></Error>`))
		return
	}
	q := r.URL.Query()
	f.listPrefixes = append(f.listPrefixes, q.Get("prefix"))
	page, ok := f.pages[[2]string{q.Get("key-marker"), q.Get("version-id-marker")}]
	if !ok {
		f.t.Errorf("fakeS3: no canned page for markers %q %q", q.Get("key-marker"), q.Get("version-id-marker"))
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListVersionsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	if page.isTruncated {
		b.WriteString("<IsTruncated>true</IsTruncated>")
	} else {
		b.WriteString("<IsTruncated>false</IsTruncated>")
	}
	if page.nextKeyMarker != "" {
		fmt.Fprintf(&b, "<NextKeyMarker>%s</NextKeyMarker>", xmlEscape(page.nextKeyMarker))
	}
	if page.nextVersionID != "" {
		fmt.Fprintf(&b, "<NextVersionIdMarker>%s</NextVersionIdMarker>", xmlEscape(page.nextVersionID))
	}
	for _, v := range page.versions {
		fmt.Fprintf(&b, "<Version><Key>%s</Key><VersionId>%s</VersionId><IsLatest>true</IsLatest></Version>",
			xmlEscape(v[0]), xmlEscape(v[1]))
	}
	for _, m := range page.deleteMarkers {
		fmt.Fprintf(&b, "<DeleteMarker><Key>%s</Key><VersionId>%s</VersionId><IsLatest>true</IsLatest></DeleteMarker>",
			xmlEscape(m[0]), xmlEscape(m[1]))
	}
	b.WriteString("</ListVersionsResult>")
	w.Header().Set("Content-Type", "application/xml")
	_, _ = w.Write([]byte(b.String()))
}

func (f *fakeS3) handleDelete(w http.ResponseWriter, r *http.Request) {
	key, err := url.PathUnescape(strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/"), "test-bucket/"))
	if err != nil {
		f.t.Errorf("fakeS3: unescape key: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	versionID := r.URL.Query().Get("versionId")
	if versionID == "" {
		f.plainDeletes++
	} else {
		f.deleted = append(f.deleted, deletedVersion{key: key, versionID: versionID})
		if versionID == f.refuseDeleteVersion {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code></Error>`))
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(s)
}

// newFakeS3Storage builds an S3Storage whose client talks to the fake.
func newFakeS3Storage(t *testing.T, f *fakeS3, prefix string) *S3Storage {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	client := s3.New(s3.Options{
		Region:       "us-east-1",
		Credentials:  credentials.NewStaticCredentialsProvider("id", "secret", ""),
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
	})
	return &S3Storage{bucket: "test-bucket", client: client, keyPrefix: prefix}
}

func sortedDeleted(f *fakeS3) []deletedVersion {
	out := append([]deletedVersion(nil), f.deleted...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].key != out[j].key {
			return out[i].key < out[j].key
		}
		return out[i].versionID < out[j].versionID
	})
	return out
}

func TestDeletePermanentlyAllPagesAndMarkers(t *testing.T) {
	f := &fakeS3{t: t, pages: map[[2]string]*listVersionsPage{
		{"", ""}: {
			isTruncated:   true,
			nextKeyMarker: "x.wasm",
			nextVersionID: "v2",
			versions:      [][2]string{{"x.wasm", "v1"}, {"x.wasm", "v2"}},
			deleteMarkers: [][2]string{{"x.wasm", "m1"}},
		},
		{"x.wasm", "v2"}: {
			versions:      [][2]string{{"x.wasm", "v3"}},
			deleteMarkers: [][2]string{{"x.wasm", "m2"}},
		},
	}}
	st := newFakeS3Storage(t, f, "")

	if err := st.DeletePermanently(context.Background(), "x.wasm"); err != nil {
		t.Fatalf("DeletePermanently: %v", err)
	}
	want := []deletedVersion{
		{"x.wasm", "m1"}, {"x.wasm", "m2"},
		{"x.wasm", "v1"}, {"x.wasm", "v2"}, {"x.wasm", "v3"},
	}
	got := sortedDeleted(f)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("deleted = %v, want %v", got, want)
	}
	if f.plainDeletes != 0 {
		t.Errorf("plain deletes = %d, want 0 (every delete must carry a version id)", f.plainDeletes)
	}
	if len(f.listPrefixes) != 2 {
		t.Errorf("list calls = %d, want 2 pages", len(f.listPrefixes))
	}
	for _, p := range f.listPrefixes {
		if p != "x.wasm" {
			t.Errorf("list prefix = %q, want x.wasm", p)
		}
	}
}

func TestDeletePermanentlyLeavesSiblingKey(t *testing.T) {
	f := &fakeS3{t: t, pages: map[[2]string]*listVersionsPage{
		{"", ""}: {
			versions: [][2]string{{"x.wasm", "v1"}, {"x.wasm.br", "br1"}, {"x.wasm", "v2"}},
		},
	}}
	st := newFakeS3Storage(t, f, "")

	if err := st.DeletePermanently(context.Background(), "x.wasm"); err != nil {
		t.Fatalf("DeletePermanently: %v", err)
	}
	for _, d := range f.deleted {
		if d.key != "x.wasm" {
			t.Errorf("deleted sibling %v; only exact key matches may be deleted", d)
		}
	}
	if len(f.deleted) != 2 {
		t.Errorf("deleted = %v, want both versions of x.wasm", f.deleted)
	}
}

func TestDeletePermanentlyAppliesKeyPrefix(t *testing.T) {
	f := &fakeS3{t: t, pages: map[[2]string]*listVersionsPage{
		{"", ""}: {
			versions: [][2]string{{"garnish/x.wasm", "v1"}},
		},
	}}
	st := newFakeS3Storage(t, f, "garnish")

	if err := st.DeletePermanently(context.Background(), "x.wasm"); err != nil {
		t.Fatalf("DeletePermanently: %v", err)
	}
	if len(f.listPrefixes) != 1 || f.listPrefixes[0] != "garnish/x.wasm" {
		t.Errorf("list prefixes = %v, want [garnish/x.wasm]", f.listPrefixes)
	}
	if len(f.deleted) != 1 || f.deleted[0].key != "garnish/x.wasm" || f.deleted[0].versionID != "v1" {
		t.Errorf("deleted = %v, want the prefixed key's version", f.deleted)
	}
}

func TestDeletePermanentlyNoVersionsIsSuccess(t *testing.T) {
	f := &fakeS3{t: t, pages: map[[2]string]*listVersionsPage{
		{"", ""}: {},
	}}
	st := newFakeS3Storage(t, f, "")

	if err := st.DeletePermanently(context.Background(), "missing"); err != nil {
		t.Errorf("no versions: err = %v, want nil", err)
	}
	if len(f.deleted) != 0 {
		t.Errorf("deleted = %v, want none", f.deleted)
	}
}

func TestDeletePermanentlyListRefusedNamesKey(t *testing.T) {
	f := &fakeS3{t: t, refuseList: http.StatusForbidden}
	st := newFakeS3Storage(t, f, "")

	err := st.DeletePermanently(context.Background(), "doomed")
	if err == nil {
		t.Fatal("refused list: err = nil, want error")
	}
	if !strings.Contains(err.Error(), "doomed") {
		t.Errorf("error %q does not name the key", err)
	}
}

func TestDeletePermanentlyDeleteRefusedNamesKey(t *testing.T) {
	f := &fakeS3{t: t, refuseDeleteVersion: "v2", pages: map[[2]string]*listVersionsPage{
		{"", ""}: {
			versions: [][2]string{{"x.wasm", "v1"}, {"x.wasm", "v2"}},
		},
	}}
	st := newFakeS3Storage(t, f, "")

	err := st.DeletePermanently(context.Background(), "x.wasm")
	if err == nil {
		t.Fatal("refused delete: err = nil, want error")
	}
	if !strings.Contains(err.Error(), "x.wasm") {
		t.Errorf("error %q does not name the key", err)
	}
	// The first version was deleted before the refusal; a retry finishes.
	f.refuseDeleteVersion = ""
	if err := st.DeletePermanently(context.Background(), "x.wasm"); err != nil {
		t.Errorf("retry: %v", err)
	}
}

func TestDeleteStillSendsOneDeleteWithoutVersion(t *testing.T) {
	f := &fakeS3{t: t}
	st := newFakeS3Storage(t, f, "")

	if err := st.Delete(context.Background(), "x.wasm"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if f.plainDeletes != 1 {
		t.Errorf("plain deletes = %d, want 1", f.plainDeletes)
	}
	if len(f.deleted) != 0 {
		t.Errorf("version deletes = %v, want none", f.deleted)
	}
	if len(f.listPrefixes) != 0 {
		t.Errorf("list calls = %d, want 0", len(f.listPrefixes))
	}
}

func TestDeletePermanentlyHelperFallsBackToDelete(t *testing.T) {
	// LocalStorage has no versions, so it does not implement
	// PermanentDeleter; the helper must use Delete, which removes the file.
	st, srv := newTestLocal(t)
	_ = srv

	// Put a file through the local handler is heavyweight; instead create
	// the file directly under the root and check the helper removes it.
	key := "fallback/file.txt"
	full := st.root + "/" + key
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := Storage(st).(PermanentDeleter); ok {
		t.Fatal("LocalStorage must not implement PermanentDeleter")
	}
	if err := DeletePermanently(context.Background(), st, key); err != nil {
		t.Fatalf("helper: %v", err)
	}
	if _, err := os.ReadFile(full); err == nil {
		t.Error("helper did not delete the file via Delete fallback")
	}
}
