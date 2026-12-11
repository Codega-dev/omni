package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.com/omni/internal/auth"
)

const audienceTestResource = "https://omni.example.com/mcp"

// audienceRig holds an authenticator and the two credentials under test: an
// access token minted as /oauth/token mints it, and a session JWT.
type audienceRig struct {
	a              *auth.Authenticator
	oauth, session string
}

func newAudienceRig(t *testing.T) audienceRig {
	t.Helper()
	iss := auth.NewIssuer([]byte("test-secret"), time.Hour)
	u := auth.User{ID: "u-alice", PermissionVersion: 3, Kind: "human"}
	access, err := iss.IssueFor(auth.User{ID: u.ID, PermissionVersion: 3, Kind: "human", Client: "Claude Code"}, oauthAccessTTL, audienceTestResource)
	if err != nil {
		t.Fatal(err)
	}
	session, err := iss.Issue(u)
	if err != nil {
		t.Fatal(err)
	}
	versions := func(context.Context, string) (int, error) { return 3, nil }
	return audienceRig{a: auth.NewAuthenticator(iss, versions, nil), oauth: access, session: session}
}

func bearerReq(method, path, body, token string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

func TestOAuthTokenWorksOnlyOnMCP(t *testing.T) {
	g := newAudienceRig(t)
	reached := func(h http.Handler, r *http.Request) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })

	// /mcp: tools/list succeeds with either credential.
	mcpH := g.a.MiddlewareFor(audienceTestResource)(mcpHandler(mcpServer(&mcpTools{guide: mcpGuide}, mcpResources())))
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	for name, tok := range map[string]string{"oauth": g.oauth, "session": g.session} {
		if c := reached(mcpH, bearerReq("POST", "/mcp", list, tok)); c != 200 {
			t.Errorf("/mcp tools/list with %s token: %d", name, c)
		}
	}

	// Every other mount uses Middleware: the OAuth token is refused, the
	// session JWT still passes.
	for _, path := range []string{"/query", "/plugin/handler", "/auth/keys"} {
		h := g.a.Middleware(ok)
		if c := reached(h, bearerReq("POST", path, "", g.oauth)); c != 401 {
			t.Errorf("%s with OAuth token: %d, want 401", path, c)
		}
		if c := reached(h, bearerReq("POST", path, "", g.session)); c != 200 {
			t.Errorf("%s with session JWT: %d, want 200", path, c)
		}
	}

	// GET /oauth/grants.
	rig := newOAuthRig(t)
	grants := g.a.Middleware(http.HandlerFunc(grantsHandler{rig.o}.list))
	if c := reached(grants, bearerReq("GET", "/oauth/grants", "", g.oauth)); c != 401 {
		t.Errorf("/oauth/grants with OAuth token: %d, want 401", c)
	}
	if c := reached(grants, bearerReq("GET", "/oauth/grants", "", g.session)); c != 200 {
		t.Errorf("/oauth/grants with session JWT: %d, want 200", c)
	}
}

// The schema gate authenticates a second time. Over /mcp the request in the
// tool context carries the accepted audience, so schema_plan passes the gate;
// over POST /schema/plan the same token is refused.
func TestOAuthTokenSchemaGate(t *testing.T) {
	g := newAudienceRig(t)
	newSS := func() *schemaServer {
		ss := withGroupFragments(groupTestServer(auth.User{}, map[string]bool{"system.acme": true}, "role-acme"), "acme:G")
		ss.authenticate = g.a.Authenticate
		return ss
	}

	planned := false
	tools := &mcpTools{guide: mcpGuide, schema: newSS(),
		plan: func(ctx context.Context, c schemaCaller, req schemaRequest) (schemaResponse, *schemaFailure) {
			planned = true
			return schemaResponse{}, nil
		}}
	mcpH := g.a.MiddlewareFor(audienceTestResource)(mcpHandler(mcpServer(tools, mcpResources())))
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"schema_plan","arguments":{"dsl":"table acme_X { id uuid pk }","fragment":"acme"}}}`
	for name, tok := range map[string]string{"oauth": g.oauth, "session": g.session} {
		planned = false
		w := httptest.NewRecorder()
		mcpH.ServeHTTP(w, bearerReq("POST", "/mcp", call, tok))
		if w.Code != 200 || !planned {
			t.Errorf("schema_plan over /mcp with %s token: code %d planned=%v body %s", name, w.Code, planned, w.Body)
		}
	}

	w := httptest.NewRecorder()
	newSS().handlePlan(w, bearerReq("POST", "/schema/plan", `{"dsl":"table acme_X { id uuid pk }","fragment":"acme"}`, g.oauth))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("POST /schema/plan with OAuth token: %d, want 401", w.Code)
	}
}
