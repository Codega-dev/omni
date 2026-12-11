package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.com/omni/plugin"
)

// fakeGraphQL serves canned omni responses by matching on the query
// document. Every case the resolver exercises gets one entry; anything
// unmatched is a test failure, not an empty page — silent empties would
// pass through FindOrLink as "no user" and hide wiring bugs.
type fakeGraphQL struct {
	t       *testing.T
	byMatch map[string]string // substring of query -> data JSON
}

func (f *fakeGraphQL) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query string `json:"query"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		f.t.Errorf("decode gql request: %v", err)
	}
	for match, data := range f.byMatch {
		if strings.Contains(req.Query, match) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":` + data + `}`))
			return
		}
	}
	f.t.Errorf("unmatched query: %s", req.Query)
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write([]byte(`{"errors":[{"message":"unmatched"}]}`))
}

// testEngine wires handlers against the fake: linked identity
// (google,sub-1) -> user u-1, plain signup rules allow *@example.com.
func testEngine(t *testing.T, fake *fakeGraphQL) (*engine, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	p, err := plugin.New(plugin.Credentials{Endpoint: srv.URL, APIKey: "test-key"})
	if err != nil {
		t.Fatalf("plugin.New: %v", err)
	}
	reg := NewRegistry()
	eng := &engine{registry: reg, resolver: NewResolver(p)}
	eng.email = newEmailDriver(Config{OTP: TTLConfig{TTL: time.Minute, Length: 6, MaxAttempts: 5}},
		func(_ context.Context, _, _, _ string) error { return nil })
	eng.email.resendInterval = 0 // tests control timing explicitly
	reg.Add("email", eng.email)
	reg.Add("google", &stubDriver{name: "google", typ: ConnOIDC, reason: "test"})
	return eng, srv
}

