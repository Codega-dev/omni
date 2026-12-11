package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
)

// scopedFileDSL is a file block under group scoping: one SecureFiles row
// belongs to exactly one group, and only members of that group may resolve
// it — including through the download-URL field.
const scopedFileDSL = `
table Groups {
  id uuid pk
}
file SecureFiles {
  id           uuid pk
  group_id     uuid ->Groups.id
  filename     text
  mime_type    text
  storage_key  text hidden
  size_bytes   int
  confirmed_at timestamptz ?
  uploaded_at  timestamptz default(now())
  @storage(local)
  @scoped
}
`

// scopeGroupsByUser resolves two callers: u-a sees only g-a, u-b sees only
// g-b. Anything else sees g-a.
func scopeGroupsByUser(ctx context.Context) (GroupSet, error) {
	u, _ := auth.UserFromContext(ctx)
	if u.ID == "u-b" {
		return GroupSet{Direct: []string{"g-b"}, Visible: []string{"g-b"}}, nil
	}
	return GroupSet{Direct: []string{"g-a"}, Visible: []string{"g-a"}}, nil
}

func scopeUserCtx(id string) context.Context {
	return auth.WithUser(context.Background(), auth.User{ID: id, Kind: "human"})
}

// newScopedFileSchema builds the scoped file schema over one confirmed file
// in group B, with scoped hooks wired to scopeGroupsByUser.
func newScopedFileSchema(t *testing.T, hooks *Hooks) (graphql.Schema, *stubSource) {
	t.Helper()
	s := parseSchema(t, scopedFileDSL)
	store, _ := newTestStorage(t)
	src := &stubSource{rows: map[string][]map[string]any{
		"SecureFiles": {{
			"id":           "file-b1",
			"group_id":     "g-b",
			"filename":     "secret.pdf",
			"mime_type":    "application/pdf",
			"storage_key":  "g-b/file-b1",
			"size_bytes":   11,
			"confirmed_at": "2026-01-01T00:00:00Z",
		}},
		"Groups": {},
	}}
	if hooks == nil {
		hooks = NewHooks()
	}
	RegisterScopedHooks(s, hooks, scopeGroupsByUser)
	gqlSchema, err := BuildGraphQLSchemaWithStorages(s, src, nil, hooks, FileStorages{
		"SecureFiles": {"local": store},
	})
	if err != nil {
		t.Fatalf("BuildGraphQLSchemaWithStorages: %v", err)
	}
	return gqlSchema, src
}

func downloadURLResult(gqlSchema graphql.Schema, ctx context.Context, id string) (string, string) {
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		Context:       ctx,
		RequestString: `{ secureFilesDownloadURL(id: "` + id + `") }`,
	})
	url := ""
	if data, _ := res.Data.(map[string]any); data != nil {
		url, _ = data["secureFilesDownloadURL"].(string)
	}
	errText := ""
	for _, e := range res.Errors {
		errText += e.Message + "; "
	}
	return url, errText
}

// TestDownloadURL_ScopeEnforced is the regression test for the download-link
// gap: the field that mints a presigned URL for a file id must resolve the
// row through the same permission and scope path as the table's by-id read.
// A caller scoped to group A who learns the id of a group B file gets the
// same "not found" a missing id gets — never a link. A caller in group B
// still gets a link.
func TestDownloadURL_ScopeEnforced(t *testing.T) {
	gqlSchema, _ := newScopedFileSchema(t, nil)

	// Out-of-scope caller: no link, "not found" — indistinguishable from a
	// missing id, so the field never confirms that an id exists.
	if url, errText := downloadURLResult(gqlSchema, scopeUserCtx("u-a"), "file-b1"); url != "" || !strings.Contains(errText, "not found") {
		t.Errorf("out-of-scope download: got url=%q err=%q, want no url and a not-found error", url, errText)
	}

	// Missing id: the same "not found" answer.
	if url, errText := downloadURLResult(gqlSchema, scopeUserCtx("u-a"), "00000000-0000-4000-8000-000000000099"); url != "" || !strings.Contains(errText, "not found") {
		t.Errorf("missing-id download: got url=%q err=%q, want no url and a not-found error", url, errText)
	}

	// In-scope caller: still gets a link.
	if url, errText := downloadURLResult(gqlSchema, scopeUserCtx("u-b"), "file-b1"); url == "" || errText != "" {
		t.Errorf("in-scope download: got url=%q err=%q, want a link and no error", url, errText)
	}
}

// errDownloadScopeTestDeny stands in for the permissions engine's read
// denial (no `read` grant on the table).
var errDownloadScopeTestDeny = errors.New("not authorized to read SecureFiles")

// TestDownloadURL_PermissionDeniedIsNotFound pins the permission half of the
// same path: when the table read hook refuses (no `read` grant), the field
// answers "not found" rather than leaking the denial reason or the row.
func TestDownloadURL_PermissionDeniedIsNotFound(t *testing.T) {
	hooks := NewHooks()
	hooks.BeforeRead("SecureFiles", func(_ context.Context, _ ir.TableDef, _ any) error {
		return errDownloadScopeTestDeny
	})
	gqlSchema, _ := newScopedFileSchema(t, hooks)

	if url, errText := downloadURLResult(gqlSchema, scopeUserCtx("u-b"), "file-b1"); url != "" || !strings.Contains(errText, "not found") {
		t.Errorf("permission-denied download: got url=%q err=%q, want no url and a not-found error", url, errText)
	}
}
