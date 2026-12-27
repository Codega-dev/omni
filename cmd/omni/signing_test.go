package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/pluginproto"
)

// memSigningStore is an in-memory signingStore.
type memSigningStore struct {
	mu       sync.Mutex
	accounts map[string]signingAccount
	links    map[string]string // provider/subject → user
	used     map[string]bool
	err      error // consumeProof fails with it
}

func (s *memSigningStore) account(_ context.Context, id string) (signingAccount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.accounts[id]
	if !ok {
		return a, errAccountGone
	}
	return a, nil
}

func (s *memSigningStore) linkedUser(_ context.Context, provider, subject string) (string, error) {
	return s.links[provider+"/"+subject], nil
}

func (s *memSigningStore) consumeProof(_ context.Context, _, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return false, s.err
	}
	first := !s.used[id]
	s.used[id] = true
	return first, nil
}

// scriptConn is a plugin connection answering from handler functions and
// recording every request it is sent.
type scriptConn struct {
	router *engine.PluginRouter
	answer map[string]func(body map[string]any) (any, error)

	mu   sync.Mutex
	seen []engine.RPCRequestPayload
}

func (c *scriptConn) PluginID() string { return "conn" }
func (c *scriptConn) Identity() string { return "test-plugin" }
func (c *scriptConn) Close(string)     {}
func (c *scriptConn) Send(f engine.PluginFrame) error {
	var req engine.RPCRequestPayload
	if err := json.Unmarshal(f.Payload, &req); err != nil {
		return err
	}
	c.mu.Lock()
	c.seen = append(c.seen, req)
	c.mu.Unlock()
	var body map[string]any
	_ = json.Unmarshal(req.Body, &body)
	resp := engine.PluginFrame{ID: f.ID, Type: engine.FrameRPCResponse}
	out, err := c.answer[req.Handler](body)
	var refusal *engine.PluginRPCError
	if errors.As(err, &refusal) {
		resp.Type = engine.FrameRPCError
		resp.Payload, _ = json.Marshal(engine.RPCErrorPayload{Code: refusal.Code, Message: refusal.Message})
	} else {
		raw, _ := json.Marshal(out)
		resp.Payload, _ = json.Marshal(engine.RPCResponsePayload{Result: raw})
	}
	go c.router.DeliverResponse(c, resp)
	return nil
}

func (c *scriptConn) requests(handler string) []engine.RPCRequestPayload {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []engine.RPCRequestPayload
	for _, r := range c.seen {
		if r.Handler == handler {
			out = append(out, r)
		}
	}
	return out
}

// signRig is the signing routes and the plugin proxy behind the real
// authenticator, over a scripted auth plugin and a plugin serving wiki.sign.
type signRig struct {
	t      *testing.T
	store  *memSigningStore
	audit  *recordingAdminDB
	conn   *scriptConn
	issuer *auth.Issuer
	s      *signingHandler
	mux    *http.ServeMux
	creds  map[string]string
	now    time.Time

	code     string // the code the plugin last issued
	authTime int64  // the auth_time the provider reports; 0 = omitted
	subject  string
}

const signRedirect = "https://app.example.com/done"

