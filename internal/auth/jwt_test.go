package auth

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestIssuer_RoundTrip(t *testing.T) {
	iss := NewIssuer([]byte("test-secret"), time.Hour)
	want := User{ID: "u1", PermissionVersion: 3, Kind: "human"}
	tok, err := iss.Issue(want)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	got, err := iss.Verify(tok)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if got != want {
		t.Errorf("Verify = %+v, want %+v", got, want)
	}
}

func TestIssuer_WrongSecret(t *testing.T) {
	tok, _ := NewIssuer([]byte("secret-a"), time.Hour).Issue(User{ID: "u1"})
	if _, err := NewIssuer([]byte("secret-b"), time.Hour).Verify(tok); err == nil {
		t.Error("Verify should reject a token signed with a different secret")
	}
}

func TestIssuer_Expired(t *testing.T) {
	iss := NewIssuer([]byte("secret"), -time.Minute) // already expired
	tok, _ := iss.Issue(User{ID: "u1"})
	if _, err := iss.Verify(tok); err == nil {
		t.Error("Verify should reject an expired token")
	}
}

func TestIssuer_Garbage(t *testing.T) {
	if _, err := NewIssuer([]byte("secret"), time.Hour).Verify("not.a.jwt"); err == nil {
		t.Error("Verify should reject a malformed token")
	}
}

// Regression: a token minted for a plugin account carried kind "plugin",
// which bypasses every role check, and Verify accepted it.
func TestVerifyRejectsNonHumanTokens(t *testing.T) {
	iss := NewIssuer([]byte("test-secret-test-secret-test-sec"), time.Minute)
	for _, kind := range []string{"plugin", ""} {
		tok, err := iss.Issue(User{ID: "p1", Kind: kind})
		if err != nil {
			t.Fatalf("Issue: %v", err)
		}
		if _, err := iss.Verify(tok); err == nil {
			t.Errorf("a token for kind %q verified", kind)
		}
	}
	tok, _ := iss.Issue(User{ID: "u1", Kind: "human"})
	if u, err := iss.Verify(tok); err != nil || u.ID != "u1" {
		t.Errorf("a human token must verify: %v", err)
	}
}

func TestIssuer_IssueForCarriesClientAndAudience(t *testing.T) {
	iss := NewIssuer([]byte("test-secret-test-secret-test-sec"), 15*time.Minute)
	tok, err := iss.IssueFor(User{ID: "u1", PermissionVersion: 2, Kind: "human", Client: "Claude Code"}, time.Hour, "https://omni.example.com/mcp")
	if err != nil {
		t.Fatal(err)
	}
	got, err := iss.Verify(tok)
	if err != nil {
		t.Fatal(err)
	}
	if got.Client != "Claude Code" || got.ID != "u1" || got.PermissionVersion != 2 {
		t.Errorf("Verify = %+v", got)
	}
	var c claims
	if _, _, err := jwt.NewParser().ParseUnverified(tok, &c); err != nil {
		t.Fatal(err)
	}
	if len(c.Audience) != 1 || c.Audience[0] != "https://omni.example.com/mcp" {
		t.Errorf("aud = %v", c.Audience)
	}
	if ttl := c.ExpiresAt.Sub(c.IssuedAt.Time); ttl != time.Hour {
		t.Errorf("ttl = %v", ttl)
	}
	// A session token carries no client.
	plain, _ := iss.Issue(User{ID: "u1", Kind: "human"})
	if u, _ := iss.Verify(plain); u.Client != "" {
		t.Errorf("session token has client %q", u.Client)
	}
}

func TestIssueDelegated_RoundTrip(t *testing.T) {
	iss := NewIssuer([]byte("test-secret-test-secret-test-sec"), 15*time.Minute)
	tok, err := iss.IssueDelegated(User{ID: "u1", PermissionVersion: 4, Kind: "human"}, "plugin-chat", DelegatedTTL)
	if err != nil {
		t.Fatal(err)
	}
	got, err := iss.Verify(tok)
	if err != nil {
		t.Fatal(err)
	}
	want := User{ID: "u1", PermissionVersion: 4, Kind: "human", Audience: DelegatedAudience, Actor: "plugin-chat"}
	if got != want {
		t.Errorf("Verify = %+v, want %+v", got, want)
	}
	var c claims
	if _, _, err := jwt.NewParser().ParseUnverified(tok, &c); err != nil {
		t.Fatal(err)
	}
	if ttl := c.ExpiresAt.Sub(c.IssuedAt.Time); ttl != time.Hour {
		t.Errorf("ttl = %v, want 1h", ttl)
	}
}

