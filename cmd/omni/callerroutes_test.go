package main

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"example.com/omni/internal/auth"
)

// callerRoutes are the routes whose handlers read the caller with
// auth.UserFromContext. Each must mount behind authenticator.Middleware:
// without it no user is ever attached and every request is refused (the
// bug these routes shipped with), and under MiddlewareFor(DelegatedAudience)
// a plugin acting for a person could enable modules or decide access.
var callerRoutes = []string{"/plugins/enable", "/accessrequests/approve", "/accessrequests/deny", "/plugins/permissions/decide", "/apps/publish", "/access/explain",
	"POST /auth/sign/email/start", "POST /auth/sign/email/complete", "POST /auth/sign/oidc/start"}

// TestCallerRoutesMountBehindAuthenticator reads main.go's mounts: each
// caller route's handler chain contains authenticator.Middleware and never
// MiddlewareFor. Handler tests inject the user with auth.WithUser, so only
// this check sees the wiring that ships.
func TestCallerRoutesMountBehindAuthenticator(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	want := map[string]bool{}
	for _, r := range callerRoutes {
		want[r] = true
	}
	found := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || !isSelector(call.Fun, "http", "Handle") || len(call.Args) != 2 {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		route, err := strconv.Unquote(lit.Value)
		if err != nil || !want[route] {
			return true
		}
		found[route] = true
		plain, delegated := false, false
		ast.Inspect(call.Args[1], func(m ast.Node) bool {
			c, ok := m.(*ast.CallExpr)
			if !ok {
				return true
			}
			if isSelector(c.Fun, "authenticator", "Middleware") {
				plain = true
			}
			if isSelector(c.Fun, "authenticator", "MiddlewareFor") {
				delegated = true
			}
			return true
		})
		if !plain {
			t.Errorf("%s mounts without authenticator.Middleware: its handler reads the caller from the context and would refuse everyone", route)
		}
		if delegated {
			t.Errorf("%s mounts through authenticator.MiddlewareFor: a delegated token must not reach it", route)
		}
		return true
	})
	for _, r := range callerRoutes {
		if !found[r] {
			t.Errorf("no http.Handle(%q, ...) in main.go", r)
		}
	}
}

func isSelector(e ast.Expr, x, sel string) bool {
	s, ok := e.(*ast.SelectorExpr)
	if !ok || s.Sel.Name != sel {
		return false
	}
	id, ok := s.X.(*ast.Ident)
	return ok && id.Name == x
}

// callerRig is a real Authenticator with one credential per principal
// kind, so the route tests run the same authentication production does.
type callerRig struct {
	a     *auth.Authenticator
	creds map[string]string // principal → bearer
}

func newCallerRig(t *testing.T) callerRig {
	t.Helper()
	iss := auth.NewIssuer([]byte("test-secret-test-secret-test-sec"), time.Hour)
	keys := map[string]auth.User{
		"key-human":   {ID: "u-alice", Kind: "human"},
		"key-plugin":  {ID: "u-plugin", Kind: "plugin"},
		"key-service": {ID: "u-service", Kind: "service"},
	}
	lookup := func(_ context.Context, key string) (auth.User, error) {
		if u, ok := keys[key]; ok {
			return u, nil
		}
		return auth.User{}, errors.New("auth: unrecognised API key")
	}
	versions := func(context.Context, string) (int, error) { return 1, nil }
	delegated, err := iss.IssueDelegated(auth.User{ID: "u-alice", Kind: "human", PermissionVersion: 1}, "u-plugin", auth.DelegatedTTL)
	if err != nil {
		t.Fatal(err)
	}
	return callerRig{
		a: auth.NewAuthenticator(iss, versions, lookup),
		creds: map[string]string{
			"human":     "key-human",
			"plugin":    "key-plugin",
			"service":   "key-service",
			"bogus":     "bogus-token",
			"delegated": delegated,
		},
	}
}

// TestUnknownBearer401AtMiddleware: a token-shaped bearer matching no user
// is refused with 401 by the same authenticator fronting /query — there is
// no credential that authenticates without a user behind it anymore.
func TestUnknownBearer401AtMiddleware(t *testing.T) {
	rig := newCallerRig(t)
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	for _, cred := range []string{"", "bogus-token", "operator-token"} {
		w := post(rig.a.Middleware(ok), "/query", `{}`, cred)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("cred %q: code = %d, want 401", cred, w.Code)
		}
	}
	for _, cred := range []string{"human", "plugin", "service"} {
		w := post(rig.a.Middleware(ok), "/query", `{}`, rig.creds[cred])
		if w.Code != http.StatusOK {
			t.Errorf("cred %q: code = %d, want 200", cred, w.Code)
		}
	}
}

// arGate is a module gate that records whether it was consulted and
// answers allow for every check.
func arGate(called *bool, allow bool) *moduleGate {
	return &moduleGate{
		authorize: func(ctx context.Context, userID, resource, action, targetPath string) (bool, error) {
			*called = true
			return allow, nil
		},
		groupPath: func(ctx context.Context, groupID string) (string, error) {
			return "system.acme", nil
		},
	}
}

