package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/internal/storage"
)

const fileDSL = `
file Attachments {
  id           uuid       pk
  ticket_id    uuid       ->Tickets.id
  filename     text
  mime_type    text
  storage_key  text       hidden
  size_bytes   int
  confirmed_at timestamptz ?
  uploaded_at  timestamptz default(now())
  @storage(local)
  @maxsize(50mb)
  @mimetypes(application/pdf, image/*)
}

table Tickets {
  id uuid pk
}
`

// newTestStorage gives the file resolvers a LocalStorage and an
// httptest server that hosts it, so test code can PUT/GET against the
// presigned URLs.
func newTestStorage(t *testing.T) (storage.Storage, *httptest.Server) {
	t.Helper()
	root := t.TempDir()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s, err := storage.Open("local", map[string]string{
		"root":     root,
		"base_url": srv.URL + "/_local",
		"secret":   "test-secret-1234567890abcdef",
	})
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	mux.Handle("/_local/", s.(http.Handler))
	return s, srv
}

func TestFileSchemaRegistersUploadFields(t *testing.T) {
	s := parseSchema(t, fileDSL)
	src := &stubSource{}
	gqlSchema, err := BuildGraphQLSchemaWithStorages(s, src, nil, nil, FileStorages{})
	if err != nil {
		t.Fatalf("BuildGraphQLSchemaWithStorages: %v", err)
	}
	m := gqlSchema.MutationType()
	if _, ok := m.Fields()["requestUploadAttachments"]; !ok {
		t.Errorf("requestUploadAttachments not registered: %v", m.Fields())
	}
	if _, ok := m.Fields()["confirmUploadAttachments"]; !ok {
		t.Errorf("confirmUploadAttachments not registered")
	}
	if _, ok := m.Fields()["requestUpdateAttachments"]; !ok {
		t.Errorf("requestUpdateAttachments not registered")
	}
	q := gqlSchema.QueryType()
	if _, ok := q.Fields()["attachmentsDownloadURL"]; !ok {
		t.Errorf("attachmentsDownloadURL not registered")
	}
	// File blocks must NOT emit a generic createX (the requestUpload
	// path supersedes it — otherwise clients could insert metadata
	// rows without going through the storage flow).
	if _, ok := m.Fields()["createAttachments"]; ok {
		t.Errorf("createAttachments should not be emitted for a file block")
	}
}

func TestFileUploadRoundTrip(t *testing.T) {
	store, _ := newTestStorage(t)
	s := parseSchema(t, fileDSL)
	src := &stubSource{rows: map[string][]map[string]any{
		"Attachments": {},
		"Tickets":     {{"id": "00000000-0000-4000-8000-000000000001"}},
	}}
	gqlSchema, err := BuildGraphQLSchemaWithStorages(s, src, nil, nil, FileStorages{
		"Attachments": {"local": store},
	})
	if err != nil {
		t.Fatalf("BuildGraphQLSchemaWithStorages: %v", err)
	}

	// requestUpload
	res := graphql.Do(graphql.Params{
		Schema:  gqlSchema,
		Context: context.Background(),
		RequestString: `mutation { requestUploadAttachments(input: {
			filename: "report.pdf"
			mimeType: "application/pdf"
			sizeBytes: 11
			ticketId: "00000000-0000-4000-8000-000000000001"
		}) { id presignedURL method headers { name value } expiresAt } }`,
	})
	if len(res.Errors) > 0 {
		t.Fatalf("requestUpload errors: %v", res.Errors)
	}
	resp, _ := res.Data.(map[string]any)["requestUploadAttachments"].(map[string]any)
	if resp == nil {
		t.Fatalf("no response: %s", mustJSON(res.Data))
	}
	fileID, _ := resp["id"].(string)
	url, _ := resp["presignedURL"].(string)
	method, _ := resp["method"].(string)
	if fileID == "" || url == "" || method != "PUT" {
		t.Fatalf("requestUpload missing fields: %#v", resp)
	}

	// Client PUTs to the presigned URL.
	put, _ := http.NewRequest(http.MethodPut, url, strings.NewReader("hello world"))
	put.Header.Set("Content-Type", "application/pdf")
	if r, err := http.DefaultClient.Do(put); err != nil || r.StatusCode != http.StatusOK {
		body := ""
		if r != nil {
			b, _ := io.ReadAll(r.Body)
			body = string(b)
		}
		t.Fatalf("PUT failed: status=%v err=%v body=%s", statusOrNil(r), err, body)
	}

	// confirmUpload
	confirm := graphql.Do(graphql.Params{
		Schema:  gqlSchema,
		Context: context.Background(),
		RequestString: `mutation { confirmUploadAttachments(id: "` + fileID + `") {
			id filename mimeType sizeBytes confirmedAt
		} }`,
	})
	if len(confirm.Errors) > 0 {
		t.Fatalf("confirmUpload errors: %v", confirm.Errors)
	}
	confirmed, _ := confirm.Data.(map[string]any)["confirmUploadAttachments"].(map[string]any)
	if confirmed == nil {
		t.Fatalf("confirm returned nil: %s", mustJSON(confirm.Data))
	}
	if confirmed["confirmedAt"] == nil {
		t.Errorf("confirmedAt not set: %#v", confirmed)
	}

	// downloadURL
	dl := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		Context:       context.Background(),
		RequestString: `{ attachmentsDownloadURL(id: "` + fileID + `") }`,
	})
	if len(dl.Errors) > 0 {
		t.Fatalf("downloadURL errors: %v", dl.Errors)
	}
	dlURL, _ := dl.Data.(map[string]any)["attachmentsDownloadURL"].(string)
	if dlURL == "" {
		t.Fatalf("download URL empty: %s", mustJSON(dl.Data))
	}
	r, err := http.Get(dlURL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body, _ := io.ReadAll(r.Body)
	if string(body) != "hello world" {
		t.Errorf("GET body = %q, want \"hello world\"", body)
	}
}

