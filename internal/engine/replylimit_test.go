package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/internal/auth"
)

const replyLimitDSL = `
table Things {
  id uuid pk
}
`

const replyLimitQuery = `{ big }`

// bigReply is the 5000-byte string the test resolver returns, so a reply is
// well over any limit the tests set.
var bigReply = strings.Repeat("x", 5000)

// newReplyLimitEngine builds an engine whose schema has one extra query
// field, big, returning a long string. No database is involved.
func newReplyLimitEngine(t *testing.T) *Engine {
	t.Helper()
	eng, err := New(Config{
		IR: parseSchema(t, replyLimitDSL),
		ExtraQueries: graphql.Fields{
			"big": &graphql.Field{
				Type: graphql.String,
				Resolve: func(graphql.ResolveParams) (any, error) {
					return bigReply, nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return eng
}

// postQuery sends query through eng.HTTPHandler and returns the recorder.
func postQuery(t *testing.T, eng *Engine, ctx context.Context, query string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{"query": query})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	r := httptest.NewRequest(http.MethodPost, "/query", bytes.NewReader(body))
	if ctx != nil {
		r = r.WithContext(ctx)
	}
	w := httptest.NewRecorder()
	eng.HTTPHandler().ServeHTTP(w, r)
	return w
}

// encodedReply is the bytes json.Encoder produces for the engine's own result
// of query, the reply HTTPHandler sends when nothing is refused.
func encodedReply(t *testing.T, eng *Engine, query string) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(eng.Execute(context.Background(), query, nil)); err != nil {
		t.Fatalf("encode expected reply: %v", err)
	}
	return buf.Bytes()
}

func TestHTTPHandlerReplyTooLarge(t *testing.T) {
	eng := newReplyLimitEngine(t)
	eng.SetQueryReplyLimit(1000)

	w := postQuery(t, eng, nil, replyLimitQuery)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	body := w.Body.Bytes()
	if len(body) >= 1000 {
		t.Fatalf("body is %d bytes, want fewer than 1000", len(body))
	}
	var got struct {
		Data   any `json:"data"`
		Errors []struct {
			Message    string         `json:"message"`
			Extensions map[string]any `json:"extensions"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("body is not valid JSON: %v (%q)", err, body)
	}
	if got.Data != nil {
		t.Fatalf("data = %v, want null", got.Data)
	}
	if len(got.Errors) != 1 {
		t.Fatalf("errors = %d, want exactly 1", len(got.Errors))
	}
	if msg := got.Errors[0].Message; !strings.Contains(msg, "reply is larger than the 1000 byte limit") {
		t.Fatalf("message = %q, want it to contain %q", msg, "reply is larger than the 1000 byte limit")
	}
	if code := got.Errors[0].Extensions["code"]; code != "REPLY_TOO_LARGE" {
		t.Fatalf("extensions.code = %v, want REPLY_TOO_LARGE", code)
	}
	if limit := got.Errors[0].Extensions["limit"]; limit != float64(1000) {
		t.Fatalf("extensions.limit = %v, want 1000", limit)
	}
}

func TestHTTPHandlerReplyUnderLimit(t *testing.T) {
	eng := newReplyLimitEngine(t)
	eng.SetQueryReplyLimit(1 << 20)

	w := postQuery(t, eng, nil, replyLimitQuery)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if want := encodedReply(t, eng, replyLimitQuery); !bytes.Equal(w.Body.Bytes(), want) {
		t.Fatalf("body = %q, want %q", w.Body.Bytes(), want)
	}
}

func TestHTTPHandlerNoLimitUnchanged(t *testing.T) {
	eng := newReplyLimitEngine(t)

	w := postQuery(t, eng, nil, replyLimitQuery)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if w.Body.Len() <= 1000 {
		t.Fatalf("body is %d bytes, want over 1000 for this test", w.Body.Len())
	}
	if want := encodedReply(t, eng, replyLimitQuery); !bytes.Equal(w.Body.Bytes(), want) {
		t.Fatalf("body = %q, want %q", w.Body.Bytes(), want)
	}
}

func TestHTTPHandlerReplyTooLargeLogs(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	eng := newReplyLimitEngine(t)
	eng.SetQueryReplyLimit(1000)

	query := replyLimitQuery + " # " + strings.Repeat("y", 250)
	if len(query) <= 200 {
		t.Fatalf("query is %d characters, want over 200", len(query))
	}
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u-reply-1"})
	w := postQuery(t, eng, ctx, query)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}

	lines := strings.Split(strings.TrimRight(logs.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want exactly 1: %q", len(lines), logs.String())
	}
	line := lines[0]
	if !strings.Contains(line, "u-reply-1") {
		t.Fatalf("log line = %q, want it to hold the user id", line)
	}
	if !strings.Contains(line, "1000") {
		t.Fatalf("log line = %q, want it to hold the limit", line)
	}
	prefix := []byte(query)[:200]
	if !strings.Contains(line, string(prefix)) {
		t.Fatalf("log line = %q, want it to hold the query's first 200 characters", line)
	}
	if strings.Contains(line, string([]byte(query)[:201])) {
		t.Fatalf("log line = %q, want it not to hold the query's first 201 characters", line)
	}
}