func newSignRig(t *testing.T) *signRig {
	t.Helper()
	rig := &signRig{t: t, now: time.Now(), code: "135790", subject: "sub-alice", audit: &recordingAdminDB{},
		store: &memSigningStore{
			accounts: map[string]signingAccount{
				"u-alice": {Email: "Alice@example.com", Kind: "human", Version: 1},
				"u-bob":   {Email: "bob@example.com", Kind: "human", Version: 1},
			},
			links: map[string]string{"corp/sub-alice": "u-alice", "corp/sub-bob": "u-bob"},
			used:  map[string]bool{},
		}}
	rig.authTime = rig.now.Unix()
	router := engine.NewPluginRouter()
	rig.conn = &scriptConn{router: router, answer: map[string]func(map[string]any) (any, error){
		"auth.describe": func(map[string]any) (any, error) {
			return json.RawMessage(`{"connections":[{"name":"corp","login":"oidc","enabled":true}]}`), nil
		},
		"auth.oidc.begin": func(b map[string]any) (any, error) {
			u := "https://idp.example.com/auth?state=" + b["state"].(string)
			if b["fresh"] == true {
				u += "&prompt=login&max_age=0"
			}
			return map[string]any{"url": u}, nil
		},
		"auth.oidc.complete": func(map[string]any) (any, error) {
			out := map[string]any{"provider": "corp", "subject": rig.subject, "email": "alice@example.com", "verified": true}
			if rig.authTime != 0 {
				out["auth_time"] = rig.authTime
			}
			return out, nil
		},
		"auth.email.sign.start": func(map[string]any) (any, error) { return map[string]any{"ok": true}, nil },
		"auth.email.sign.complete": func(b map[string]any) (any, error) {
			if b["code"] != rig.code {
				return nil, &engine.PluginRPCError{Code: pluginproto.CodeNotAllowed, Message: "no"}
			}
			return map[string]any{"email": normalizeEmail(b["email"].(string)), "purpose": "sign"}, nil
		},
		"auth.resolve": func(map[string]any) (any, error) {
			return map[string]any{"user_id": "u-alice", "kind": "human"}, nil
		},
		"wiki.sign": func(map[string]any) (any, error) { return "signed", nil },
	}}
	var names []string
	for n := range rig.conn.answer {
		names = append(names, n)
	}
	if err := router.Register(rig.conn, engine.RegisterPayload{Handlers: names}); err != nil {
		t.Fatal(err)
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	rig.issuer = auth.NewIssuer([]byte("test-secret-test-secret-test-sec"), time.Hour)
	oidc := &oidcHandler{issuer: rig.issuer, cookieKey: []byte("0123456789abcdef0123456789abcdef"), redirectBase: "https://omni.example.com",
		allowRedirect: []string{"https://app.example.com/"}, log: log, dispatch: router}
	rig.s = &signingHandler{store: rig.store, issuer: rig.issuer, dispatch: router, oidc: oidc, auditDB: rig.audit, log: log, now: func() time.Time { return rig.now }}
	oidc.signing = rig.s

	keys := map[string]auth.User{
		"key-alice":   {ID: "u-alice", Kind: "human"}, // the desktop app
		"key-bob":     {ID: "u-bob", Kind: "human"},
		"key-plugin":  {ID: "u-plugin", Kind: "plugin"},
		"key-service": {ID: "u-service", Kind: "service"},
	}
	a := auth.NewAuthenticator(rig.issuer, func(context.Context, string) (int, error) { return 1, nil },
		func(_ context.Context, k string) (auth.User, error) {
			if u, ok := keys[k]; ok {
				return u, nil
			}
			return auth.User{}, errors.New("unknown key")
		})
	session, err := rig.issuer.Issue(auth.User{ID: "u-alice", Kind: "human", PermissionVersion: 1})
	if err != nil {
		t.Fatal(err)
	}
	delegated, err := rig.issuer.IssueDelegated(auth.User{ID: "u-alice", Kind: "human", PermissionVersion: 1}, "u-plugin", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	oauth, err := rig.issuer.IssueFor(auth.User{ID: "u-alice", Kind: "human", PermissionVersion: 1, Client: "ai"}, time.Hour, "https://omni.example.com/mcp")
	if err != nil {
		t.Fatal(err)
	}
	rig.creds = map[string]string{"session": session, "alice": "key-alice", "bob": "key-bob", "plugin": "key-plugin",
		"service": "key-service", "delegated": delegated, "oauth": oauth}

	shim := engine.NewPluginHTTPHandler(router)
	shim.ServerOnlyPrefixes = []string{"auth."}
	shim.Redeem = rig.s.redeem
	// The same patterns main.go mounts; TestCallerRoutesMountBehindAuthenticator
	// pins the middleware there.
	rig.mux = http.NewServeMux()
	rig.mux.Handle("POST /auth/sign/email/start", a.Middleware(http.HandlerFunc(rig.s.emailStart)))
	rig.mux.Handle("POST /auth/sign/email/complete", a.Middleware(http.HandlerFunc(rig.s.emailComplete)))
	rig.mux.Handle("POST /auth/sign/oidc/start", a.Middleware(http.HandlerFunc(rig.s.oidcStart)))
	rig.mux.HandleFunc("GET /auth/sign/oidc/begin", rig.s.oidcBegin)
	rig.mux.HandleFunc("GET /auth/{provider}/callback", oidc.callback)
	rig.mux.Handle("/plugin/", a.MiddlewareFor(auth.DelegatedAudience)(shim))
	return rig
}

func (rig *signRig) do(method, path, who, body string, edit ...func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if who != "" {
		r.Header.Set("Authorization", "Bearer "+rig.creds[who])
	}
	for _, f := range edit {
		f(r)
	}
	w := httptest.NewRecorder()
	rig.mux.ServeHTTP(w, r)
	return w
}

func withProof(p string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set(engine.SigningProofHeader, p) }
}

func (rig *signRig) sign(who, proof string) *httptest.ResponseRecorder {
	return rig.do("POST", "/plugin/wiki.sign", who, `{}`, withProof(proof))
}

func answerCode(w *httptest.ResponseRecorder) string {
	var out struct{ Code string }
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out.Code
}

// emailProof runs the email flow for who and returns the proof.
func (rig *signRig) emailProof(who string) string {
	rig.t.Helper()
	if w := rig.do("POST", "/auth/sign/email/start", who, ""); w.Code != 200 {
		rig.t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	w := rig.do("POST", "/auth/sign/email/complete", who, `{"code":"`+rig.code+`"}`)
	var out struct {
		Proof  string `json:"proof"`
		Method string `json:"auth_method"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 || out.Proof == "" || out.Method != "email" {
		rig.t.Fatalf("complete: %d %s", w.Code, w.Body)
	}
	return out.Proof
}

// beginOIDC starts the OIDC flow for who and opens the begin URL.
func (rig *signRig) beginOIDC(who, redirect string) *httptest.ResponseRecorder {
	rig.t.Helper()
	w := rig.do("POST", "/auth/sign/oidc/start", who, `{"connection":"corp","redirect":"`+redirect+`"}`)
	var out struct{ URL string }
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
		rig.t.Fatalf("oidc start: %d %s", w.Code, w.Body)
	}
	return rig.do("GET", strings.TrimPrefix(out.URL, "https://omni.example.com"), "", "")
}

// callback returns the browser from the provider after begin.
func (rig *signRig) callback(begin *httptest.ResponseRecorder, query string) *httptest.ResponseRecorder {
	rig.t.Helper()
	loc, err := url.Parse(begin.Header().Get("Location"))
	if err != nil || begin.Code != http.StatusFound {
		rig.t.Fatalf("begin: %d %s", begin.Code, begin.Body)
	}
	return rig.do("GET", "/auth/corp/callback?"+query+"&state="+url.QueryEscape(loc.Query().Get("state")), "", "", func(r *http.Request) {
		for _, c := range begin.Result().Cookies() {
			r.AddCookie(c)
		}
	})
}

// result is the fragment a flow returned to the app with.
func (rig *signRig) result(w *httptest.ResponseRecorder) url.Values {
	rig.t.Helper()
	base, frag, ok := strings.Cut(w.Header().Get("Location"), "#")
	if w.Code != http.StatusFound || !ok || base != signRedirect {
		rig.t.Fatalf("flow ended at %d %q: %s", w.Code, w.Header().Get("Location"), w.Body)
	}
	v, _ := url.ParseQuery(frag)
	return v
}

func (rig *signRig) denied(action, reason string) bool {
	for i, s := range rig.audit.stmts {
		if strings.Contains(s, "INSERT INTO auditevents") && rig.audit.args[i][3] == action && rig.audit.args[i][6] == "denied" &&
			strings.Contains(fmt.Sprint(rig.audit.args[i][7]), reason) {
			return true
		}
	}
	return false
}

// The email flow end to end: the code goes to the stored address whatever the
// client says, and the proof works once.
func TestSigningByEmail(t *testing.T) {
	for _, who := range []string{"session", "alice"} { // web app, desktop app
		rig := newSignRig(t)
		rig.do("POST", "/auth/sign/email/start?email=evil@example.com", who, `{"email":"evil@example.com"}`)
		w := rig.do("POST", "/auth/sign/email/complete", who, `{"code":"`+rig.code+`","email":"evil@example.com","auth_time":1}`)
		for _, h := range []string{"auth.email.sign.start", "auth.email.sign.complete"} {
			got := rig.conn.requests(h)
			if len(got) != 1 || !strings.Contains(string(got[0].Body), `"email":"Alice@example.com"`) || got[0].Identity.Kind != pluginproto.KindServer {
				t.Fatalf("%s: %s dispatched %+v", who, h, got)
			}
		}
		var out struct{ Proof string }
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		if w := rig.sign(who, out.Proof); w.Code != 200 {
			t.Fatalf("%s: sign: %d %s", who, w.Code, w.Body)
		}
		id := rig.conn.requests("wiki.sign")[0].Identity
		if id.UserID != "u-alice" || id.AuthMethod != "email" || id.AuthTime != rig.now.Unix() {
			t.Errorf("%s: vouched %+v", who, id)
		}
		if w := rig.sign(who, out.Proof); w.Code != 403 || answerCode(w) != engine.CodeProofUsed {
			t.Errorf("%s: second use: %d %s", who, w.Code, w.Body)
		}
		if n := len(rig.conn.requests("wiki.sign")); n != 1 {
			t.Errorf("%s: the plugin ran %d times", who, n)
		}
	}
}

func TestSigningByEmailRefusals(t *testing.T) {
	rig := newSignRig(t)
	if w := rig.do("POST", "/auth/sign/email/complete", "alice", `{"code":"000000"}`); w.Code != 403 || answerCode(w) != codeSignCode {
		t.Errorf("wrong code: %d %s", w.Code, w.Body)
	}
	if !rig.denied("signing.proof.mint", "email code refused") {
		t.Error("a refused code left no trail row")
	}
	complete := func(a any, err error) {
		rig.conn.answer["auth.email.sign.complete"] = func(map[string]any) (any, error) { return a, err }
	}
	// Answers that do not say "this address, for signing", such as a login's.
	for _, a := range []any{
		map[string]any{"user_id": "u-alice", "kind": "human"},
		map[string]any{"email": "alice@example.com"},
		map[string]any{"email": "alice@example.com", "purpose": "login"},
		map[string]any{"email": "bob@example.com", "purpose": "sign"},
		nil,
	} {
		complete(a, nil)
		if w := rig.do("POST", "/auth/sign/email/complete", "alice", `{"code":"1"}`); w.Code != 502 || strings.Contains(w.Body.String(), "proof") {
			t.Errorf("answer %v: %d %s", a, w.Code, w.Body)
		}
	}
	rig.conn.answer["auth.email.sign.start"] = func(map[string]any) (any, error) {
		return nil, &engine.PluginRPCError{Code: pluginproto.CodeRateLimited}
	}
	if w := rig.do("POST", "/auth/sign/email/start", "alice", ""); w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Errorf("budget spent: %d %s", w.Code, w.Body)
	}
}

// An auth plugin from before signing serves no signing handlers: the caller is
// told so, and the plugin's login handlers are never asked instead.
func TestSigningByEmailWithAnOlderPlugin(t *testing.T) {
	rig := newSignRig(t)
	router := engine.NewPluginRouter()
	old := &scriptConn{router: router}
	if err := router.Register(old, engine.RegisterPayload{Handlers: []string{"auth.describe", "auth.email.start", "auth.email.complete"}}); err != nil {
		t.Fatal(err)
	}
	rig.s.dispatch = router
	for path, body := range map[string]string{"/auth/sign/email/start": "", "/auth/sign/email/complete": `{"code":"1"}`} {
		if w := rig.do("POST", path, "alice", body); w.Code != 503 || answerCode(w) != codeSignUnavailable {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	if len(old.seen) != 0 {
		t.Errorf("asked the old plugin: %+v", old.seen)
	}
}

// Only a person on their own credential can start or use a signing.
func TestSigningIsForPeople(t *testing.T) {
	rig := newSignRig(t)
	proof := rig.emailProof("alice")
	for who, status := range map[string]int{"": 401, "plugin": 403, "service": 403, "delegated": 401, "oauth": 401} {
		for path, body := range map[string]string{
			"/auth/sign/email/start":    "",
			"/auth/sign/email/complete": `{"code":"` + rig.code + `"}`,
			"/auth/sign/oidc/start":     `{"connection":"corp","redirect":"` + signRedirect + `"}`,
		} {
			if w := rig.do("POST", path, who, body); w.Code != status || strings.Contains(w.Body.String(), `"proof"`) {
				t.Errorf("%q %s: %d %s, want %d", who, path, w.Code, w.Body, status)
			}
		}
	}
	// A plugin holding the person's delegated token and their proof still
	// cannot sign for them, and does not spend the proof by trying.
	for who, code := range map[string]string{"delegated": engine.CodeProofForeign, "plugin": engine.CodeProofForeign,
		"service": engine.CodeProofForeign, "bob": engine.CodeProofForeign} {
		if w := rig.sign(who, proof); w.Code != 403 || answerCode(w) != code {
			t.Errorf("%s with alice's proof: %d %s", who, w.Code, w.Body)
		}
	}
	if len(rig.conn.requests("wiki.sign")) != 0 {
		t.Fatal("a refused proof reached the plugin")
	}
	if w := rig.sign("session", proof); w.Code != 200 {
		t.Errorf("alice's own use after the attempts: %d %s", w.Code, w.Body)
	}
}

func TestProofRefusals(t *testing.T) {
	rig := newSignRig(t)
	refused := func(name, proof, code string, status int) {
		t.Helper()
		if w := rig.sign("alice", proof); w.Code != status || answerCode(w) != code {
			t.Errorf("%s: %d %s, want %d %s", name, w.Code, w.Body, status, code)
		}
		if !rig.denied("signing.proof.use", code) {
			t.Errorf("%s: no trail row", name)
		}
	}
	refused("empty", "", engine.CodeProofInvalid, 403)
	refused("garbage", "nonsense", engine.CodeProofInvalid, 403)
	refused("session token", rig.creds["session"], engine.CodeProofInvalid, 403)
	refused("delegated token", rig.creds["delegated"], engine.CodeProofInvalid, 403)
	refused("oauth token", rig.creds["oauth"], engine.CodeProofInvalid, 403)
	refused("api key", rig.creds["alice"], engine.CodeProofInvalid, 403)

	proof := rig.emailProof("alice")
	// The use could not be recorded: refused, and still usable afterwards.
	rig.store.err = errors.New("database down")
	refused("no ledger", proof, engine.CodeProofUnavailable, 503)
	rig.store.err = nil
	// Signed out everywhere, or grants changed, since the mint.
	a := rig.store.accounts["u-alice"]
	rig.store.accounts["u-alice"] = signingAccount{Email: a.Email, Kind: a.Kind, Version: 2}
	refused("ended sessions", proof, engine.CodeProofInvalid, 403)
	delete(rig.store.accounts, "u-alice")
	refused("disabled account", proof, engine.CodeProofInvalid, 403)
	rig.store.accounts["u-alice"] = a
	rig.now = rig.now.Add(auth.SigningTTL + time.Second)
	refused("expired", proof, engine.CodeProofExpired, 403)

	if n := len(rig.conn.requests("wiki.sign")); n != 0 {
		t.Errorf("%d refused calls reached the plugin", n)
	}
	// The proof is nowhere a bearer.
	rig.now = time.Now()
	rig.creds["proof"] = rig.emailProof("alice")
	for _, path := range []string{"/plugin/wiki.sign", "/auth/sign/email/start"} {
		if w := rig.do("POST", path, "proof", `{}`); w.Code != 401 {
			t.Errorf("proof as a bearer on %s: %d", path, w.Code)
		}
	}
}

// Of any number of simultaneous uses exactly one wins.
func TestProofIsUsedOnceConcurrently(t *testing.T) {
	rig := newSignRig(t)
	rig.s.auditDB = nil // recordingAdminDB is not for concurrent use
	proof := rig.emailProof("alice")
	const n = 32
	codes := make([]int, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			codes[i] = rig.sign("alice", proof).Code
		}()
	}
	close(start)
	wg.Wait()
	won := 0
	for _, c := range codes {
		switch c {
		case 200:
			won++
		case 403:
		default:
			t.Errorf("unexpected status %d", c)
		}
	}
	if ran := len(rig.conn.requests("wiki.sign")); won != 1 || ran != 1 {
		t.Errorf("%d uses won and the plugin ran %d times, want 1 and 1", won, ran)
	}
}

func TestSigningByOIDC(t *testing.T) {
	rig := newSignRig(t)
	rig.authTime = rig.now.Add(-time.Minute).Unix()
	w := rig.callback(rig.beginOIDC("alice", signRedirect), "code=c")
	got := rig.result(w)
	if got.Get("signing_proof") == "" || len(got) != 1 {
		t.Fatalf("result = %v", got)
	}
	if w := rig.sign("alice", got.Get("signing_proof")); w.Code != 200 {
		t.Fatalf("sign: %d %s", w.Code, w.Body)
	}
	if id := rig.conn.requests("wiki.sign")[0].Identity; id.AuthMethod != "oidc" || id.AuthTime != rig.authTime {
		t.Errorf("vouched %+v", id)
	}
	// A native client's loopback listener reads it from the query.
	w = rig.callback(rig.beginOIDC("alice", "http://127.0.0.1:9000/cb?n=1"), "code=c")
	if loc := w.Header().Get("Location"); !strings.HasPrefix(loc, "http://127.0.0.1:9000/cb?n=1&signing_proof=") {
		t.Errorf("loopback redirect = %q", loc)
	}
	// Nothing here may link or create: the resolver that can is never asked.
	if len(rig.conn.requests("auth.resolve")) != 0 {
		t.Error("the signing flow resolved an identity through auth.resolve")
	}
}

func TestSigningByOIDCRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		edit  func(*signRig) // after begin, before the callback
		query string
		code  string
	}{
		"another account":     {func(r *signRig) { r.subject = "sub-bob" }, "code=c", codeSignIdentity},
		"unknown identity":    {func(r *signRig) { r.subject = "sub-nobody" }, "code=c", codeSignIdentity},
		"auth_time missing":   {func(r *signRig) { r.authTime = 0 }, "code=c", codeSignNotFresh},
		"auth_time old":       {func(r *signRig) { r.authTime = r.now.Add(-6 * time.Minute).Unix() }, "code=c", codeSignNotFresh},
		"auth_time ahead":     {func(r *signRig) { r.authTime = r.now.Add(time.Hour).Unix() }, "code=c", codeSignNotFresh},
		"provider error":      {func(*signRig) {}, "error=access_denied", codeSignDeclined},
		"flow expired":        {func(r *signRig) { r.now = r.now.Add(signFlowTTL); r.authTime = r.now.Unix() }, "code=c", codeSignFailed},
		"account disabled":    {func(r *signRig) { delete(r.store.accounts, "u-alice") }, "code=c", codeSignNotAllowed},
		"signed out meantime": {func(r *signRig) { r.store.accounts["u-alice"] = signingAccount{Kind: "human", Version: 2} }, "code=c", codeSignNotAllowed},
		"exchange failed": {func(r *signRig) {
			r.conn.answer["auth.oidc.complete"] = func(map[string]any) (any, error) { return nil, &engine.PluginRPCError{Code: "HANDLER_ERROR"} }
		}, "code=c", codeSignFailed},
	} {
		rig := newSignRig(t)
		begin := rig.beginOIDC("alice", signRedirect)
		tc.edit(rig)
		got := rig.result(rig.callback(begin, tc.query))
		if got.Get("signing_error") != tc.code || got.Get("signing_proof") != "" || got.Get("token") != "" {
			t.Errorf("%s: %v, want %s", name, got, tc.code)
		}
		if !rig.denied("signing.proof.mint", "") {
			t.Errorf("%s: no trail row", name)
		}
	}
}

// An older auth plugin ignores the request for a fresh sign-in. It is refused
// before the browser leaves, and its callback could not yield a proof either
// ("auth_time missing" above).
func TestSigningByOIDCWithAnOlderPlugin(t *testing.T) {
	rig := newSignRig(t)
	rig.conn.answer["auth.oidc.begin"] = func(b map[string]any) (any, error) {
		return map[string]any{"url": "https://idp.example.com/auth?state=" + b["state"].(string)}, nil
	}
	w := rig.beginOIDC("alice", signRedirect)
	if got := rig.result(w); got.Get("signing_error") != codeSignUnavailable {
		t.Errorf("result = %v", got)
	}
	if len(w.Result().Cookies()) != 0 {
		t.Error("a refused flow left a state cookie")
	}
}

func TestSigningOIDCStartValidation(t *testing.T) {
	rig := newSignRig(t)
	for name, body := range map[string]string{
		"open redirect":   `{"connection":"corp","redirect":"https://evil.example/"}`,
		"no redirect":     `{"connection":"corp"}`,
		"consent page":    `{"connection":"corp","redirect":"/oauth/continue"}`,
		"has a fragment":  `{"connection":"corp","redirect":"https://app.example.com/#x"}`,
		"unknown sign-in": `{"connection":"nosuch","redirect":"` + signRedirect + `"}`,
		"not json":        `x`,
	} {
		if w := rig.do("POST", "/auth/sign/oidc/start", "alice", body); w.Code < 400 || strings.Contains(w.Body.String(), "ticket") {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	// Tickets: expired, forged, and other payloads sealed with the same key.
	w := rig.do("POST", "/auth/sign/oidc/start", "alice", `{"connection":"corp","redirect":"`+signRedirect+`"}`)
	var out struct{ URL string }
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	ticket := strings.TrimPrefix(out.URL, "https://omni.example.com")
	rig.now = rig.now.Add(signTicketTTL)
	state := rig.s.oidc.sealState(oauthState{State: "s", Purpose: signPurpose, UserID: "u-alice"})
	for name, path := range map[string]string{"expired": ticket, "absent": "/auth/sign/oidc/begin", "forged": "/auth/sign/oidc/begin?ticket=a.b",
		"a state cookie": "/auth/sign/oidc/begin?ticket=" + url.QueryEscape(state)} {
		if w := rig.do("GET", path, "", ""); w.Code != 400 {
			t.Errorf("%s ticket: %d", name, w.Code)
		}
	}
}

// The two flows share a callback and a sealing key, and neither's state works
// for the other: a signing state signs nobody in, a login state and a ticket
// mint no proof.
func TestSigningAndLoginStatesDoNotCross(t *testing.T) {
	rig := newSignRig(t)
	call := func(sealed, query string) *httptest.ResponseRecorder {
		return rig.do("GET", "/auth/corp/callback?"+query, "", "", func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: hostPrefixedCookie("https://omni.example.com", stateCookie), Value: sealed})
		})
	}
	o := rig.s.oidc
	sign := oauthState{State: "s1", Verifier: "v", Redirect: signRedirect, Purpose: signPurpose, UserID: "u-alice", Version: 1, Connection: "corp", Started: rig.now.Unix()}
	other := sign
	other.Connection = "other"
	ticket, _ := json.Marshal(signTicket{Kind: signTicketKind, UserID: "u-alice", Connection: "corp", Redirect: signRedirect})
	for name, w := range map[string]*httptest.ResponseRecorder{
		"signing state, wrong state param": call(o.sealState(sign), "code=c&state=nope"),
		"signing state, no state param":    call(o.sealState(sign), "code=c"),
		"ticket as the state cookie":       call(o.sealBytes(ticket), "code=c"),
	} {
		if w.Code != 400 {
			t.Errorf("%s: %d %s", name, w.Code, w.Header().Get("Location"))
		}
	}
	if got := rig.result(call(o.sealState(other), "code=c&state=s1")); got.Get("signing_error") != codeSignFailed {
		t.Errorf("state for another connection: %v", got)
	}
	if n := len(rig.conn.requests("auth.oidc.complete")); n != 0 {
		t.Errorf("%d refused callbacks reached the provider", n)
	}
	// A login that comes back with a perfectly fresh auth_time is a login.
	w := call(o.sealState(oauthState{State: "s2", Verifier: "v", Redirect: signRedirect}), "code=c&state=s2")
	if loc := w.Header().Get("Location"); !strings.HasPrefix(loc, signRedirect+"#token=") {
		t.Errorf("a login produced %q", w.Header().Get("Location"))
	}
}

// No trail row holds a proof or a code, and each outcome has one.
func TestSigningTrailHoldsNoSecret(t *testing.T) {
	rig := newSignRig(t)
	proof := rig.emailProof("alice")
	rig.sign("alice", proof)
	rig.sign("alice", proof)
	rig.do("POST", "/auth/sign/email/complete", "alice", `{"code":"864209"}`)
	got := map[string]int{}
	for i, s := range rig.audit.stmts {
		row := fmt.Sprint(rig.audit.args[i]...)
		for _, secret := range []string{proof, strings.Split(proof, ".")[2], rig.code, "864209"} {
			if strings.Contains(row, secret) {
				t.Errorf("trail row holds a secret: %s", row)
			}
		}
		if strings.Contains(s, "INSERT INTO auditevents") {
			got[fmt.Sprint(rig.audit.args[i][3], " ", rig.audit.args[i][6])]++
			if rig.audit.args[i][0] != "u-alice" {
				t.Errorf("row names actor %v", rig.audit.args[i][0])
			}
		}
	}
	for _, want := range []string{"signing.proof.mint ok", "signing.proof.mint denied", "signing.proof.use ok", "signing.proof.use denied"} {
		if got[want] != 1 {
			t.Errorf("%q rows = %d, want 1 (%v)", want, got[want], got)
		}
	}
}

// The proof is accepted beside POST /plugin/<handler> only.
func TestMCPRefusesASigningProof(t *testing.T) {
	reached := false
	tools := &mcpTools{guide: mcpGuide, plugins: &mcpPlugins{
		tools: func() []pluginproto.ToolSpec {
			return []pluginproto.ToolSpec{{Name: "wiki.sign", Description: "sign"}}
		},
		call: func(context.Context, string, []byte) ([]byte, error) { reached = true; return []byte(`"ok"`), nil },
	}}
	h := mcpHandler(mcpServer(tools, nil))
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wiki_sign","arguments":{}}}`
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(call))
	r.Header.Set(engine.SigningProofHeader, "p")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 400 || reached {
		t.Errorf("with a proof: %d, reached=%v", w.Code, reached)
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/mcp", strings.NewReader(call)))
	if !reached {
		t.Error("the same call without a proof must run, or this test proves nothing")
	}
}

// Every way into a plugin is either the /plugin proxy or a dispatch by the
// server as itself, and only the proxy writes the fresh sign-in fields. A new
// transport that dispatches on its own fails here until it is considered.
func TestOnlyThePluginProxyVouchesForASignIn(t *testing.T) {
	dispatch := regexp.MustCompile(`\.Dispatch\(.*`)
	vouch := regexp.MustCompile(`AuthTime\b.*[^=!<>]=[^=]|AuthMethod\b.*[^=!<>]=[^=]`)
	for _, dir := range []string{".", "../../internal/engine"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("%s: %v %v", dir, files, err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			proxy := filepath.Base(f) == "plugin_http.go"
			for _, line := range strings.Split(string(src), "\n") {
				if c := strings.TrimSpace(line); strings.HasPrefix(c, "//") {
					continue
				}
				if m := dispatch.FindString(line); m != "" && !proxy && !strings.Contains(m, "pluginproto.ServerIdentity()") {
					t.Errorf("%s dispatches to a plugin for somebody else: %s", f, m)
				}
				if strings.Contains(line, "dentity.Auth") && vouch.MatchString(line) && !proxy {
					t.Errorf("%s sets a fresh sign-in: %s", f, line)
				}
			}
		}
	}
}
