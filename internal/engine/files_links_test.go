package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/internal/storage"
)

// linkSchema is fileDSL over a local storage holding nothing.
func linkSchema(t *testing.T, store storage.Storage) (graphql.Schema, *stubSource) {
	t.Helper()
	src := &stubSource{rows: map[string][]map[string]any{"Attachments": {}, "Tickets": {{"id": "00000000-0000-4000-8000-000000000001"}}}}
	sch, err := BuildGraphQLSchemaWithStorages(parseSchema(t, fileDSL), src, nil, nil, FileStorages{"Attachments": {"local": store}})
	if err != nil {
		t.Fatal(err)
	}
	return sch, src
}

func runDoc(sch graphql.Schema, doc string) (map[string]any, error) {
	res := graphql.Do(graphql.Params{Schema: sch, Context: context.Background(), RequestString: doc})
	if len(res.Errors) > 0 {
		return nil, res.Errors[0]
	}
	out, _ := res.Data.(map[string]any)
	return out, nil
}

func requestDoc(args string) string {
	return `mutation { requestUploadAttachments(input: {filename: "a.png", mimeType: "image/png", sizeBytes: 3,
		ticketId: "00000000-0000-4000-8000-000000000001"}` + args + `) { id presignedURL expiresAt } }`
}

// ttlOf is how much longer a local link says it works.
func ttlOf(t *testing.T, link string) time.Duration {
	t.Helper()
	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	exp, err := strconv.ParseInt(u.Query().Get("exp"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return time.Until(time.Unix(exp, 0))
}

func put(t *testing.T, link, body string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPut, link, strings.NewReader(body))
	req.Header.Set("Content-Type", "image/png")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

// TestLinksExpireWhenAsked: expiresIn shortens both kinds of link and can never
// lengthen one; without it nothing changes for a caller that predates it.
func TestLinksExpireWhenAsked(t *testing.T) {
	store, _ := newTestStorage(t)
	sch, _ := linkSchema(t, store)
	near := func(what, link string, want time.Duration) {
		t.Helper()
		if got := ttlOf(t, link); got > want || got < want-5*time.Second {
			t.Errorf("%s: works for %v, want %v", what, got, want)
		}
	}
	for args, want := range map[string]time.Duration{"": time.Hour, ", expiresIn: 60": time.Minute, ", expiresIn: 3600": time.Hour} {
		out, err := runDoc(sch, requestDoc(args))
		if err != nil {
			t.Fatal(err)
		}
		up := out["requestUploadAttachments"].(map[string]any)
		near("upload"+args, up["presignedURL"].(string), want)
		out, err = runDoc(sch, fmt.Sprintf(`{ attachmentsDownloadURL(id: %q%s) }`, up["id"], args))
		if err != nil {
			t.Fatal(err)
		}
		near("download"+args, out["attachmentsDownloadURL"].(string), want)
	}
	for _, n := range []string{"0", "-1", "3601", "86400"} {
		if _, err := runDoc(sch, requestDoc(", expiresIn: "+n)); err == nil {
			t.Errorf("an upload link of %s seconds was made", n)
		}
		if _, err := runDoc(sch, `{ attachmentsDownloadURL(id: "x", expiresIn: `+n+`) }`); err == nil || !strings.Contains(err.Error(), "expiresIn") {
			t.Errorf("a download link of %s seconds: %v", n, err)
		}
	}
	out, err := runDoc(sch, requestDoc(", expiresIn: 1"))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2100 * time.Millisecond)
	if code := put(t, out["requestUploadAttachments"].(map[string]any)["presignedURL"].(string), "abc"); code != http.StatusUnauthorized {
		t.Errorf("PUT to an expired link answered %d", code)
	}
}

// stuckStore refuses to delete.
type stuckStore struct{ storage.Storage }

func (stuckStore) Delete(context.Context, string) error { return errors.New("backend down") }

// TestDeletePurgesOnlyWhenAsked: purge takes the bytes with the row, a delete
// without it leaves them as it always has, and a purge that fails keeps the row.
func TestDeletePurgesOnlyWhenAsked(t *testing.T) {
	store, _ := newTestStorage(t)
	upload := func(sch graphql.Schema) (id, link string) {
		t.Helper()
		out, err := runDoc(sch, requestDoc(""))
		if err != nil {
			t.Fatal(err)
		}
		up := out["requestUploadAttachments"].(map[string]any)
		if code := put(t, up["presignedURL"].(string), "abc"); code != http.StatusOK {
			t.Fatalf("PUT answered %d", code)
		}
		id = up["id"].(string)
		if out, err = runDoc(sch, fmt.Sprintf(`{ attachmentsDownloadURL(id: %q) }`, id)); err != nil {
			t.Fatal(err)
		}
		return id, out["attachmentsDownloadURL"].(string)
	}
	fetch := func(link string) (int, string) {
		t.Helper()
		res, err := http.Get(link)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	for args, want := range map[string]int{"": 200, ", purge: false": 200, ", purge: true": 404} {
		sch, src := linkSchema(t, store)
		id, link := upload(sch)
		if _, err := runDoc(sch, fmt.Sprintf(`mutation { deleteAttachments(id: %q%s) }`, id, args)); err != nil {
			t.Fatal(err)
		}
		if code, _ := fetch(link); code != want {
			t.Errorf("after deleteAttachments%s the bytes answer %d, want %d", args, code, want)
		}
		if n := len(src.rows["Attachments"]); n != 0 {
			t.Errorf("deleteAttachments%s left %d rows", args, n)
		}
	}
	sch, src := linkSchema(t, stuckStore{store})
	id, link := upload(sch)
	if _, err := runDoc(sch, fmt.Sprintf(`mutation { deleteAttachments(id: %q, purge: true) }`, id)); err == nil {
		t.Error("a failed purge was reported as done")
	}
	if code, body := fetch(link); code != 200 || body != "abc" || len(src.rows["Attachments"]) != 1 {
		t.Errorf("a failed purge: %d %q, %d rows; want everything kept", code, body, len(src.rows["Attachments"]))
	}
	// Only file tables have bytes to purge.
	if _, err := runDoc(sch, `mutation { deleteTickets(id: "00000000-0000-4000-8000-000000000001", purge: true) }`); err == nil {
		t.Error("deleteTickets takes purge")
	}
}
