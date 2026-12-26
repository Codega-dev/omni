package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"example.com/omni/plugin"
)

// A login code never proves a signature and a signing code never signs anyone
// in, and completing a signing code resolves no user: the fake GraphQL server
// fails the test on any query.
func TestSigningCodeIsNotALoginCode(t *testing.T) {
	eng, _ := testEngine(t, &fakeGraphQL{t: t, byMatch: map[string]string{}})
	var text, to string
	eng.email.sender = func(_ context.Context, addr, _, body string) error { to, text = addr, body; return nil }
	ctx := context.Background()
	start := func(h plugin.HandleFunc, email string) string {
		t.Helper()
		if _, err := h(ctx, []byte(`{"email":"`+email+`"}`)); err != nil {
			t.Fatal(err)
		}
		return extractCode(t, text)
	}
	body := func(email, code string) []byte { return []byte(`{"email":"` + email + `","code":"` + code + `"}`) }

	login := start(eng.emailStart, "ann@example.com")
	var coded *plugin.CodedError
	if _, err := eng.emailSignComplete(ctx, body("ann@example.com", login)); !errors.As(err, &coded) || coded.Code != plugin.CodeNotAllowed {
		t.Errorf("a login code at auth.email.sign.complete: %v, want NOT_ALLOWED", err)
	}
	sign := start(eng.emailSignStart, "bob@example.com")
	if _, err := eng.emailComplete(ctx, body("bob@example.com", sign)); err == nil {
		t.Error("a signing code signed someone in")
	}
	if _, err := eng.emailSignComplete(ctx, body("ann@example.com", sign)); err == nil {
		t.Error("a signing code worked for another address")
	}
	raw, err := eng.emailSignComplete(ctx, body("Bob@Example.com", sign))
	if err != nil || string(raw) != `{"email":"bob@example.com","purpose":"sign"}` || to != "bob@example.com" {
		t.Errorf("sign complete = %s, %v (sent to %s)", raw, err, to)
	}
	if _, err := eng.emailSignComplete(ctx, body("bob@example.com", sign)); err == nil {
		t.Error("a signing code worked twice")
	}
}

// The address budgets span purposes: asking for signing codes gives nobody
// extra codes or extra guesses.
func TestSigningCodesShareTheAddressBudget(t *testing.T) {
	d := newEmailDriver(Config{OTP: TTLConfig{TTL: 10 * time.Minute, Length: 6, MaxAttempts: 5}},
		func(context.Context, string, string, string) error { return nil })
	advance := frozenClock(d.store)
	ctx := context.Background()
	limited := func(err error) bool {
		var c *plugin.CodedError
		return errors.As(err, &c) && c.Code == plugin.CodeRateLimited
	}
	if err := d.Start(ctx, "a@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := d.StartSign(ctx, "a@example.com"); !limited(err) {
		t.Errorf("a signing code inside the resend interval: %v", err)
	}
	for i := 1; i < maxCodesPerWindow; i++ {
		advance(defaultResendInterval + time.Second)
		if err := d.StartSign(ctx, "a@example.com"); err != nil {
			t.Fatal(err)
		}
	}
	advance(defaultResendInterval + time.Second)
	if err := d.StartSign(ctx, "a@example.com"); !limited(err) {
		t.Errorf("code past the hourly budget: %v", err)
	}
	for i := 0; i < d.cfg.MaxAttempts; i++ {
		_, _ = d.VerifySign("a@example.com", "not-it")
	}
	if n := len(d.store.history["a@example.com"].failures); n != d.cfg.MaxAttempts {
		t.Errorf("%d wrong signing codes charged to the address, want %d", n, d.cfg.MaxAttempts)
	}
}

func TestSigningCodeNeedsTheEmailDriver(t *testing.T) {
	eng, _ := testEngine(t, &fakeGraphQL{t: t, byMatch: map[string]string{}})
	eng.email = nil
	for _, h := range []plugin.HandleFunc{eng.emailSignStart, eng.emailSignComplete} {
		if _, err := h(context.Background(), []byte(`{}`)); !isUnsupported(err) {
			t.Errorf("without the email driver: %v, want UNSUPPORTED", err)
		}
	}
}

