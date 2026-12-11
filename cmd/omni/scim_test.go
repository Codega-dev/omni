package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/pluginproto"
)

// stubRow is a scripted pgx.Row.
type stubRow struct {
	scan func(dest ...any) error
}

func (r stubRow) Scan(dest ...any) error { return r.scan(dest...) }

func rowOf(vals ...any) pgx.Row {
	return stubRow{scan: func(dest ...any) error {
		for i := range dest {
			if i >= len(vals) {
				break
			}
			if s, ok := dest[i].(*string); ok {
				*s, _ = vals[i].(string)
			}
		}
		return nil
	}}
}

func rowErr(err error) pgx.Row {
	return stubRow{scan: func(...any) error { return err }}
}

// stubUserStore serves the SCIM route's principal lookup.
type stubUserStore struct {
	email, kind string
	err         error
}

func (s stubUserStore) QueryRow(_ context.Context, _ string, _ ...any) pgx.Row {
	if s.err != nil {
		return rowErr(s.err)
	}
	return rowOf(s.email, s.kind)
}

func (s stubUserStore) Exec(_ context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	return pgconn.NewCommandTag("SELECT 0"), nil
}

// stubDispatcher records the dispatch and answers scripted.
type stubDispatcher struct {
	handler  string
	identity pluginproto.Identity
	body     json.RawMessage
	raw      json.RawMessage
	err      error
}

func (s *stubDispatcher) Dispatch(_ context.Context, handler string, identity pluginproto.Identity, _ pluginproto.Quota, _ pluginproto.Quota, body json.RawMessage) (json.RawMessage, error) {
	s.handler, s.identity, s.body = handler, identity, body
	return s.raw, s.err
}

func scimRouteRequest(t *testing.T, h *scimHandler, user *auth.User, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *strings.Reader
	if body == "" {
		rdr = strings.NewReader("")
	} else {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, rdr)
	if user != nil {
		req = req.WithContext(auth.WithUser(req.Context(), *user))
	}
	rec := httptest.NewRecorder()
	h.serve(rec, req)
	return rec
}

func mustSCIMError(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) map[string]any {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body %s)", rec.Code, wantStatus, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/scim+json" {
		t.Fatalf("content-type = %q, want application/scim+json", ct)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	schemas, _ := body["schemas"].([]any)
	if len(schemas) == 0 || schemas[0] != "urn:ietf:params:scim:api:messages:2.0:Error" {
		t.Fatalf("not an Error resource: %v", body)
	}
	return body
}

func TestSCIMRouteRejectsNonSCIMPrincipal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store stubUserStore
		user  *auth.User
	}{
		{"human bearer", stubUserStore{email: "bob@example.com", kind: "human"}, &auth.User{ID: "u1", Kind: "human"}},
		{"other plugin bearer", stubUserStore{email: "plugin:git@localhost", kind: "plugin"}, &auth.User{ID: "u2", Kind: "plugin"}},
		{"identity-less bearer", stubUserStore{}, &auth.User{Kind: "human"}},
		{"no credential", stubUserStore{email: "scim:entra@localhost", kind: "plugin"}, nil},
		{"unknown user", stubUserStore{err: errors.New("no rows")}, &auth.User{ID: "u9", Kind: "plugin"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &scimHandler{pool: tc.store, dispatch: &stubDispatcher{}}
			rec := scimRouteRequest(t, h, tc.user, "GET", "/scim/v2/Users", "")
			mustSCIMError(t, rec, http.StatusForbidden)
		})
	}
}