func TestFileUpdateRoundTrip(t *testing.T) {
	store, _ := newTestStorage(t)
	s := parseSchema(t, fileDSL)
	src := &stubSource{rows: map[string][]map[string]any{
		"Attachments": {},
		"Tickets":     {{"id": "00000000-0000-4000-8000-000000000001"}},
	}}
	gqlSchema, err := BuildGraphQLSchemaWithStorages(s, src, nil, nil, FileStorages{
		"Attachments": {"local": store},
	})
	if err != nil {
		t.Fatalf("BuildGraphQLSchemaWithStorages: %v", err)
	}
	do := func(q string) map[string]any {
		t.Helper()
		res := graphql.Do(graphql.Params{Schema: gqlSchema, Context: context.Background(), RequestString: q})
		if len(res.Errors) > 0 {
			t.Fatalf("GraphQL errors: %v", res.Errors)
		}
		data, _ := res.Data.(map[string]any)
		return data
	}
	put := func(url, body string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPut, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/pdf")
		r, err := http.DefaultClient.Do(req)
		if err != nil || r.StatusCode != http.StatusOK {
			t.Fatalf("PUT failed: status=%v err=%v", statusOrNil(r), err)
		}
	}

	// v1: upload + confirm.
	r1 := do(`mutation { requestUploadAttachments(input: {
		filename: "report.pdf" mimeType: "application/pdf" sizeBytes: 11
		ticketId: "00000000-0000-4000-8000-000000000001"
	}) { id presignedURL } }`)["requestUploadAttachments"].(map[string]any)
	v1, _ := r1["id"].(string)
	put(r1["presignedURL"].(string), "hello world")
	do(`mutation { confirmUploadAttachments(id: "` + v1 + `") { id } }`)

	v1key := ""
	for _, row := range src.rows["Attachments"] {
		if fmt.Sprint(row["id"]) == v1 {
			v1key, _ = row["storage_key"].(string)
		}
	}
	if v1key == "" {
		t.Fatal("v1 row missing storage_key")
	}
	if _, _, err := store.Stat(context.Background(), v1key); err != nil {
		t.Fatalf("v1 object missing before update: %v", err)
	}

	// requestUpdate reserves a new row superseding v1.
	r2 := do(`mutation { requestUpdateAttachments(id: "` + v1 + `", input: {
		filename: "report.pdf" mimeType: "application/pdf" sizeBytes: 11
	}) { id presignedURL method } }`)["requestUpdateAttachments"].(map[string]any)
	v2, _ := r2["id"].(string)
	if v2 == "" || v2 == v1 {
		t.Fatalf("requestUpdate returned bad id: %q (parent %q)", v2, v1)
	}
	put(r2["presignedURL"].(string), "HELLO WORLD")
	do(`mutation { confirmUploadAttachments(id: "` + v2 + `") { id } }`)

	// Child linkage recorded.
	found := false
	for _, row := range src.rows["Attachments"] {
		if fmt.Sprint(row["id"]) == v2 && fmt.Sprint(row["supersedes_id"]) == v1 {
			found = true
		}
	}
	if !found {
		t.Errorf("v2 row missing supersedes_id=%s: %s", v1, mustJSON(src.rows["Attachments"]))
	}

	// Parent object retired, parent row retained.
	if _, _, err := store.Stat(context.Background(), v1key); err == nil {
		t.Errorf("parent object %q still exists after supersede-confirm", v1key)
	}
	if got, err := src.GetByID(context.Background(), s.Tables["Attachments"], AllColumns(s.Tables["Attachments"]), v1); err != nil || got == nil {
		t.Errorf("parent row should be retained for history: row=%v err=%v", got, err)
	}

	// New bytes served from the child.
	dl := do(`{ attachmentsDownloadURL(id: "` + v2 + `") }`)["attachmentsDownloadURL"].(string)
	r, err := http.Get(dl)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body, _ := io.ReadAll(r.Body)
	if string(body) != "HELLO WORLD" {
		t.Errorf("GET body = %q, want %q", body, "HELLO WORLD")
	}
}