// fakeIdP is a whole OIDC provider answering one ID token per exchange with
// the given extra claims.
func fakeIdP(t *testing.T, extra map[string]any) *oidcDriver {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{"issuer": srv.URL, "authorization_endpoint": srv.URL + "/auth",
				"token_endpoint": srv.URL + "/token", "jwks_uri": srv.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
		case "/keys":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k",
				"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes())}}})
		case "/token":
			claims := map[string]any{"iss": srv.URL, "aud": "client", "sub": "sub-1", "email": "a@example.com",
				"email_verified": true, "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()}
			for k, v := range extra {
				claims[k] = v
			}
			payload, _ := json.Marshal(claims)
			signed := b64([]byte(`{"alg":"RS256","kid":"k"}`)) + "." + b64(payload)
			sum := sha256.Sum256([]byte(signed))
			sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "x", "token_type": "Bearer", "id_token": signed + "." + b64(sig)})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	d := newOIDCDriver(context.Background(), oidcProviderSpec{Name: "corp", IssuerURL: srv.URL, ClientID: "client"}, "secret")
	if !d.ready {
		t.Fatal(d.problem)
	}
	return d
}

// auth_time reaches the server only from the verified ID token, and is absent
// when the provider omits it or sends something that is not a time.
func TestOIDCCompleteReportsAuthTime(t *testing.T) {
	for name, tc := range map[string]struct {
		extra map[string]any
		want  any
	}{
		"present":   {map[string]any{"auth_time": 1_700_000_000}, float64(1_700_000_000)},
		"omitted":   {nil, nil},
		"a string":  {map[string]any{"auth_time": "1700000000"}, nil},
		"negative":  {map[string]any{"auth_time": -5}, nil},
		"a boolean": {map[string]any{"auth_time": true}, nil},
	} {
		eng, _ := testEngine(t, &fakeGraphQL{t: t, byMatch: map[string]string{}})
		eng.registry.Add("corp", fakeIdP(t, tc.extra))
		raw, err := eng.oidcComplete(context.Background(), []byte(
			`{"connection":"corp","code":"c","verifier":"v","redirect_url":"https://app.example/cb","auth_time":1}`))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil || out["auth_time"] != tc.want || out["subject"] != "sub-1" {
			t.Errorf("%s: %s, %v; want auth_time %v", name, raw, err, tc.want)
		}
	}
}

// The name claims reach the server as the provider wrote them, only from the
// verified ID token, and only when they are text; they never stop a sign-in.
func TestOIDCCompleteReportsNames(t *testing.T) {
	for what, tc := range map[string]struct{ extra, want map[string]any }{
		"all":      {map[string]any{"name": " Rita\nQuay", "given_name": "Rita", "family_name": "Quay"}, map[string]any{"name": " Rita\nQuay", "given_name": "Rita", "family_name": "Quay"}},
		"none":     {nil, map[string]any{}},
		"not text": {map[string]any{"name": []string{"Rita"}, "given_name": 7, "family_name": map[string]any{"en": "Quay"}}, map[string]any{}},
	} {
		eng, _ := testEngine(t, &fakeGraphQL{t: t, byMatch: map[string]string{}})
		eng.registry.Add("corp", fakeIdP(t, tc.extra))
		raw, err := eng.oidcComplete(context.Background(), []byte(
			`{"connection":"corp","code":"c","verifier":"v","redirect_url":"https://app.example/cb","name":"From The Request"}`))
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		for _, claim := range []string{"name", "given_name", "family_name"} {
			if out[claim] != tc.want[claim] {
				t.Errorf("%s: %s is %v, want %v", what, claim, out[claim], tc.want[claim])
			}
		}
	}
	// A token that fails a check gives no name, and nothing else.
	d := fakeIdP(t, nil)
	if id, err := d.identityFromClaims("s", map[string]any{"email": "a@example.com", "email_verified": false, "name": "Rita"}); err == nil || id != (VerifiedIdentity{}) {
		t.Errorf("an unverified address: %+v, %v", id, err)
	}
}

func TestOIDCBeginAsksForFreshSignIn(t *testing.T) {
	eng := beginTestEngine(t)
	for _, fresh := range []bool{true, false} {
		body, _ := json.Marshal(map[string]any{"connection": "vault", "state": "s", "verifier": "v", "redirect_url": "https://app.example/cb", "fresh": fresh})
		raw, err := eng.oidcBegin(context.Background(), body)
		if err != nil {
			t.Fatal(err)
		}
		var out struct{ URL string }
		_ = json.Unmarshal(raw, &out)
		u, _ := url.Parse(out.URL)
		q := u.Query()
		if got := q.Get("prompt") == "login" && q.Get("max_age") == "0"; got != fresh {
			t.Errorf("fresh=%v: %s", fresh, out.URL)
		}
		if !fresh && (strings.Contains(out.URL, "prompt") || strings.Contains(out.URL, "max_age")) {
			t.Errorf("an ordinary sign-in changed: %s", out.URL)
		}
	}
}