func TestSCIMRouteDispatchesEnvelope(t *testing.T) {
	store := stubUserStore{email: "scim:entra@localhost", kind: "plugin"}
	disp := &stubDispatcher{raw: json.RawMessage(`{"status":201,"etag":"W/1","body":{"id":"u-1"}}`)}
	h := &scimHandler{pool: store, dispatch: disp}

	rec := scimRouteRequest(t, h, &auth.User{ID: "svc", Kind: "plugin"},
		"POST", "/scim/v2/Users/abc?count=10", `{"userName":"a@b.c"}`)
	if rec.Code != 201 {
		t.Fatalf("status = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/scim+json" {
		t.Fatalf("content-type = %q", ct)
	}
	if rec.Header().Get("ETag") != "W/1" {
		t.Fatalf("etag = %q", rec.Header().Get("ETag"))
	}
	if disp.handler != "auth.scim.request" {
		t.Fatalf("handler = %q", disp.handler)
	}
	if disp.identity.Kind != pluginproto.KindServer {
		t.Fatalf("identity = %+v, want the server identity", disp.identity)
	}
	var env scimRequest
	if err := json.Unmarshal(disp.body, &env); err != nil {
		t.Fatalf("envelope is not scimRequest: %v", err)
	}
	if env.Connection != "entra" || env.Method != "POST" || env.Path != "/Users/abc" ||
		env.Query != "count=10" || string(env.Body) != `{"userName":"a@b.c"}` {
		t.Fatalf("envelope = %+v", env)
	}
}

func TestSCIMRouteNoPluginIs503(t *testing.T) {
	h := &scimHandler{
		pool:     stubUserStore{email: "scim:entra@localhost", kind: "plugin"},
		dispatch: &stubDispatcher{err: engine.ErrNoHandler},
	}
	rec := scimRouteRequest(t, h, &auth.User{ID: "svc", Kind: "plugin"}, "GET", "/scim/v2/Users", "")
	mustSCIMError(t, rec, http.StatusServiceUnavailable)
}

func TestSCIMRouteBodies(t *testing.T) {
	newHandler := func() (*scimHandler, *stubDispatcher) {
		disp := &stubDispatcher{raw: json.RawMessage(`{"status":200,"body":{}}`)}
		return &scimHandler{pool: stubUserStore{email: "scim:entra@localhost", kind: "plugin"}, dispatch: disp}, disp
	}
	user := &auth.User{ID: "svc", Kind: "plugin"}

	h, _ := newHandler()
	rec := scimRouteRequest(t, h, user, "POST", "/scim/v2/Users", "{not json")
	mustSCIMError(t, rec, http.StatusBadRequest)

	h, disp := newHandler()
	disp.err = errors.New("boom")
	rec = scimRouteRequest(t, h, user, "GET", "/scim/v2/Users", "")
	mustSCIMError(t, rec, http.StatusInternalServerError)

	h, disp = newHandler()
	disp.raw = json.RawMessage(`{"status":0}`)
	rec = scimRouteRequest(t, h, user, "GET", "/scim/v2/Users", "")
	mustSCIMError(t, rec, http.StatusInternalServerError)

	h, _ = newHandler()
	rec = scimRouteRequest(t, h, user, "POST", "/scim/v2/Users", strings.Repeat("x", maxSCIMBody+1))
	mustSCIMError(t, rec, http.StatusRequestEntityTooLarge)
}

func TestSCIMConnectionFromEmail(t *testing.T) {
	for _, tc := range []struct {
		email, kind, want string
		ok                bool
	}{
		{"scim:entra@localhost", "plugin", "entra", true},
		{"scim:my-conn_2@localhost", "plugin", "my-conn_2", true},
		{"scim:entra@localhost", "human", "", false},
		{"bob@example.com", "human", "", false},
		{"plugin:git@localhost", "plugin", "", false},
		{"scim:bad name@localhost", "plugin", "", false},
		{"scim:@localhost", "plugin", "", false},
	} {
		got, ok := scimConnectionFromEmail(tc.email, tc.kind)
		if ok != tc.ok || got != tc.want {
			t.Errorf("scimConnectionFromEmail(%q, %q) = %q, %v; want %q, %v",
				tc.email, tc.kind, got, ok, tc.want, tc.ok)
		}
	}
}
