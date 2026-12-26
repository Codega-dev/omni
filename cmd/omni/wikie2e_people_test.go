//go:build e2e

package main

import (
	"bytes"
	"cmp"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// --- a sign-in provider ----------------------------------------------------------

const (
	idpName   = "corp"
	idpClient = "omni-e2e"
)

// testIdP is an OpenID Connect provider for the test's own people, on loopback.
// It exists only in this test, and omni treats it as any other: discovery, PKCE,
// a client secret, RS256 tokens. It has accounts with passwords and a session
// cookie, asks for the password again when told prompt=login, and reports as
// auth_time when the password was last given.
type testIdP struct {
	url, secret string
	key         *rsa.PrivateKey

	mu       sync.Mutex
	accounts map[string]string // email to password
	names    map[string]string // email to the name claim, for those who have one
	sessions map[string]*idpSession
	codes    map[string]idpCode
	// keepSession makes it ignore prompt=login, as some providers do.
	keepSession bool
}

type idpSession struct {
	email string
	at    time.Time // when the password was given
}

type idpCode struct {
	idpSession
	redirect, challenge string
}

func randomText() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func newTestIdP(t *testing.T) *testIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &testIdP{key: key, secret: randomText(), accounts: map[string]string{}, names: map[string]string{}, sessions: map[string]*idpSession{}, codes: map[string]idpCode{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		idpJSON(w, map[string]any{"issuer": p.url, "authorization_endpoint": p.url + "/authorize", "token_endpoint": p.url + "/token",
			"jwks_uri": p.url + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		b64 := base64.RawURLEncoding.EncodeToString
		idpJSON(w, map[string]any{"keys": []any{map[string]any{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k",
			"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes())}}})
	})
	mux.HandleFunc("GET /authorize", p.authorize)
	mux.HandleFunc("POST /authorize", p.password)
	mux.HandleFunc("POST /token", p.token)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	p.url = srv.URL
	return p
}

func idpJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (p *testIdP) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if c, err := r.Cookie("idp"); err == nil {
		p.mu.Lock()
		s := p.sessions[c.Value]
		again := q.Get("prompt") == "login" && !p.keepSession
		p.mu.Unlock()
		if s != nil && !again {
			p.issue(w, r, *s)
			return
		}
	}
	// The password form, which answers to this same address. browse knows it by the
	// status; a browser shows it.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = io.WriteString(w, `<!doctype html><title>Sign in</title><form method="post">
<input name="email" type="email"><input name="password" type="password"><button>Sign in</button></form>`)
}

func (p *testIdP) password(w http.ResponseWriter, r *http.Request) {
	email, pass := r.PostFormValue("email"), r.PostFormValue("password")
	p.mu.Lock()
	want, ok := p.accounts[email]
	s := &idpSession{email: email, at: time.Now()}
	id := randomText()
	if ok && want == pass {
		p.sessions[id] = s
	}
	p.mu.Unlock()
	if !ok || want != pass {
		http.Error(w, "wrong password", http.StatusForbidden)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "idp", Value: id, Path: "/", HttpOnly: true})
	p.issue(w, r, *s)
}

func (p *testIdP) issue(w http.ResponseWriter, r *http.Request, s idpSession) {
	q := r.URL.Query()
	if q.Get("client_id") != idpClient || q.Get("code_challenge_method") != "S256" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	code := randomText()
	p.mu.Lock()
	p.codes[code] = idpCode{idpSession: s, redirect: q.Get("redirect_uri"), challenge: q.Get("code_challenge")}
	p.mu.Unlock()
	http.Redirect(w, r, q.Get("redirect_uri")+"?"+url.Values{"code": {code}, "state": {q.Get("state")}}.Encode(), http.StatusFound)
}

func (p *testIdP) token(w http.ResponseWriter, r *http.Request) {
	id, secret, ok := r.BasicAuth()
	if !ok {
		id, secret = r.PostFormValue("client_id"), r.PostFormValue("client_secret")
	}
	p.mu.Lock()
	c, found := p.codes[r.PostFormValue("code")]
	name, named := p.names[c.email]
	delete(p.codes, r.PostFormValue("code"))
	p.mu.Unlock()
	sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
	b64 := base64.RawURLEncoding.EncodeToString
	if id != idpClient || secret != p.secret {
		http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
		return
	}
	if !found || c.redirect != r.PostFormValue("redirect_uri") || c.challenge != b64(sum[:]) {
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
		return
	}
	says := map[string]any{"iss": p.url, "aud": idpClient, "sub": "sub-" + c.email, "email": c.email, "email_verified": true,
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(), "auth_time": c.at.Unix()}
	if named {
		says["name"] = name
	}
	claims, _ := json.Marshal(says)
	signed := b64([]byte(`{"alg":"RS256","kid":"k"}`)) + "." + b64(claims)
	hash := sha256.Sum256([]byte(signed))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, hash[:])
	idpJSON(w, map[string]any{"access_token": randomText(), "token_type": "Bearer", "id_token": signed + "." + b64(sig)})
}

// --- people -------------------------------------------------------------------------

// person is somebody with a browser and a client that holds their credential.
type person struct {
	in       *install
	email    string
	id       string // users.id
	key      string // the bearer their client sends
	browser  *http.Client
	patience time.Duration // how long their client waits for an answer; 0 is a minute
}

// calls has the provider say name of email from now on.
func (p *testIdP) calls(email, name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.names[email] = name
}

// password is the person's at the provider.
func (p *person) password() string {
	p.in.idp.mu.Lock()
	defer p.in.idp.mu.Unlock()
	return p.in.idp.accounts[p.email]
}

// newPerson gives email an account at the provider, and nothing in omni.
func (in *install) newPerson(email string) *person {
	in.idp.mu.Lock()
	in.idp.accounts[email] = randomText()
	in.idp.mu.Unlock()
	jar, _ := cookiejar.New(nil)
	return &person{in: in, email: email, browser: &http.Client{Jar: jar, Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// clientAddress is where a desktop client would wait for the browser to come
// back. Nothing listens there: browse stops at it.
const clientAddress = "http://127.0.0.1:1/done"

// browse opens address and follows it as a browser does, giving the provider the
// person's password where it asks, until it comes back to clientAddress. It
// answers the query it came back with, or the page it ended on.
func (p *person) browse(address string) (url.Values, error) {
	for range 12 {
		res, err := p.browser.Get(address)
		if err != nil {
			return nil, err
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode == http.StatusUnauthorized && strings.HasPrefix(address, p.in.idp.url) {
			if res, err = p.browser.PostForm(address, url.Values{"email": {p.email}, "password": {p.password()}}); err != nil {
				return nil, err
			}
			body, _ = io.ReadAll(res.Body)
			res.Body.Close()
		}
		next, err := res.Location()
		if err != nil {
			return nil, fmt.Errorf("%s answered %d: %s", address, res.StatusCode, strings.TrimSpace(string(body)))
		}
		if address = next.String(); strings.HasPrefix(address, clientAddress) {
			return next.Query(), nil
		}
	}
	return nil, errors.New("too many redirects")
}

// signIn signs in with the browser, and keeps the 90-day API key a desktop
// client is given, or with tokenType "" a web client's session token.
func (p *person) signIn(tokenType string) error {
	q, err := p.browse(p.in.base + "/auth/" + idpName + "/login?" + url.Values{"redirect": {clientAddress}, "token_type": {tokenType}}.Encode())
	if err != nil {
		return err
	}
	if p.key = q.Get("token"); p.key == "" {
		return fmt.Errorf("no token came back: %v", q)
	}
	var out struct{ Viewer struct{ ID, Kind string } }
	if err := p.query(`{ viewer { id kind } }`, nil, &out); err != nil {
		return err
	}
	if out.Viewer.Kind != "human" {
		return fmt.Errorf("signed in as %+v", out.Viewer)
	}
	p.id = out.Viewer.ID
	return nil
}

// proof signs in again for signing, and answers the proof or the error code the
// browser came back with.
func (p *person) proof() (proof, code string, err error) {
	var out struct{ URL string }
	if err := p.post("/auth/sign/oidc/start", map[string]any{"connection": idpName, "redirect": clientAddress}, nil, &out); err != nil {
		return "", "", err
	}
	q, err := p.browse(out.URL)
	if err != nil {
		return "", "", err
	}
	return q.Get("signing_proof"), q.Get("signing_error"), nil
}

// answerError is an answer that is not a success.
type answerError struct {
	Status        int
	Code, Message string
}

func (e *answerError) Error() string {
	return strings.TrimSpace(fmt.Sprintf("%d %s %s", e.Status, e.Code, e.Message))
}

// codeOf is an error as "status code", "" for none: what a client tells apart.
func codeOf(err error) string {
	var a *answerError
	if errors.As(err, &a) {
		return strings.TrimSpace(fmt.Sprintf("%d %s", a.Status, a.Code))
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

// post sends one request as p.
func (p *person) post(path string, body any, header map[string]string, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, p.in.base+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.key != "" {
		req.Header.Set("Authorization", "Bearer "+p.key)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := (&http.Client{Timeout: cmp.Or(p.patience, time.Minute)}).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	got, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		e := &answerError{Status: res.StatusCode}
		if json.Unmarshal(got, e) != nil || e.Code == "" {
			e.Message = strings.TrimSpace(string(got))
		}
		return e
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(got, out)
}

// call invokes a plugin handler as p.
func (p *person) call(handler string, body, out any) error {
	if body == nil {
		body = map[string]any{}
	}
	return p.post("/plugin/"+handler, body, nil, out)
}

func (p *person) must(t *testing.T, handler string, body, out any) {
	t.Helper()
	if err := p.call(handler, body, out); err != nil {
		t.Fatalf("%s as %s: %v", handler, p.email, err)
	}
}

// query runs a GraphQL document as p. An errors array is an error.
func (p *person) query(doc string, vars map[string]any, out any) error {
	var res struct {
		Data   json.RawMessage
		Errors []struct{ Message string }
	}
	if err := p.post("/query", map[string]any{"query": doc, "variables": vars}, nil, &res); err != nil {
		return err
	}
	if len(res.Errors) > 0 {
		return errors.New(res.Errors[0].Message)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(res.Data, out)
}

// --- the subscription socket ------------------------------------------------------------

// change is one wiki.changed event. Raw is the whole frame.
type change struct {
	Draft string   `json:"draft"`
	Head  string   `json:"head"`
	Paths []string `json:"paths"`
	Raw   string   `json:"-"`
}

func (c change) String() string {
	return fmt.Sprintf("%q %s", c.Draft, strings.Join(c.Paths, " "))
}

// listener is one open wiki.changed subscription.
type listener struct {
	conn *websocket.Conn
	got  chan change  // closed when the socket ends
	seen func(change) // called as each arrives, before got has it; may be nil
	busy atomic.Int32 // events seen is being called for
}

// socketFrame is one message of the subscription protocol.
type socketFrame struct {
	Type    string          `json:"type"`
	ID      string          `json:"id,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

func subscribeFrame(id, doc string) socketFrame {
	raw, _ := json.Marshal(map[string]any{"query": doc})
	return socketFrame{Type: "subscribe", ID: id, Payload: raw}
}

// socket opens a subscription socket as p, up to connection_ack.
func (p *person) socket() (*websocket.Conn, error) {
	conn, _, err := (&websocket.Dialer{Subprotocols: []string{"graphql-transport-ws"}, HandshakeTimeout: 10 * time.Second}).
		Dial("ws"+strings.TrimPrefix(p.in.base, "http")+"/subscriptions", nil)
	if err != nil {
		return nil, err
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	hello := map[string]any{}
	if p.key != "" {
		hello["Authorization"] = "Bearer " + p.key
	}
	raw, _ := json.Marshal(hello)
	var f socketFrame
	if err := conn.WriteJSON(socketFrame{Type: "connection_init", Payload: raw}); err != nil {
		conn.Close()
		return nil, err
	}
	if err := conn.ReadJSON(&f); err != nil || f.Type != "connection_ack" {
		conn.Close()
		return nil, fmt.Errorf("no connection_ack: %s %s %v", f.Type, f.Payload, err)
	}
	return conn, nil
}

// subscribeTo opens a subscription as p, with the exchange garnish uses.
// It returns once the server has accepted or refused it.
func (p *person) subscribeTo(doc string, seen func(change)) (*listener, error) {
	conn, err := p.socket()
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*listener, error) { conn.Close(); return nil, err }
	var f socketFrame
	if err := conn.WriteJSON(subscribeFrame("1", doc)); err != nil {
		return fail(err)
	}
	// A ping sent after the subscribe is answered after it was handled; a refusal
	// comes as an error frame, before or shortly after.
	if err := conn.WriteJSON(socketFrame{Type: "ping"}); err != nil {
		return fail(err)
	}
	for pong := false; !pong; {
		if err := conn.ReadJSON(&f); err != nil {
			return fail(err)
		}
		if f.Type == "error" || f.Type == "complete" {
			return fail(fmt.Errorf("%s: %s", f.Type, f.Payload))
		}
		pong = f.Type == "pong"
	}
	_ = conn.SetReadDeadline(time.Time{})
	l := &listener{conn: conn, got: make(chan change, 1000), seen: seen}
	first := make(chan error, 1)
	go l.read(first)
	select {
	case err := <-first:
		conn.Close()
		return nil, err
	case <-time.After(300 * time.Millisecond):
	}
	return l, nil
}

const changedDoc = `subscription { events(types: ["wiki.changed"]) { eventType payload } }`

func (p *person) listen(t *testing.T, seen func(change)) *listener {
	t.Helper()
	l, err := p.subscribeTo(changedDoc, seen)
	if err != nil {
		t.Fatalf("subscribe as %s: %v", p.email, err)
	}
	t.Cleanup(func() { l.conn.Close() })
	return l
}

// read delivers events until the socket ends. A refusal that comes late goes to
// refused.
func (l *listener) read(refused chan<- error) {
	defer close(l.got)
	for {
		_, msg, err := l.conn.ReadMessage()
		if err != nil {
			return
		}
		var f struct {
			Type    string
			Payload struct {
				Data struct {
					Events struct {
						EventType string
						Payload   json.RawMessage
					}
				}
			}
		}
		_ = json.Unmarshal(msg, &f)
		if f.Type == "error" || f.Type == "complete" {
			refused <- fmt.Errorf("%s", msg)
			return
		}
		if f.Type != "next" {
			continue
		}
		var c change
		_ = json.Unmarshal(f.Payload.Data.Events.Payload, &c)
		c.Raw = string(msg)
		l.busy.Add(1)
		if l.seen != nil {
			l.seen(c)
		}
		l.got <- c
		l.busy.Add(-1)
	}
}

// next waits for an event about draft.
func (l *listener) next(t *testing.T, draft string) change {
	t.Helper()
	limit := time.After(15 * time.Second)
	for {
		select {
		case c, ok := <-l.got:
			if !ok {
				t.Fatalf("the socket ended while waiting for an event about %q", draft)
			}
			if c.Draft == draft {
				return c
			}
		case <-limit:
			t.Fatalf("no event about %q", draft)
		}
	}
}

// quiet drains what has arrived once nothing has for a moment.
func (l *listener) quiet() []change {
	var out []change
	for {
		select {
		case c, ok := <-l.got:
			if !ok {
				return out
			}
			out = append(out, c)
		case <-time.After(500 * time.Millisecond):
			if l.busy.Load() == 0 {
				return out
			}
		}
	}
}
