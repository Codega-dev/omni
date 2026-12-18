package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

var signer = User{ID: "u1", Kind: "human", PermissionVersion: 4}

func signingIssuer() *Issuer {
	return NewIssuer([]byte("test-secret-test-secret-test-sec"), 15*time.Minute)
}

func TestSigningProofRoundTripAndExpiry(t *testing.T) {
	i, now := signingIssuer(), time.Now()
	// The sign-in was two minutes ago, so three are left.
	signedIn := now.Add(-2 * time.Minute)
	tok, want, err := i.IssueSigningProof(signer, signedIn, SignInOIDC, now)
	if err != nil {
		t.Fatal(err)
	}
	got, err := i.VerifySigningProof(tok, now)
	if err != nil || got.ID == "" || got.ID != want.ID || got.UserID != "u1" || got.PermissionVersion != 4 ||
		got.Method != SignInOIDC || got.AuthTime.Unix() != signedIn.Unix() {
		t.Fatalf("proof = %+v, %v; want %+v", got, err, want)
	}
	if left := got.ExpiresAt.Sub(got.AuthTime); left != SigningTTL {
		t.Errorf("expires %s after the sign-in, want %s", left, SigningTTL)
	}
	if _, err := i.VerifySigningProof(tok, signedIn.Add(SigningTTL+time.Second)); !errors.Is(err, ErrProofExpired) {
		t.Errorf("after five minutes: %v, want ErrProofExpired", err)
	}
	if _, again, _ := i.IssueSigningProof(signer, signedIn, SignInOIDC, now); again.ID == want.ID {
		t.Error("two proofs share an id")
	}
	// A provider clock slightly ahead counts as now, never as the future.
	if _, p, err := i.IssueSigningProof(signer, now.Add(30*time.Second), SignInOIDC, now); err != nil || p.AuthTime.After(now) {
		t.Errorf("skewed auth_time: %+v, %v", p, err)
	}
}

func TestSigningProofMintRefusals(t *testing.T) {
	i, now := signingIssuer(), time.Now()
	with := func(f func(*User)) User { u := signer; f(&u); return u }
	for name, tc := range map[string]struct {
		u      User
		at     time.Time
		method string
	}{
		"no subject":        {with(func(u *User) { u.ID = "" }), now, SignInEmail},
		"plugin":            {with(func(u *User) { u.Kind = "plugin" }), now, SignInEmail},
		"service":           {with(func(u *User) { u.Kind = "service" }), now, SignInEmail},
		"no kind":           {with(func(u *User) { u.Kind = "" }), now, SignInEmail},
		"delegated":         {with(func(u *User) { u.Actor = "p" }), now, SignInEmail},
		"oauth client":      {with(func(u *User) { u.Client = "c" }), now, SignInEmail},
		"audience":          {with(func(u *User) { u.Audience = "a" }), now, SignInEmail},
		"group bound":       {with(func(u *User) { u.GroupBound = "g" }), now, SignInEmail},
		"unknown method":    {signer, now, "sms"},
		"missing auth_time": {signer, time.Unix(0, 0), SignInOIDC},
		"zero time":         {signer, time.Time{}, SignInOIDC},
		"old auth_time":     {signer, now.Add(-SigningTTL), SignInOIDC},
		"future auth_time":  {signer, now.Add(2 * time.Minute), SignInOIDC},
	} {
		if tok, _, err := i.IssueSigningProof(tc.u, tc.at, tc.method, now); err == nil || tok != "" {
			t.Errorf("%s: minted %q, %v", name, tok, err)
		}
	}
	if _, err := i.IssueFor(signer, time.Minute, SigningAudience); err == nil {
		t.Error("IssueFor minted a token for the signing audience")
	}
}