func post(h http.Handler, path, body, bearer string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// TestAccessDecisions_HumanOnly runs every access decision through the real
// authenticator: no credential, a token-shaped bearer matching no user,
// and a delegated token are 401 at the middleware; a plugin key and a
// service account are 403 before the request is read or the gate
// consulted, with a denied trail row; a signed-in person reaches the gate.
func TestAccessDecisions_HumanOnly(t *testing.T) {
	rig := newCallerRig(t)
	routes := []struct {
		path, body, event string
		build             func(*pluginStore, *moduleGate, adminAuditDB) http.Handler
	}{
		{"/accessrequests/approve", `{"id":"` + arTicket + `","mode":"membership"}`, "accessrequests.approve", accessRequestsApproveHandler},
		{"/accessrequests/deny", `{"id":"` + arTicket + `"}`, "accessrequests.deny", accessRequestsDenyHandler},
		{"/plugins/permissions/decide", `{"plugin":"git","decision":"approve","grants":[{"resource":"tickets","action":"read"}]}`, "plugin.permissions.decide", pluginPermissionsDecideHandler},
	}
	for _, rt := range routes {
		for _, tc := range []struct {
			who      string
			code     int
			gate     bool // the module gate is consulted
			auditRow bool // refuseNonHuman wrote a denied row
		}{
			{"", http.StatusUnauthorized, false, false},
			{"bogus", http.StatusUnauthorized, false, false},
			{"delegated", http.StatusUnauthorized, false, false},
			{"plugin", http.StatusForbidden, false, true},
			{"service", http.StatusForbidden, false, true},
			{"human", http.StatusForbidden, true, false},
		} {
			name := tc.who
			if name == "" {
				name = "none"
			}
			t.Run(rt.path+"/"+name, func(t *testing.T) {
				db := arRoleDB()
				audit := &recordingAdminDB{}
				called := false
				h := rig.a.Middleware(rt.build(newPluginStore(db, slog.Default()), arGate(&called, false), audit))
				w := post(h, rt.path, rt.body, rig.creds[tc.who])
				if w.Code != tc.code {
					t.Fatalf("code = %d, want %d (body %q)", w.Code, tc.code, w.Body.String())
				}
				if called != tc.gate {
					t.Errorf("gate consulted = %v, want %v", called, tc.gate)
				}
				if !tc.gate && len(db.stmts) != 0 {
					t.Errorf("refused caller ran store SQL: %v", db.kinds())
				}
				wrote := false
				for i, s := range audit.stmts {
					if strings.Contains(s, "INSERT INTO auditevents") && audit.args[i][3] == rt.event && audit.args[i][6] == "denied" {
						wrote = true
					}
				}
				want := tc.auditRow || (tc.gate && rt.path == "/plugins/permissions/decide") // it records a person's refusal too
				if wrote != want {
					t.Errorf("denied %s trail row written = %v, want %v", rt.event, wrote, want)
				}
			})
		}
	}
}

// TestAccessApprove_HumanThroughMiddleware pins the happy path end to
// end: a signed-in person with the grants approves a role request.
func TestAccessApprove_HumanThroughMiddleware(t *testing.T) {
	rig := newCallerRig(t)
	called := false
	h := rig.a.Middleware(accessRequestsApproveHandler(newPluginStore(arRoleDB(), slog.Default()), arGate(&called, true), &recordingAdminDB{}))
	w := post(h, "/accessrequests/approve", `{"id":"`+arTicket+`","mode":"membership"}`, rig.creds["human"])
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"approved":true`) {
		t.Fatalf("code = %d, body = %s", w.Code, w.Body.String())
	}
}

// TestModuleEnable_ThroughMiddleware: the group form of /plugins/enable
// behind the real authenticator: no credential and a delegated token are
// 401 at the middleware, and a signed-in person reaches the write-scope
// gate and enables the module.
func TestModuleEnable_ThroughMiddleware(t *testing.T) {
	rig := newCallerRig(t)
	body := `{"id":"accounting","group_id":"` + enableAcme + `"}`
	for _, tc := range []struct {
		who  string
		code int
		gate bool
	}{
		{"", http.StatusUnauthorized, false},
		{"bogus", http.StatusUnauthorized, false},
		{"delegated", http.StatusUnauthorized, false},
		{"human", http.StatusOK, true},
	} {
		called := false
		h := rig.a.Middleware(pluginEnableOrModuleHandler(&adminGate{}, newPluginStore(enableTestDB(), slog.Default()), nil, arGate(&called, true)))
		w := post(h, "/plugins/enable", body, rig.creds[tc.who])
		if w.Code != tc.code {
			t.Errorf("%q: code = %d, want %d (body %q)", tc.who, w.Code, tc.code, w.Body.String())
		}
		if called != tc.gate {
			t.Errorf("%q: gate consulted = %v, want %v", tc.who, called, tc.gate)
		}
	}
}
