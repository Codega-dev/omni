package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNewClient_RejectsBadCredentials(t *testing.T) {
	if _, err := NewClient(Credentials{}); err == nil {
		t.Error("NewClient with empty credentials should error")
	}
}

func TestClient_Execute_HappyPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q, want Bearer test-key", got)
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"query":"{ users { id } }"`) {
			t.Errorf("request body missing query: %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data": {"users": [{"id": "u1"}]}}`))
	}))
	defer srv.Close()

	c, err := NewClient(Credentials{Endpoint: srv.URL, APIKey: "test-key"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	raw, err := c.Execute(context.Background(), "{ users { id } }", nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(string(raw), `"users"`) {
		t.Errorf("response data missing users: %s", raw)
	}
}

func TestClient_Execute_SingleGraphQLErrorIsTyped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errors": [{"message": "validation failed", "path": ["createTicket", "title"]}]}`))
	}))
	defer srv.Close()

	c, _ := NewClient(Credentials{Endpoint: srv.URL, APIKey: "k"})
	_, err := c.Execute(context.Background(), "x", nil)
	var ge *GraphQLError
	if !errors.As(err, &ge) {
		t.Fatalf("err is %T, want *GraphQLError", err)
	}
	if ge.Message != "validation failed" {
		t.Errorf("Message = %q", ge.Message)
	}
}

func TestClient_Execute_MultipleGraphQLErrorsAreTyped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errors": [{"message": "a"}, {"message": "b"}]}`))
	}))
	defer srv.Close()

	c, _ := NewClient(Credentials{Endpoint: srv.URL, APIKey: "k"})
	_, err := c.Execute(context.Background(), "x", nil)
	var ges GraphQLErrors
	if !errors.As(err, &ges) {
		t.Fatalf("err is %T, want GraphQLErrors", err)
	}
	if len(ges) != 2 {
		t.Errorf("got %d errors, want 2", len(ges))
	}
}

// refusedEndpoint returns an HTTP URL on a loopback port that nothing is
// listening on.
//
// **invariant:** a closed port the test just owned refuses at once, whereas
// a fixed low port such as :1 may be silently dropped and hang for the full
// client timeout.
func refusedEndpoint(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return "http://" + addr + "/dead"
}

func TestClient_Execute_NetworkFailureIsTransportError(t *testing.T) {
	assertTransportError := func(t *testing.T, endpoint string) {
		t.Helper()
		c, err := NewClient(Credentials{Endpoint: endpoint, APIKey: "k"})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err = c.Execute(ctx, "x", nil)
		// A deadline error also wraps into *TransportError, so a hang
		// must be rejected before the type assertion.
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Execute hung until the deadline: %v", err)
		}
		var te *TransportError
		if !errors.As(err, &te) {
			t.Fatalf("err is %T, want *TransportError", err)
		}
		if te.Op != "http" {
			t.Errorf("Op = %q, want http", te.Op)
		}
	}

	t.Run("refused", func(t *testing.T) {
		assertTransportError(t, refusedEndpoint(t))
	})

	t.Run("connection dropped", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
		}))
		defer srv.Close()

		assertTransportError(t, srv.URL)
	})
}

// TestClient_Execute_NetworkFailureReturnsPromptly is the regression test
// for bug 2a746d2c: the network-failure test dialled a port the host
// black-holed, so the dial waited out defaultHTTPTimeout.
func TestClient_Execute_NetworkFailureReturnsPromptly(t *testing.T) {
	c, err := NewClient(Credentials{Endpoint: refusedEndpoint(t), APIKey: "k"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err = c.Execute(ctx, "x", nil)
	elapsed := time.Since(start)
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Execute hung until the deadline: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Execute took %v, want at most 2s", elapsed)
	}
}

func TestClient_Mutation_DecodesIntoStruct(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data": {"createTicket": {"id": "t1", "title": "hello"}}}`))
	}))
	defer srv.Close()

	c, _ := NewClient(Credentials{Endpoint: srv.URL, APIKey: "k"})
	var out struct {
		CreateTicket struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"createTicket"`
	}
	if err := c.Mutation(context.Background(), `mutation { createTicket { id title } }`, nil, &out); err != nil {
		t.Fatalf("Mutation: %v", err)
	}
	if out.CreateTicket.ID != "t1" || out.CreateTicket.Title != "hello" {
		t.Errorf("Mutation result mismatch: %+v", out)
	}
}

func TestClient_Mutation_NilIntoStillCommits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data": {"x": 1}}`))
	}))
	defer srv.Close()

	c, _ := NewClient(Credentials{Endpoint: srv.URL, APIKey: "k"})
	if err := c.Mutation(context.Background(), `x`, nil, nil); err != nil {
		t.Fatalf("Mutation with nil into: %v", err)
	}
}

func TestClient_PassesVars(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string            `json:"query"`
			Variables map[string]string `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Variables["title"] != "abc" {
			t.Errorf("variables.title = %q, want abc", req.Variables["title"])
		}
		_, _ = w.Write([]byte(`{"data": null}`))
	}))
	defer srv.Close()

	c, _ := NewClient(Credentials{Endpoint: srv.URL, APIKey: "k"})
	_, _ = c.Execute(context.Background(), `mutation($title: String!) { x }`, map[string]any{"title": "abc"})
}