func TestIssueDelegated_Refuses(t *testing.T) {
	iss := NewIssuer([]byte("test-secret-test-secret-test-sec"), time.Minute)
	for name, tc := range map[string]struct {
		u     User
		actor string
	}{
		"plugin kind":   {User{ID: "p1", Kind: "plugin"}, "plugin-chat"},
		"empty kind":    {User{ID: "u1"}, "plugin-chat"},
		"unknown kind":  {User{ID: "u1", Kind: "robot"}, "plugin-chat"},
		"empty subject": {User{Kind: "human"}, "plugin-chat"},
		"empty actor":   {User{ID: "u1", Kind: "human"}, ""},
	} {
		if tok, err := iss.IssueDelegated(tc.u, tc.actor, time.Minute); err == nil {
			t.Errorf("%s: IssueDelegated minted %q", name, tok)
		}
	}
}

// A hand-signed token that pairs the actor claim and the delegated audience
// wrongly must not verify.
func TestVerify_ActAndAudienceTogether(t *testing.T) {
	secret := []byte("test-secret-test-secret-test-sec")
	iss := NewIssuer(secret, time.Minute)
	sign := func(c claims) string {
		c.Subject, c.Kind = "u1", "human"
		c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(time.Minute))
		tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(secret)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	actNoAud := sign(claims{Act: &actClaim{Sub: "plugin-chat"}})
	if _, err := iss.Verify(actNoAud); err == nil {
		t.Error("a token with act and no audience verified")
	}
	actOtherAud := sign(claims{RegisteredClaims: jwt.RegisteredClaims{Audience: jwt.ClaimStrings{"https://x/mcp"}}, Act: &actClaim{Sub: "plugin-chat"}})
	if _, err := iss.Verify(actOtherAud); err == nil {
		t.Error("a token with act and another audience verified")
	}
	audNoAct := sign(claims{RegisteredClaims: jwt.RegisteredClaims{Audience: jwt.ClaimStrings{DelegatedAudience}}})
	if _, err := iss.Verify(audNoAct); err == nil {
		t.Error("a delegated-audience token with no act verified")
	}
}

// A service account is delegated to like a person: the token verifies with
// its kind, audience and actor intact.
func TestIssueDelegated_ServiceRoundTrip(t *testing.T) {
	iss := NewIssuer([]byte("test-secret-test-secret-test-sec"), 15*time.Minute)
	tok, err := iss.IssueDelegated(User{ID: "s1", PermissionVersion: 1, Kind: "service"}, "plugin-search", DelegatedTTL)
	if err != nil {
		t.Fatal(err)
	}
	got, err := iss.Verify(tok)
	if err != nil {
		t.Fatal(err)
	}
	want := User{ID: "s1", PermissionVersion: 1, Kind: "service", Audience: DelegatedAudience, Actor: "plugin-search"}
	if got != want {
		t.Errorf("Verify = %+v, want %+v", got, want)
	}
}

// A service account never signs in, so a service-kind token with no audience
// (a session token) or the MCP audience (an OAuth token) must not verify; and
// plugin or unknown kinds stay refused even under the delegated audience.
func TestVerify_ServiceOnlyDelegated(t *testing.T) {
	secret := []byte("test-secret-test-secret-test-sec")
	iss := NewIssuer(secret, time.Minute)
	session, err := iss.Issue(User{ID: "s1", Kind: "service"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := iss.Verify(session); err == nil {
		t.Error("a service session token (no audience) verified")
	}
	tok, err := iss.IssueFor(User{ID: "s1", Kind: "service"}, time.Minute, "https://omni.example.com/mcp")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := iss.Verify(tok); err == nil {
		t.Error("a service token with the MCP audience verified")
	}
	for _, kind := range []string{"plugin", "robot", ""} {
		c := claims{
			RegisteredClaims: jwt.RegisteredClaims{
				Subject:   "x1",
				Audience:  jwt.ClaimStrings{DelegatedAudience},
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
			},
			Kind: kind,
			Act:  &actClaim{Sub: "plugin-chat"},
		}
		tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(secret)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := iss.Verify(tok); err == nil {
			t.Errorf("a delegated token of kind %q verified", kind)
		}
	}
}
