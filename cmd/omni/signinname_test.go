package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
)

// signInNameDDL is the part of schema/core-*.dsl a sign-in touches.
var signInNameDDL = []string{
	`CREATE EXTENSION IF NOT EXISTS ltree`,
	`CREATE TABLE users(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), email text NOT NULL UNIQUE, name text, kind text NOT NULL DEFAULT 'human', permission_version int NOT NULL DEFAULT 0, disabled bool NOT NULL DEFAULT false)`,
	`CREATE TABLE oauthidentities(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid NOT NULL REFERENCES users(id), provider text NOT NULL, subject text NOT NULL, email text, UNIQUE(provider, subject))`,
	`CREATE TABLE groups(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), path ltree)`,
	`CREATE TABLE signuprules(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), effect text NOT NULL, domain text NOT NULL, group_id uuid REFERENCES groups(id), role_id uuid)`,
	`CREATE TABLE auditevents(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), occurred_at timestamptz DEFAULT now(), actor_id text, actor_kind text, actor_name text, action text, resource_type text, resource_id text, group_id uuid, before jsonb, after jsonb, result text, message text, source text, request_ip text, origin text, via_id text)`,
}

type signInRig struct {
	t    *testing.T
	pool *pgxpool.Pool
	conn *fakeAuthConn
	h    *oidcHandler
}

func newSignInRig(t *testing.T) *signInRig {
	t.Helper()
	pool := sharedScratchDB(t, "omni_signin_name_test", signInNameDDL)
	conn := &fakeAuthConn{t: t}
	h := thinRouterHandler(t, conn)
	h.pool, h.issuer = pool, auth.NewIssuer([]byte("test-secret-test-secret-test-sec"), time.Hour)
	if _, err := pool.Exec(context.Background(), `INSERT INTO signuprules(effect, domain) VALUES ('allow', 'example.com')`); err != nil {
		t.Fatal(err)
	}
	return &signInRig{t, pool, conn, h}
}

// signIn runs the browser's return from the provider, which says claims about
// email, and answers the status.
func (g *signInRig) signIn(email string, claims map[string]any) int {
	g.t.Helper()
	id := map[string]any{"provider": "corp", "subject": "sub-" + email, "email": email, "verified": true}
	for k, v := range claims {
		id[k] = v
	}
	raw, _ := json.Marshal(id)
	g.conn.complete = string(raw)
	req := httptest.NewRequest(http.MethodGet, "/auth/corp/callback?code=c&state=s", nil)
	req.SetPathValue("provider", "corp")
	req.AddCookie(&http.Cookie{Name: hostPrefixedCookie(g.h.redirectBase, stateCookie), Value: g.h.sealState(oauthState{State: "s"})})
	rec := httptest.NewRecorder()
	g.h.callback(rec, req)
	return rec.Code
}

func (g *signInRig) name(email string) string {
	g.t.Helper()
	var name *string
	if err := g.pool.QueryRow(context.Background(), `SELECT name FROM users WHERE email = $1`, email).Scan(&name); err != nil {
		g.t.Fatal(err)
	}
	if name == nil {
		return "<none>"
	}
	return *name
}

