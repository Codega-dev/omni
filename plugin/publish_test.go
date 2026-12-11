package plugin

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestPlugin_Publish_SendsMutation confirms Publish issues the `publish`
// mutation with the type + payload as variables and reports success.
func TestPlugin_Publish_SendsMutation(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data": {"publish": true}}`))
	}))
	defer srv.Close()

	p, err := New(Credentials{Endpoint: srv.URL, APIKey: "k"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := p.Publish(context.Background(), "chat.room42", map[string]any{"body": "hi"}); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	if !strings.Contains(gotBody, "publish(type: $type, payload: $payload)") {
		t.Errorf("request missing publish mutation: %s", gotBody)
	}
	if !strings.Contains(gotBody, `"chat.room42"`) || !strings.Contains(gotBody, `"body":"hi"`) {
		t.Errorf("request missing type/payload variables: %s", gotBody)
	}
}