func TestResolveLinkedIdentity(t *testing.T) {
	fake := &fakeGraphQL{t: t, byMatch: map[string]string{
		"oAuthIdentities": `{"oAuthIdentities":[{"user":{"id":"u-1","kind":"human"}}]}`,
	}}
	eng, _ := testEngine(t, fake)
	raw, err := eng.resolve(context.Background(), []byte(
		`{"provider":"google","subject":"sub-1","email":"a@example.com","verified":true}`))
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	var out struct {
		UserID string `json:"user_id"`
		Kind   string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.UserID != "u-1" || out.Kind != "human" {
		t.Fatalf("resolve = %s, %v", raw, err)
	}
}

func TestResolveRejectsBadInput(t *testing.T) {
	fake := &fakeGraphQL{t: t, byMatch: map[string]string{}}
	eng, _ := testEngine(t, fake)
	for _, body := range []string{
		`not json`,
		`{"provider":"","subject":"s","email":"a@b.c","verified":true}`,
		`{"provider":"google","subject":"s","email":"a@b.c","verified":false}`,
		`{"provider":"nosuch","subject":"s","email":"a@b.c","verified":true}`,
	} {
		if _, err := eng.resolve(context.Background(), []byte(body)); err == nil {
			t.Errorf("resolve(%s) must fail", body)
		}
	}
}

func TestResolveGatedAutoCreateDenied(t *testing.T) {
	fake := &fakeGraphQL{t: t, byMatch: map[string]string{
		// No link, no user, and the domain is denied.
		"oAuthIdentities": `{"oAuthIdentities":[]}`,
		"users(":          `{"users":[]}`,
		"signupRules":     `{"signupRules":[{"effect":"deny","domain":"*","roleId":null,"group":null}]}`,
	}}
	eng, _ := testEngine(t, fake)
	if _, err := eng.resolve(context.Background(), []byte(
		`{"provider":"google","subject":"new","email":"new@evil.example","verified":true}`)); err == nil {
		t.Fatal("denied domain must not resolve")
	}
}

func TestEmailCompleteRoundTrip(t *testing.T) {
	fake := &fakeGraphQL{t: t, byMatch: map[string]string{
		"oAuthIdentities":       `{"oAuthIdentities":[]}`,
		"users(":                `{"users":[{"id":"u-9","kind":"human"}]}`,
		"createOAuthIdentities": `{"createOAuthIdentities":{"id":"oi-1"}}`,
		"memberships(":          `{"memberships":[]}`,
	}}
	eng, _ := testEngine(t, fake)
	var lastText string
	eng.email.sender = func(_ context.Context, _, _ string, text string) error { lastText = text; return nil }
	if _, err := eng.emailStart(context.Background(), []byte(`{"email":"gina@example.com"}`)); err != nil {
		t.Fatalf("emailStart: %v", err)
	}
	if _, err := eng.emailComplete(context.Background(),
		[]byte(`{"email":"gina@example.com","code":"000000"}`)); err == nil {
		t.Fatal("wrong code must fail")
	}
	code := extractCode(t, lastText)
	raw, err := eng.emailComplete(context.Background(), []byte(
		`{"email":"gina@example.com","code":"`+code+`"}`))
	if err != nil {
		t.Fatalf("emailComplete: %v", err)
	}
	var out struct {
		UserID string `json:"user_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.UserID != "u-9" {
		t.Fatalf("emailComplete = %s, %v", raw, err)
	}
}

// extractCode fishes the 6-digit code out of the rendered message —
// the test's stand-in for the user's inbox.
func extractCode(t *testing.T, text string) string {
	t.Helper()
	for _, field := range strings.Fields(text) {
		digits := strings.Trim(field, ".")
		if len(digits) != 6 {
			continue
		}
		ok := true
		for _, r := range digits {
			if r < '0' || r > '9' {
				ok = false
			}
		}
		if ok {
			return digits
		}
	}
	t.Fatalf("no code in %q", text)
	return ""
}

func TestDescribeListsConnections(t *testing.T) {
	fake := &fakeGraphQL{t: t, byMatch: map[string]string{}}
	eng, _ := testEngine(t, fake)
	raw, err := eng.describe(context.Background(), nil)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	var out struct {
		Connections []Connection `json:"connections"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Connections) != 2 {
		t.Fatalf("describe = %s, %v", raw, err)
	}
}

func TestBuildEngineNeedsDrivers(t *testing.T) {
	p, err := plugin.New(plugin.Credentials{Endpoint: "http://localhost:9/query", APIKey: "x"})
	if err != nil {
		t.Fatalf("plugin.New: %v", err)
	}
	cfg := Config{Endpoint: "http://localhost:9/query", Drivers: ""}
	if _, reason := buildEngine(context.Background(), p, cfg, cfg.Endpoint, "x"); reason == "" {
		t.Fatal("zero usable drivers must report unconfigured")
	}
	cfg.Drivers = "email"
	eng, reason := buildEngine(context.Background(), p, cfg, "http://localhost:9/query", "x")
	if reason != "" || eng == nil || eng.email == nil {
		t.Fatalf("email-only config must build: %q", reason)
	}
}

// An email identity is proven by a code, so resolve must never accept one
// from a caller; otherwise a forged "verified" email links straight in.
func TestResolveRefusesEmailProvider(t *testing.T) {
	eng, _ := testEngine(t, &fakeGraphQL{t: t, byMatch: map[string]string{}})
	_, err := eng.resolve(context.Background(), []byte(
		`{"provider":"email","subject":"me@evil.example","email":"victim@example.com","verified":true}`))
	if err == nil {
		t.Fatal("resolve accepted a caller-asserted email identity")
	}
}

// linkingEngine answers "no link yet, one existing user" for any identity,
// with user kind and root membership set by the caller.
func linkingEngine(t *testing.T, kind string, rootMember bool) *engine {
	t.Helper()
	memberships := `{"memberships":[]}`
	if rootMember {
		memberships = `{"memberships":[{"group":{"path":"system"}}]}`
	}
	eng, _ := testEngine(t, &fakeGraphQL{t: t, byMatch: map[string]string{
		"oAuthIdentities(":       `{"oAuthIdentities":[]}`,
		"users(":                 `{"users":[{"id":"u-admin","kind":"` + kind + `"}]}`,
		"memberships(":           memberships,
		"createOAuthIdentities(": `{"createOAuthIdentities":{"id":"oi-1"}}`,
	}})
	eng.registry.Add("corp", &oidcDriver{name: "corp", spec: oidcProviderSpec{Name: "corp", LinkByEmail: true}})
	return eng
}

// Regression: any configured provider that asserted a verified email took
// over the existing account with that address, admins and plugin service
// accounts included.
func TestResolveEmailLinkingNeedsTrust(t *testing.T) {
	body := func(provider string) []byte {
		return []byte(`{"provider":"` + provider + `","subject":"s-1","email":"Admin@Example.com","verified":true}`)
	}
	ctx := context.Background()

	if _, err := linkingEngine(t, "human", false).resolve(ctx, body("google")); !errors.Is(err, errSSONotAllowed) {
		t.Errorf("a provider without link_by_email linked an existing account: %v", err)
	}
	raw, err := linkingEngine(t, "human", false).resolve(ctx, body("corp"))
	if err != nil || !strings.Contains(string(raw), "u-admin") {
		t.Errorf("a trusted provider must link an ordinary account: %s, %v", raw, err)
	}
	if _, err := linkingEngine(t, "plugin", false).resolve(ctx, body("corp")); !errors.Is(err, errSSONotAllowed) {
		t.Errorf("a plugin service account was linked by email: %v", err)
	}
	if _, err := linkingEngine(t, "human", true).resolve(ctx, body("corp")); !errors.Is(err, errSSONotAllowed) {
		t.Errorf("a root-group member was linked by email: %v", err)
	}
}

// A provider the plugin has no driver for is the server's to resolve.
func TestResolveUnknownProviderIsUnsupported(t *testing.T) {
	eng, _ := testEngine(t, &fakeGraphQL{t: t, byMatch: map[string]string{}})
	_, err := eng.resolve(context.Background(), []byte(
		`{"provider":"okta","subject":"s","email":"a@example.com","verified":true}`))
	var coded *plugin.CodedError
	if !errors.As(err, &coded) || coded.Code != plugin.CodeUnsupported {
		t.Errorf("err = %v, want an UNSUPPORTED refusal", err)
	}
}
