package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/pluginproto"
)

// signingRig is the /plugin proxy over one plugin that records the frames it
// receives, for one signed-in person.
type signingRig struct {
	h        *PluginHTTPHandler
	frames   []string // raw rpc.request payloads
	redeemed []string // proofs handed to Redeem
}

func newSigningRig(t *testing.T) *signingRig {
	t.Helper()
	rig := &signingRig{}
	r := NewPluginRouter()
	conn := &fakePluginConn{identity: "plugin-test", id: "p1", router: r,
		auto: func(req PluginFrame) PluginFrame {
			rig.frames = append(rig.frames, string(req.Payload))
			resp, _ := json.Marshal(RPCResponsePayload{Result: json.RawMessage(`"ok"`)})
			return PluginFrame{Type: FrameRPCResponse, Payload: resp}
		}}
	if err := r.Register(conn, RegisterPayload{Handlers: []string{"wiki.sign"}}); err != nil {
		t.Fatal(err)
	}
	rig.h = NewPluginHTTPHandler(r)
	rig.h.Redeem = func(_ context.Context, caller auth.User, proof, _ string) (SignIn, error) {
		rig.redeemed = append(rig.redeemed, proof)
		if proof != "good" || caller.ID != "u1" {
			return SignIn{}, &SigningProofError{Code: CodeProofUsed, Message: "already used"}
		}
		return SignIn{Time: time.Unix(1_700_000_000, 0), Method: "email"}, nil
	}
	return rig
}

func (rig *signingRig) post(handler, body string, header http.Header) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/plugin/"+handler, strings.NewReader(body))
	for k, v := range header {
		r.Header[k] = v
	}
	w := httptest.NewRecorder()
	rig.h.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), auth.User{ID: "u1", Kind: "human"})))
	return w
}

func (rig *signingRig) lastIdentity(t *testing.T) pluginproto.Identity {
	t.Helper()
	if len(rig.frames) == 0 {
		t.Fatal("nothing reached the plugin")
	}
	var p RPCRequestPayload
	if err := json.Unmarshal([]byte(rig.frames[len(rig.frames)-1]), &p); err != nil {
		t.Fatal(err)
	}
	return p.Identity
}

func proofHeader(v ...string) http.Header { return http.Header{SigningProofHeader: v} }

// The plugin learns of the sign-in, and never receives the proof.
func TestSigningProofIsVouchedNotRelayed(t *testing.T) {
	rig := newSigningRig(t)
	rig.h.Redeem = func(_ context.Context, _ auth.User, proof, remote string) (SignIn, error) {
		if proof != "secret-proof" || remote == "" {
			t.Errorf("redeem(%q, %q)", proof, remote)
		}
		return SignIn{Time: time.Unix(1_700_000_000, 0), Method: "oidc"}, nil
	}
	if w := rig.post("wiki.sign", `{}`, proofHeader("secret-proof")); w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if id := rig.lastIdentity(t); id.AuthTime != 1_700_000_000 || id.AuthMethod != "oidc" || id.UserID != "u1" {
		t.Errorf("identity = %+v", id)
	}
	if strings.Contains(rig.frames[0], "secret-proof") {
		t.Error("the proof reached the plugin")
	}
}

// Nothing a client sends, and not even the identity enrichment, can set the
// fresh sign-in fields; without a proof the call proceeds with them empty.
func TestFreshSignInCannotBeForged(t *testing.T) {
	rig := newSigningRig(t)
	rig.h.EnrichIdentity = func(_ context.Context, id pluginproto.Identity) (pluginproto.Identity, error) {
		id.AuthTime, id.AuthMethod = 99, "forged"
		return id, nil
	}
	body := `{"auth_time":99,"auth_method":"email","identity":{"auth_time":99,"auth_method":"email"}}`
	w := rig.post("wiki.sign", body, http.Header{"Auth_time": {"99"}, "Auth-Time": {"99"}, "X-Auth-Method": {"email"}})
	if w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	if id := rig.lastIdentity(t); id.AuthTime != 0 || id.AuthMethod != "" {
		t.Errorf("forged sign-in reached the plugin: %+v", id)
	}
	if len(rig.redeemed) != 0 {
		t.Error("redeemed a proof nobody sent")
	}
}

// A refused proof refuses the whole call, with its own code.
func TestRefusedProofNeverFallsBack(t *testing.T) {
	rig := newSigningRig(t)
	check := func(name string, w *httptest.ResponseRecorder, status int, code string) {
		t.Helper()
		var out struct{ Code, Message string }
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		if w.Code != status || out.Code != code || out.Message == "" {
			t.Errorf("%s: %d %s, want %d %s", name, w.Code, w.Body, status, code)
		}
	}
	check("bad", rig.post("wiki.sign", `{}`, proofHeader("bad")), 403, CodeProofUsed)
	check("empty", rig.post("wiki.sign", `{}`, proofHeader("")), 403, CodeProofInvalid)
	check("repeated", rig.post("wiki.sign", `{}`, proofHeader("good", "good")), 403, CodeProofInvalid)
	rig.h.Redeem = nil
	check("no redeemer", rig.post("wiki.sign", `{}`, proofHeader("good")), 503, CodeProofUnavailable)
	rig.h.Redeem = func(context.Context, auth.User, string, string) (SignIn, error) { return SignIn{}, errors.New("boom") }
	if w := rig.post("wiki.sign", `{}`, proofHeader("good")); w.Code != 500 {
		t.Errorf("untyped redeem error: %d", w.Code)
	}
	if len(rig.frames) != 0 {
		t.Errorf("%d refused calls reached the plugin", len(rig.frames))
	}
}

// A call that could not run anyway leaves the proof unspent.
func TestUnroutableCallSpendsNoProof(t *testing.T) {
	rig := newSigningRig(t)
	if w := rig.post("wiki.nosuch", `{}`, proofHeader("good")); w.Code != 503 {
		t.Errorf("no handler: %d", w.Code)
	}
	rig.h.ServerOnlyPrefixes = []string{"auth."}
	if w := rig.post("auth.resolve", `{}`, proofHeader("good")); w.Code != 404 {
		t.Errorf("server-only: %d", w.Code)
	}
	rig.h.Authorize = func(context.Context, string, string) error { return errors.New("no") }
	if w := rig.post("wiki.sign", `{}`, proofHeader("good")); w.Code != 403 {
		t.Errorf("not authorized: %d", w.Code)
	}
	if len(rig.redeemed) != 0 {
		t.Errorf("spent %v", rig.redeemed)
	}
}

// Call is the relay MCP shares: it has no way to carry a proof.
func TestRelayCallVouchesNothing(t *testing.T) {
	rig := newSigningRig(t)
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	if _, err := rig.h.Call(ctx, "wiki.sign", []byte(`{"auth_time":99}`)); err != nil {
		t.Fatal(err)
	}
	if id := rig.lastIdentity(t); id.AuthTime != 0 || id.AuthMethod != "" || len(rig.redeemed) != 0 {
		t.Errorf("identity = %+v, redeemed %v", id, rig.redeemed)
	}
}