// trail is every recorded change of a name, as "actor kind before after message".
func (g *signInRig) trail(email string) []string {
	g.t.Helper()
	rows, err := g.pool.Query(context.Background(), `SELECT (a.actor_id = u.id::text)::text || ' ' || a.actor_kind || ' ' || a.before::text || ' ' || a.after::text || ' ' || a.source || ': ' || a.message
		FROM auditevents a JOIN users u ON u.id::text = a.resource_id WHERE a.action = 'update' AND a.resource_type = 'users' AND u.email = $1`, email)
	if err != nil {
		g.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			g.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// Sequential: these share the omni_signin_name_test database.

func TestSignInFillsAnEmptyName(t *testing.T) {
	g := newSignInRig(t)
	if code := g.signIn("new@example.com", map[string]any{"name": " Rita\u202e \n Quay "}); code != http.StatusOK {
		t.Fatalf("sign-in: %d", code)
	}
	if got := g.name("new@example.com"); got != "Rita Quay" {
		t.Errorf("a new account is called %q", got)
	}
	want := `true human {"name": null} {"name": "Rita Quay"} auth: name taken from the sign-in provider corp; the account had none`
	if got := g.trail("new@example.com"); len(got) != 1 || got[0] != want {
		t.Errorf("trail:\n%q\nwant\n%q", got, want)
	}
	// What the provider says later changes nothing, and is no event.
	if code := g.signIn("new@example.com", map[string]any{"name": "Somebody Else"}); code != http.StatusOK {
		t.Fatalf("second sign-in: %d", code)
	}
	if got := g.name("new@example.com"); got != "Rita Quay" || len(g.trail("new@example.com")) != 1 {
		t.Errorf("after another name: %q, %q", got, g.trail("new@example.com"))
	}

	// An account that is there already, without a name, or with blanks for one.
	for i, was := range []any{nil, "", " \t "} {
		email := fmt.Sprintf("old%d@example.com", i)
		var id string
		if err := g.pool.QueryRow(context.Background(), `INSERT INTO users(email, name) VALUES ($1, $2) RETURNING id::text`, email, was).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := g.pool.Exec(context.Background(), `INSERT INTO oauthidentities(user_id, provider, subject) VALUES ($1::uuid, 'corp', $2)`, id, "sub-"+email); err != nil {
			t.Fatal(err)
		}
		if code := g.signIn(email, map[string]any{"given_name": "Ola", "family_name": "Berg"}); code != http.StatusOK || g.name(email) != "Ola Berg" {
			t.Errorf("an account called %q: %d, now %q", was, code, g.name(email))
		}
	}

	// A provider that gives no name, or nothing one can be made of.
	for i, claims := range []map[string]any{nil, {"name": ""}, {"name": "x@example.com"}, {"name": "\u202e\u200b"}} {
		email := fmt.Sprintf("none%d@example.com", i)
		if code := g.signIn(email, claims); code != http.StatusOK || g.name(email) != "<none>" || len(g.trail(email)) != 0 {
			t.Errorf("claims %v: %d, name %q, trail %q", claims, code, g.name(email), g.trail(email))
		}
	}
}

// Only a sign-in that succeeded names an account.
func TestRefusedSignInNamesNobody(t *testing.T) {
	g := newSignInRig(t)
	for _, stmt := range []string{
		`INSERT INTO users(email, disabled) VALUES ('gone@example.com', true)`,
		`INSERT INTO users(email, kind) VALUES ('bot@example.com', 'plugin')`,
		`INSERT INTO users(email) VALUES ('unlinked@example.com'), ('unverified@example.com')`,
		`INSERT INTO oauthidentities(user_id, provider, subject) SELECT id, 'corp', 'sub-' || email FROM users WHERE email <> 'unlinked@example.com'`,
		// Closed, so that an address nobody is linked to signs nobody up.
		`UPDATE signuprules SET effect = 'deny'`,
	} {
		if _, err := g.pool.Exec(context.Background(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	for email, claims := range map[string]map[string]any{
		"gone@example.com":       {"name": "X Y"},
		"bot@example.com":        {"name": "X Y"},
		"unlinked@example.com":   {"name": "X Y"},
		"unverified@example.com": {"name": "X Y", "verified": false},
	} {
		if code := g.signIn(email, claims); code != http.StatusForbidden || g.name(email) != "<none>" {
			t.Errorf("%s: %d, name %q", email, code, g.name(email))
		}
	}
}

// A name an operator gives while a sign-in is filling one in stays, whichever of
// the two is first.
func TestFillNeverOverwrites(t *testing.T) {
	g := newSignInRig(t)
	ctx := context.Background()
	for i := range 20 {
		email := fmt.Sprintf("race%d@example.com", i)
		var id string
		if err := g.pool.QueryRow(ctx, `INSERT INTO users(email) VALUES ($1) RETURNING id::text`, email).Scan(&id); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			g.h.fillEmptyName(httptest.NewRequest(http.MethodGet, "/", nil), auth.User{ID: id, Kind: "human"}, "corp", auth.ProfileNames{Name: "From Provider"})
		}()
		go func() {
			defer wg.Done()
			<-start
			if _, err := g.pool.Exec(ctx, `UPDATE users SET name = 'By Operator' WHERE id = $1::uuid`, id); err != nil {
				t.Error(err)
			}
		}()
		close(start)
		wg.Wait()
		if got := g.name(email); got != "By Operator" {
			t.Errorf("round %d: %q", i, got)
		}
	}
}

// The signing flow reads the same answer from the provider and changes no
// account: a name must not first appear on a signature.
func TestSigningFlowNamesNobody(t *testing.T) {
	g := newSignInRig(t)
	if code := g.signIn("ann@example.com", nil); code != http.StatusOK {
		t.Fatal(code)
	}
	var id string
	if err := g.pool.QueryRow(context.Background(), `SELECT id::text FROM users WHERE email = 'ann@example.com'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	g.h.signing = &signingHandler{oidc: g.h, store: pgSigningStore{db: g.pool}, auditDB: g.pool, issuer: g.h.issuer, dispatch: g.h.dispatch, now: time.Now, log: g.h.log}
	g.conn.complete = fmt.Sprintf(`{"provider":"corp","subject":"sub-ann@example.com","email":"ann@example.com","verified":true,"name":"Ann Ash","auth_time":%d}`, time.Now().Unix())
	req := httptest.NewRequest(http.MethodGet, "/auth/corp/callback?code=c&state=s", nil)
	req.SetPathValue("provider", "corp")
	req.AddCookie(&http.Cookie{Name: hostPrefixedCookie(g.h.redirectBase, stateCookie), Value: g.h.sealState(oauthState{
		State: "s", Redirect: "http://127.0.0.1:1/done", Purpose: signPurpose, UserID: id, Connection: "corp", Started: time.Now().Unix()})})
	rec := httptest.NewRecorder()
	g.h.callback(rec, req)
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "signing_proof=") {
		t.Fatalf("no proof: %d %s", rec.Code, loc)
	}
	if got := g.name("ann@example.com"); got != "<none>" {
		t.Errorf("signing named the account %q", got)
	}
}