// No other credential is a proof, whether live or expired.
func TestOnlyASigningProofIsAProof(t *testing.T) {
	i, now := signingIssuer(), time.Now()
	must := func(tok string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	sign := func(m jwt.SigningMethod, key any, edit func(*signingClaims)) string {
		c := signingClaims{claims: claims{RegisteredClaims: jwt.RegisteredClaims{ID: "j", Subject: "u1",
			Audience: jwt.ClaimStrings{SigningAudience}, ExpiresAt: jwt.NewNumericDate(now.Add(time.Minute))}, Kind: "human"},
			AuthTime: now.Unix(), AuthMethod: SignInEmail}
		edit(&c)
		return must(jwt.NewWithClaims(m, c).SignedString(key))
	}
	none := func(*signingClaims) {}
	if _, err := i.VerifySigningProof(sign(jwt.SigningMethodHS256, i.secret, none), now); err != nil {
		t.Fatalf("the unedited token must verify, or the cases below prove nothing: %v", err)
	}
	proof := must(func() (string, error) {
		tok, _, err := i.IssueSigningProof(signer, now, SignInEmail, now)
		return tok, err
	}())
	for name, tok := range map[string]string{
		"empty":           "",
		"api key":         "kJx0Yb1uQm",
		"session":         must(i.Issue(signer)),
		"expired session": must(i.IssueFor(signer, -time.Minute, "")),
		"oauth":           must(i.IssueFor(User{ID: "u1", Kind: "human", Client: "c"}, time.Hour, "https://omni.example.com/mcp")),
		"delegated":       must(i.IssueDelegated(signer, "plugin", time.Hour)),
		"foreign secret":  sign(jwt.SigningMethodHS256, []byte("another-secret-another-secret-00"), none),
		"alg none":        sign(jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, none),
		"alg HS512":       sign(jwt.SigningMethodHS512, i.secret, none),
		"tampered":        proof[:len(proof)-4] + "AAAA",
		"two audiences":   sign(jwt.SigningMethodHS256, i.secret, func(c *signingClaims) { c.Audience = append(c.Audience, "x") }),
		"no id":           sign(jwt.SigningMethodHS256, i.secret, func(c *signingClaims) { c.ID = "" }),
		"no expiry":       sign(jwt.SigningMethodHS256, i.secret, func(c *signingClaims) { c.ExpiresAt = nil }),
		"no auth_time":    sign(jwt.SigningMethodHS256, i.secret, func(c *signingClaims) { c.AuthTime = 0 }),
		"no method":       sign(jwt.SigningMethodHS256, i.secret, func(c *signingClaims) { c.AuthMethod = "" }),
		"with an actor":   sign(jwt.SigningMethodHS256, i.secret, func(c *signingClaims) { c.Act = &actClaim{Sub: "p"} }),
		"service kind":    sign(jwt.SigningMethodHS256, i.secret, func(c *signingClaims) { c.Kind = "service" }),
	} {
		if _, err := i.VerifySigningProof(tok, now); !errors.Is(err, ErrProofInvalid) {
			t.Errorf("%s: %v, want ErrProofInvalid", name, err)
		}
	}
}

// A proof is a bearer nowhere, even on a route that accepted its audience.
func TestSigningProofIsNeverABearer(t *testing.T) {
	i, now := signingIssuer(), time.Now()
	tok, _, err := i.IssueSigningProof(signer, now, SignInEmail, now)
	if err != nil {
		t.Fatal(err)
	}
	a := NewAuthenticator(i, func(context.Context, string) (int, error) { return 4, nil },
		func(context.Context, string) (User, error) { return User{}, errors.New("unknown key") })
	a.SetBoundLookup(func(context.Context, string) (string, bool, error) { return "system.acme", true, nil })
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	for name, h := range map[string]http.Handler{
		"Middleware":                     a.Middleware(ok),
		"MiddlewareFor delegated":        a.MiddlewareFor(DelegatedAudience)(ok),
		"MiddlewareFor signing audience": a.MiddlewareFor(SigningAudience)(ok),
		"MiddlewareOnly":                 a.MiddlewareOnly(SigningAudience)(ok),
	} {
		r := httptest.NewRequest(http.MethodPost, "/query", strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d, want 401", name, w.Code)
		}
	}
	if _, err := a.AuthenticateConnection(WithAcceptedAudience(context.Background(), SigningAudience), tok); err == nil {
		t.Error("a websocket connection accepted a signing proof")
	}
}
