package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni/plugin"
)

// canPerformServer fakes omni's canPerform: the bearer names a role of
// roles.txt, and each aliased field is that role's invoke grant. The plugin's
// own key may do everything, so an answer taken with it would show.
func canPerformServer(t *testing.T) (*plugin.Client, *[]string) {
	t.Helper()
	roles, _ := wikiRoles(t)
	field := regexp.MustCompile(`(\w+): canPerform\(resource: "handler:([\w.]+)", action: "invoke"(?:, groupId: "([\w-]+)")?\)`)
	var bearers []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		bearers = append(bearers, bearer)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		data := map[string]any{}
		for _, m := range field.FindAllStringSubmatch(req.Query, -1) {
			role := bearer
			if m[3] != "" { // a caller with roles in groups is "wiki_reader@docs wiki_editor@sops"
				role = roleIn(bearer, m[3])
			}
			data[m[1]] = bearer == "plugin-key" || roles[role][m[2]]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(ts.Close)
	c, err := plugin.NewClient(plugin.Credentials{Endpoint: ts.URL, APIKey: "plugin-key"})
	if err != nil {
		t.Fatal(err)
	}
	return c, &bearers
}

// TestAccess_AnswersTheCallersGrants proves wiki.access per role, on a store
// that can do everything and on one that only reads, always asking as the
// caller.
func TestAccess_AnswersTheCallersGrants(t *testing.T) {
	client, bearers := canPerformServer(t)
	full, _ := wtServer(t, map[string]string{"home.md": page("Home", "")})
	full.graph = client
	readOnly := &server{src: backend.NewServerContentSource(omniClient(t, "http://127.0.0.1:1", "key")), graph: client}

	// The editors' role publishes too (the day-one block in roles.txt).
	for _, c := range []struct {
		name, role string
		s          *server
		want       string
	}{
		{"reader", "wiki_reader", full, `{"read":true,"edit":false,"publish":false,"improve":false}`},
		{"editor", "wiki_editor", full, `{"read":true,"edit":true,"publish":true,"improve":false}`},
		{"publisher", "wiki_publisher", full, `{"read":true,"edit":true,"publish":true,"improve":false}`},
		{"no role", "nobody", full, `{"read":false,"edit":false,"publish":false,"improve":false}`},
		{"publisher, read-only store", "wiki_publisher", readOnly, `{"read":true,"edit":false,"publish":false,"improve":false}`},
	} {
		out, err := c.s.access(plugin.WithCallerToken(context.Background(), c.role), []byte(`{}`))
		if err != nil || string(out) != c.want {
			t.Errorf("%s: %s, err %v; want %s", c.name, out, err, c.want)
		}
		if got := (*bearers)[len(*bearers)-1]; got != c.role {
			t.Errorf("%s: asked with %q, want the caller's token", c.name, got)
		}
	}
}

// TestAccess_RefusesWithoutACaller proves nothing is sent, and nothing
// answered, for a request with no caller token.
func TestAccess_RefusesWithoutACaller(t *testing.T) {
	client, bearers := canPerformServer(t)
	_, err := (&server{graph: client}).access(context.Background(), []byte(`{}`))
	var ce *plugin.CodedError
	if !errors.As(err, &ce) || ce.Code != plugin.CodeNotAllowed {
		t.Fatalf("err = %v, want NOT_ALLOWED", err)
	}
	if len(*bearers) != 0 {
		t.Errorf("sent %d requests without a caller", len(*bearers))
	}
}