func TestFileUpdateRequiresConfirmedParent(t *testing.T) {
	store, _ := newTestStorage(t)
	s := parseSchema(t, fileDSL)
	src := &stubSource{rows: map[string][]map[string]any{"Attachments": {}}}
	gqlSchema, err := BuildGraphQLSchemaWithStorages(s, src, nil, nil, FileStorages{
		"Attachments": {"local": store},
	})
	if err != nil {
		t.Fatalf("BuildGraphQLSchemaWithStorages: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:  gqlSchema,
		Context: context.Background(),
		RequestString: `mutation { requestUploadAttachments(input: {
			filename: "a.pdf" mimeType: "application/pdf" sizeBytes: 1
		}) { id } }`,
	})
	if len(res.Errors) > 0 {
		t.Fatalf("requestUpload errors: %v", res.Errors)
	}
	v1 := res.Data.(map[string]any)["requestUploadAttachments"].(map[string]any)["id"].(string)

	// Parent not confirmed yet: update must refuse.
	up := graphql.Do(graphql.Params{
		Schema:  gqlSchema,
		Context: context.Background(),
		RequestString: `mutation { requestUpdateAttachments(id: "` + v1 + `", input: {
			filename: "a.pdf" mimeType: "application/pdf" sizeBytes: 1
		}) { id } }`,
	})
	if len(up.Errors) == 0 {
		t.Fatal("expected update of unconfirmed parent to fail")
	}
	if !strings.Contains(up.Errors[0].Message, "not confirmed") {
		t.Errorf("unexpected error: %v", up.Errors[0].Message)
	}

	// Unknown id: update must 404, not insert.
	missing := graphql.Do(graphql.Params{
		Schema:  gqlSchema,
		Context: context.Background(),
		RequestString: `mutation { requestUpdateAttachments(id: "00000000-0000-4000-8000-000000000099", input: {
			filename: "a.pdf" mimeType: "application/pdf" sizeBytes: 1
		}) { id } }`,
	})
	if len(missing.Errors) == 0 {
		t.Fatal("expected update of missing row to fail")
	}
	if !strings.Contains(missing.Errors[0].Message, "not found") {
		t.Errorf("unexpected error: %v", missing.Errors[0].Message)
	}
}

func TestFileMimetypeRejected(t *testing.T) {
	store, _ := newTestStorage(t)
	s := parseSchema(t, fileDSL)
	src := &stubSource{rows: map[string][]map[string]any{"Attachments": {}}}
	gqlSchema, _ := BuildGraphQLSchemaWithStorages(s, src, nil, nil, FileStorages{
		"Attachments": {"local": store},
	})
	res := graphql.Do(graphql.Params{
		Schema:  gqlSchema,
		Context: context.Background(),
		RequestString: `mutation { requestUploadAttachments(input: {
			filename: "x.exe"
			mimeType: "application/x-msdownload"
			sizeBytes: 1
		}) { id } }`,
	})
	if len(res.Errors) == 0 {
		t.Fatalf("expected mime rejection, got nil errors")
	}
	if !strings.Contains(res.Errors[0].Message, "mimeType") {
		t.Errorf("unexpected error: %v", res.Errors[0].Message)
	}
}

func TestFileMaxSizeRejected(t *testing.T) {
	store, _ := newTestStorage(t)
	s := parseSchema(t, fileDSL)
	src := &stubSource{rows: map[string][]map[string]any{"Attachments": {}}}
	gqlSchema, _ := BuildGraphQLSchemaWithStorages(s, src, nil, nil, FileStorages{
		"Attachments": {"local": store},
	})
	res := graphql.Do(graphql.Params{
		Schema:  gqlSchema,
		Context: context.Background(),
		RequestString: `mutation { requestUploadAttachments(input: {
			filename: "huge.pdf"
			mimeType: "application/pdf"
			sizeBytes: 99999999999
		}) { id } }`,
	})
	if len(res.Errors) == 0 {
		t.Fatalf("expected size rejection")
	}
	if !strings.Contains(res.Errors[0].Message, "@maxsize") {
		t.Errorf("unexpected error: %v", res.Errors[0].Message)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func statusOrNil(r *http.Response) any {
	if r == nil {
		return nil
	}
	return r.StatusCode
}
