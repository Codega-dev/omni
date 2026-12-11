package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"golang.org/x/oauth2"

	"example.com/omni/plugin"
)

func beginTestEngine(t *testing.T) *engine {
	t.Helper()
	p, err := plugin.New(plugin.Credentials{Endpoint: "http://localhost:9/query", APIKey: "x"})
	if err != nil {
		t.Fatalf("plugin.New: %v", err)
	}
	reg := NewRegistry()
	eng := &engine{registry: reg, resolver: NewResolver(p)}
	d := &oidcDriver{
		name:  "vault",
		spec:  oidcProviderSpec{Name: "vault", DisplayName: "Vault"},
		ready: true,
		oauthCfg: oauth2.Config{
			ClientID: "omni",
			Endpoint: oauth2.Endpoint{AuthURL: "https://vault.example/auth"},
			Scopes:   []string{"openid", "omni"},
		},
	}
	reg.Add("vault", d)
	reg.Add("email", &stubDriver{name: "email", typ: ConnEmail, reason: "test"})
	return eng
}

func TestOIDCBeginValidation(t *testing.T) {
	eng := beginTestEngine(t)
	ctx := context.Background()
	for _, body := range []string{
		`not json`,
		`{}`,
		`{"connection":"vault","state":"s","verifier":"v"}`,
	} {
		if _, err := eng.oidcBegin(ctx, []byte(body)); err == nil {
			t.Errorf("oidcBegin(%s) must fail", body)
		}
	}
	if _, err := eng.oidcBegin(ctx, []byte(
		`{"connection":"nosuch","state":"s","verifier":"v","redirect_url":"https://app.example/cb"}`)); !isUnsupported(err) {
		t.Errorf("unknown connection must be UNSUPPORTED, got %v", err)
	}
	if _, err := eng.oidcBegin(ctx, []byte(
		`{"connection":"email","state":"s","verifier":"v","redirect_url":"https://app.example/cb"}`)); !isUnsupported(err) {
		t.Errorf("non-OIDC connection must be UNSUPPORTED, got %v", err)
	}
}

func TestOIDCBeginReturnsConsentURL(t *testing.T) {
	eng := beginTestEngine(t)
	raw, err := eng.oidcBegin(context.Background(), []byte(
		`{"connection":"vault","state":"st-1","verifier":"verifier-value","redirect_url":"https://app.example/auth/vault/callback"}`))
	if err != nil {
		t.Fatalf("oidcBegin: %v", err)
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.URL == "" {
		t.Fatalf("oidcBegin = %s, %v", raw, err)
	}
	if !strings.Contains(out.URL, "vault.example") || !strings.Contains(out.URL, "redirect_uri=") {
		t.Errorf("consent URL missing provider or redirect: %q", out.URL)
	}
}

func TestOIDCCompleteValidation(t *testing.T) {
	eng := beginTestEngine(t)
	ctx := context.Background()
	for _, body := range []string{
		`not json`,
		`{"connection":"vault","code":"c"}`,
	} {
		if _, err := eng.oidcComplete(ctx, []byte(body)); err == nil {
			t.Errorf("oidcComplete(%s) must fail", body)
		}
	}
	if _, err := eng.oidcComplete(ctx, []byte(
		`{"connection":"nosuch","code":"c","verifier":"v","redirect_url":"https://app.example/cb"}`)); !isUnsupported(err) {
		t.Errorf("unknown connection must be UNSUPPORTED, got %v", err)
	}
	if _, err := eng.oidcComplete(ctx, []byte(
		`{"connection":"email","code":"c","verifier":"v","redirect_url":"https://app.example/cb"}`)); !isUnsupported(err) {
		t.Errorf("non-OIDC connection must be UNSUPPORTED, got %v", err)
	}
}

func isUnsupported(err error) bool {
	var coded *plugin.CodedError
	return err != nil && errors.As(err, &coded) && coded.Code == plugin.CodeUnsupported
}

func TestDescribeCarriesDisplayNameAndLogin(t *testing.T) {
	eng := beginTestEngine(t)
	p, _ := plugin.New(plugin.Credentials{Endpoint: "http://localhost:9/query", APIKey: "x"})
	_ = p
	raw, err := eng.describe(context.Background(), nil)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	var out struct {
		Connections []Connection `json:"connections"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("describe decode: %v", err)
	}
	byName := map[string]Connection{}
	for _, c := range out.Connections {
		byName[c.Name] = c
	}
	if c := byName["vault"]; c.DisplayName != "Vault" || c.Login != "oidc" {
		t.Errorf("vault describe = %+v", c)
	}
	if c := byName["email"]; c.Login != "none" {
		t.Errorf("stub describe login = %q, want none", c.Login)
	}
}
