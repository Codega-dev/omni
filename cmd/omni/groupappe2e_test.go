package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/observability"
	"example.com/omni/internal/permissions"
)

// groupAppE2EDDL is the scratch database's schema for
// TestGroupAppEndToEnd: the groups plane the resolver and the permission
// engine read, the two scoped tables plus one personal table the app's
// token exercises, the publish tables, the OAuth store, and the audit
// trail the publish and the engine both write.
var groupAppE2EDDL = []string{
	`CREATE EXTENSION IF NOT EXISTS ltree`,
	`CREATE TABLE groups(
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
		name text NOT NULL,
		kind text NOT NULL DEFAULT 'user',
		path ltree NOT NULL UNIQUE,
		handle text UNIQUE,
		org_id uuid,
		owner_user_id uuid)`,
	`CREATE TABLE users(
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
		email text NOT NULL UNIQUE,
		kind text NOT NULL DEFAULT 'human',
		disabled boolean NOT NULL DEFAULT false,
		permission_version integer NOT NULL DEFAULT 0,
		created_at timestamptz NOT NULL DEFAULT now())`,
	`CREATE TABLE grouproles(
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
		group_id uuid NOT NULL,
		name text NOT NULL,
		template text,
		origin text)`,
	`CREATE TABLE memberships(
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id uuid NOT NULL,
		group_id uuid NOT NULL,
		group_role_id uuid,
		origin text,
		UNIQUE(user_id, group_id))`,
	`CREATE TABLE rolepermissions(
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
		group_role_id uuid NOT NULL,
		resource text NOT NULL,
		action text NOT NULL,
		effect text NOT NULL DEFAULT 'allow' CHECK(effect IN ('allow', 'deny')),
		conditions jsonb)`,
	`CREATE TABLE widgets(
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
		name text,
		group_id uuid)`,
	`CREATE TABLE profiles(
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id uuid)`,
	`CREATE TABLE webapps(
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
		group_id uuid UNIQUE,
		live_version_id uuid,
		client_id text UNIQUE,
		created_at timestamptz NOT NULL DEFAULT now(),
		updated_at timestamptz NOT NULL DEFAULT now())`,
	`CREATE TABLE webappversions(
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
		group_id uuid NOT NULL,
		label text,
		created_by uuid,
		published_at timestamptz,
		created_at timestamptz NOT NULL DEFAULT now())`,
	`CREATE TABLE webappfiles(
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
		group_id uuid NOT NULL,
		version_id uuid NOT NULL,
		path text NOT NULL,
		filename text,
		mime_type text,
		size_bytes bigint NOT NULL DEFAULT 0,
		content_hash text,
		storage_key text,
		confirmed_at timestamptz,
		uploaded_at timestamptz NOT NULL DEFAULT now(),
		UNIQUE(version_id, path))`,
	`CREATE TABLE oauthclients(
		client_id text PRIMARY KEY,
		name text,
		redirect_uris jsonb NOT NULL DEFAULT '[]')`,
	`CREATE TABLE oauthgrants(
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
		client_id text NOT NULL,
		user_id uuid NOT NULL,
		refresh_hash text NOT NULL,
		code_hash text,
		code_challenge text,
		redirect_uri text,
		resource text,
		expires_at timestamptz,
		revoked_at timestamptz,
		created_at timestamptz NOT NULL DEFAULT now())`,
	`CREATE TABLE auditevents(
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
		occurred_at timestamptz NOT NULL DEFAULT now(),
		actor_id text,
		actor_kind text,
		actor_name text,
		action text NOT NULL,
		resource_type text,
		resource_id text,
		group_id uuid,
		before jsonb,
		after jsonb,
		result text NOT NULL DEFAULT 'ok',
		message text,
		source text,
		request_ip text,
		origin text NOT NULL DEFAULT 'engine',
		via_id text)`,
}

// groupAppE2EIDs are the seeded rows the end-to-end test asserts against.
type groupAppE2EIDs struct {
	root, acct, books, sales string
	user, role               string
	salesWidget              string
	version                  string
}

func groupAppE2ESeed(t *testing.T, pool *pgxpool.Pool) groupAppE2EIDs {
	t.Helper()
	ctx := context.Background()
	seedGroup := func(name, kind, path, handle string) string {
		var id string
		err := pool.QueryRow(ctx,
			`INSERT INTO groups(name, kind, path, handle) VALUES ($1, $2, $3::ltree, NULLIF($4, '')) RETURNING id::text`,
			name, kind, path, handle).Scan(&id)
		if err != nil {
			t.Fatalf("seed group %q: %v", path, err)
		}
		return id
	}
	ids := groupAppE2EIDs{
		root:  seedGroup("system", "system", "system", ""),
		acct:  seedGroup("Accounting", "user", "system.accounting", "accounting"),
		books: seedGroup("Books", "user", "system.accounting.books", ""),
		sales: seedGroup("Sales", "user", "system.sales", ""),
	}
	var user string
	err := pool.QueryRow(ctx,
		`INSERT INTO users(email, kind) VALUES ('admin@example.com', 'human') RETURNING id::text`,
	).Scan(&user)
	if err != nil {
		t.Fatalf("seed user: %v", err)
	}
	ids.user = user
	var role string
	err = pool.QueryRow(ctx,
		`INSERT INTO grouproles(group_id, name) VALUES ($1::uuid, 'system_admin') RETURNING id::text`,
		ids.root).Scan(&role)
	if err != nil {
		t.Fatalf("seed role: %v", err)
	}
	ids.role = role
	_, err = pool.Exec(ctx,
		`INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid, $2::uuid, $3::uuid)`,
		ids.user, ids.root, ids.role)
	if err != nil {
		t.Fatalf("seed membership: %v", err)
	}
	// The root role reaches every table in the tree for the whole
	// vocabulary, mirroring what bootstrap seeds for system_admin.
	for _, resource := range []string{"widgets", "webapps"} {
		for _, action := range []string{"read", "write", "delete", "subscribe"} {
			if _, err := pool.Exec(ctx,
				`INSERT INTO rolepermissions(group_role_id, resource, action, effect) VALUES ($1::uuid, $2, $3, 'allow')`,
				ids.role, resource, action); err != nil {
				t.Fatalf("seed grant %s/%s: %v", resource, action, err)
			}
		}
	}
	seedWidget := func(name, groupID string) string {
		var id string
		err := pool.QueryRow(ctx,
			`INSERT INTO widgets(name, group_id) VALUES ($1, $2::uuid) RETURNING id::text`,
			name, groupID).Scan(&id)
		if err != nil {
			t.Fatalf("seed widget %q: %v", name, err)
		}
		return id
	}
	seedWidget("acct-1", ids.acct)
	seedWidget("acct-2", ids.acct)
	seedWidget("books-1", ids.books)
	ids.salesWidget = seedWidget("sales-1", ids.sales)
	seedWidget("root-1", ids.root)
	err = pool.QueryRow(ctx,
		`INSERT INTO webappversions(group_id, label, created_by) VALUES ($1::uuid, 'v1', $2::uuid) RETURNING id::text`,
		ids.acct, ids.user).Scan(&ids.version)
	if err != nil {
		t.Fatalf("seed version: %v", err)
	}
	return ids
}

// groupAppE2EIR is the engine's schema for the test: one scoped table the
// app reads and writes, the scoped webapps table the bound caller may
// never write, and one personal table the bound caller may never read.
func groupAppE2EIR() ir.Schema {
	field := func(name, base string, pk bool) ir.FieldDef {
		return ir.FieldDef{Name: name, Type: ir.FieldType{Base: base}, PrimaryKey: pk, Nullable: !pk}
	}
	def := func(name string, directives ir.TableDirectives, fields ...ir.FieldDef) ir.TableDef {
		byName := make(map[string]*ir.FieldDef, len(fields))
		for i := range fields {
			byName[fields[i].Name] = &fields[i]
		}
		return ir.TableDef{Name: name, Fields: fields, FieldsByName: byName, Directives: directives}
	}
	return ir.Schema{Tables: map[string]ir.TableDef{
		"Widgets": def("Widgets", ir.TableDirectives{Scoped: true},
			field("id", "uuid", true), field("name", "text", false), field("group_id", "uuid", false)),
		"WebApps": def("WebApps", ir.TableDirectives{Scoped: true},
			field("id", "uuid", true), field("group_id", "uuid", false)),
		"Profiles": def("Profiles", ir.TableDirectives{Personal: "user_id"},
			field("id", "uuid", true), field("user_id", "uuid", false)),
	}}
}

// TestGroupAppEndToEnd walks the whole group-app story over one scratch
// database: publish a small app to the accounting group, sign a person in
// through authorize → consent → PKCE exchange on the app's own host, and
// prove the token the flow issues is bound to accounting — scoped rows
// from accounting and its subgroups only, an ungrouped create anchored in
// accounting, a sales row unreachable, the identity plane and webapps
// writes refused, a refresh that keeps the audience, and a revoked grant
// whose refresh is refused.
func TestGroupAppEndToEnd(t *testing.T) {
	pool := sharedScratchDB(t, "omni_groupapp_e2e", groupAppE2EDDL)
	ctx := context.Background()
	ids := groupAppE2ESeed(t, pool)

	permEngine := permissions.New(resolvePermissions(pool))
	permEngine.SetBoundLookup(func(ctx context.Context) string {
		u, _ := auth.UserFromContext(ctx)
		return u.GroupBound
	})
	eng, err := engine.New(engine.Config{
		IR:          groupAppE2EIR(),
		Pool:        pool,
		Permissions: permEngine,
		WriteScope:  writeScope{db: pool},
		Groups:      groupResolver(pool),
		Audit:       &engine.AuditConfig{DB: pool, Log: slog.Default()},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	// --- publish a small app to accounting ------------------------------
	hosts := newAppHosts(appHostDomain)
	live := &liveApps{}
	content := "<html>accounting e2e</html>"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("key") != "apps/e2e-v1/index.html" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(content))
	}))
	t.Cleanup(srv.Close)
	pub := &appPublisher{
		db:         pool,
		gate:       writeScopeGate(pool, permEngine),
		store:      &publishStore{server: srv, keys: map[string]string{"apps/e2e-v1/index.html": content}},
		appsDir:    t.TempDir(),
		origin:     appHostPublic,
		live:       live,
		hosts:      hosts,
		log:        slog.Default(),
		appsDomain: appHostDomain,
	}
	pub.cleanupHook = func() {}
	if _, err := pool.Exec(ctx,
		`INSERT INTO webappfiles(group_id, version_id, path, filename, mime_type, size_bytes, storage_key, confirmed_at)
		 VALUES ($1::uuid, $2::uuid, 'index.html', 'index.html', 'text/html', $3, 'apps/e2e-v1/index.html', now())`,
		ids.acct, ids.version, len(content)); err != nil {
		t.Fatalf("seed version file: %v", err)
	}
	preq := httptest.NewRequest(http.MethodPost, "/apps/publish",
		strings.NewReader(`{"version_id":"`+ids.version+`"}`))
	preq = preq.WithContext(auth.WithUser(ctx, auth.User{ID: ids.user, Kind: "human"}))
	pw := httptest.NewRecorder()
	appPublishHandler(pub).ServeHTTP(pw, preq)
	if pw.Code != http.StatusOK {
		t.Fatalf("publish: %d %s", pw.Code, pw.Body.String())
	}
	var reply struct {
		VersionID string `json:"version_id"`
		GroupID   string `json:"group_id"`
		URL       string `json:"url"`
	}
	if err := json.Unmarshal(pw.Body.Bytes(), &reply); err != nil {
		t.Fatalf("publish reply: %v", err)
	}
	acctOrigin := appOrigin(appHostPublic, "accounting", appHostDomain)
	if reply.URL != acctOrigin+"/" || reply.GroupID != ids.acct {
		t.Fatalf("publish reply = %+v, want url %q group %q", reply, acctOrigin+"/", ids.acct)
	}
	route, ok := hosts.ByOrigin(acctOrigin)
	if !ok {
		t.Fatalf("no route registered for %q", acctOrigin)
	}
	var clientID string
	if err := pool.QueryRow(ctx,
		`SELECT client_id FROM webapps WHERE group_id = $1::uuid`, ids.acct).Scan(&clientID); err != nil {
		t.Fatalf("read app client: %v", err)
	}

	// --- the app host and the authorization server -----------------------
	iss := auth.NewIssuer([]byte("groupapp-e2e-secret"), 15*time.Minute)
	authn := auth.NewAuthenticator(iss, versionLookup(pool), nil)
	authn.SetBoundLookup(appBoundLookup(hosts, pool))
	o := &oauthServer{
		oauthMetadata:   newOAuthMetadata(appHostPublic),
		store:           pgOAuthStore{db: pool},
		log:             slog.Default(),
		oidc:            &oidcHandler{cookieKey: []byte("0123456789abcdef0123456789abcdef"), providers: map[string]*auth.OIDCProvider{"google": nil}},
		issuer:          iss,
		authenticate:    authn.Authenticate,
		userState:       versionLookup(pool),
		appsDomain:      appHostDomain,
		appClientOrigin: appClientOriginLookup(pool, appHostPublic, appHostDomain),
		appClientGroup:  appClientGroupLookup(pool, appHostDomain),
	}
	appHandler := appHostHandler(route, appHostDeps{
		eng:             eng,
		limiter:         newRateLimiter(nil, time.Now, nil),
		authenticator:   authn,
		oauth:           o,
		obs:             observability.New(io.Discard, slog.LevelInfo),
		live:            live,
		publicOrigin:    appHostPublic,
		queryReplyLimit: 1 << 20,
		log:             slog.Default(),
	})

	// --- the manifest names the app and its group -------------------------
	mw := httptest.NewRecorder()
	appHandler.ServeHTTP(mw, httptest.NewRequest(http.MethodGet, "/omni-app.json", nil))
	if mw.Code != http.StatusOK {
		t.Fatalf("manifest: %d %s", mw.Code, mw.Body.String())
	}
	var manifest struct {
		ClientID  string `json:"client_id"`
		TokenURL  string `json:"token_url"`
		Resource  string `json:"resource"`
		Authorize string `json:"authorize_url"`
		Group     struct {
			Name   string `json:"name"`
			Handle string `json:"handle"`
		} `json:"group"`
	}
	if err := json.Unmarshal(mw.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("manifest: %v", err)
	}
	if manifest.ClientID != clientID || manifest.Resource != acctOrigin ||
		manifest.TokenURL != acctOrigin+"/oauth/token" ||
		manifest.Authorize != appHostPublic+"/oauth/authorize" ||
		manifest.Group.Name != "Accounting" || manifest.Group.Handle != "accounting" {
		t.Errorf("manifest = %+v", manifest)
	}

	// --- authorize → sign-in → consent → code ----------------------------
	verifier, challenge := verifierFor()
	q := url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {acctOrigin + "/"},
		"response_type":         {"code"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"e2e"},
		"resource":              {acctOrigin},
	}
	arec := httptest.NewRecorder()
	o.authorize(arec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
	if arec.Code != http.StatusFound {
		t.Fatalf("authorize: %d %s", arec.Code, arec.Body.String())
	}
	if loc := arec.Header().Get("Location"); loc != "/auth/google/login?redirect=%2Foauth%2Fcontinue" {
		t.Fatalf("sign-in hand-off = %q", loc)
	}
	pending := cookieNamed(arec, hostPrefixedCookie(appHostPublic, oauthPendingCookie))
	if pending == nil {
		t.Fatalf("authorize sealed no pending cookie")
	}
	sessTok, err := iss.Issue(auth.User{ID: ids.user, PermissionVersion: 0, Kind: "human"})
	if err != nil {
		t.Fatal(err)
	}
	session := &http.Cookie{Name: hostPrefixedCookie(appHostPublic, oauthSessionCookie), Value: sessTok}

	get := httptest.NewRequest(http.MethodGet, oauthContinuePath, nil)
	get.AddCookie(pending)
	get.AddCookie(session)
	page := httptest.NewRecorder()
	o.continueFlow(page, get)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "<strong>Accounting</strong>") {
		t.Fatalf("consent page: %d %s", page.Code, page.Body.String())
	}
	nonce := regexp.MustCompile(`name="nonce" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
	if nonce == nil {
		t.Fatalf("consent page carries no nonce: %s", page.Body.String())
	}
	post := httptest.NewRequest(http.MethodPost, oauthContinuePath,
		strings.NewReader(url.Values{"nonce": {nonce[1]}, "decision": {"allow"}}.Encode()))
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	post.AddCookie(pending)
	post.AddCookie(session)
	done := httptest.NewRecorder()
	o.continueFlow(done, post)
	loc, _ := url.Parse(done.Header().Get("Location"))
	if done.Code != http.StatusSeeOther || loc == nil || loc.Host != "accounting."+appHostDomain || loc.Path != "/" {
		t.Fatalf("allow: %d %q", done.Code, done.Header().Get("Location"))
	}
	if loc.Query().Get("state") != "e2e" {
		t.Errorf("state not echoed: %q", loc.RawQuery)
	}
	code := loc.Query().Get("code")
	if code == "" {
		t.Fatalf("no code in redirect: %q", done.Header().Get("Location"))
	}

	// --- PKCE exchange on the app's own host ------------------------------
	postForm := func(form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		appHandler.ServeHTTP(w, req)
		return w
	}
	tw := postForm(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {clientID},
		"redirect_uri":  {acctOrigin + "/"},
		"code_verifier": {verifier},
	})
	if tw.Code != http.StatusOK {
		t.Fatalf("token exchange: %d %s", tw.Code, tw.Body.String())
	}
	var tokens struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
	}
	if err := json.Unmarshal(tw.Body.Bytes(), &tokens); err != nil {
		t.Fatalf("token response: %v", err)
	}
	if tokens.AccessToken == "" || tokens.RefreshToken == "" || tokens.TokenType != "Bearer" {
		t.Fatalf("tokens = %+v", tokens)
	}

	// --- the bound token on the app host ----------------------------------
	query := func(token, gql string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"query": gql})
		req := httptest.NewRequest(http.MethodPost, "/query", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		appHandler.ServeHTTP(w, req)
		return w
	}

	// 1. scoped rows: accounting and its subgroup, never sales or root.
	w := query(tokens.AccessToken, "query { widgets { id name } }")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "errors") {
		t.Fatalf("widgets list: %d %s", w.Code, w.Body.String())
	}
	for _, want := range []string{"acct-1", "acct-2", "books-1"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("widgets list missing %q: %s", want, w.Body.String())
		}
	}
	for _, unwanted := range []string{"sales-1", "root-1"} {
		if strings.Contains(w.Body.String(), unwanted) {
			t.Errorf("widgets list leaked %q: %s", unwanted, w.Body.String())
		}
	}

	// 2. an ungrouped create lands in accounting.
	w = query(tokens.AccessToken, `mutation { createWidgets(input: {name: "new-acct"}) { id } }`)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "errors") {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var anchored string
	if err := pool.QueryRow(ctx,
		`SELECT group_id::text FROM widgets WHERE name = 'new-acct'`).Scan(&anchored); err != nil {
		t.Fatalf("read created row: %v", err)
	}
	if anchored != ids.acct {
		t.Errorf("create anchored in %q, want accounting %q", anchored, ids.acct)
	}

	// 3. updating a sales row by id is refused, and the row is untouched.
	w = query(tokens.AccessToken, `mutation { updateWidgets(id: "`+ids.salesWidget+`", input: {name: "changed"}) { id } }`)
	if !strings.Contains(w.Body.String(), "errors") {
		t.Errorf("update of a sales row was not refused: %d %s", w.Code, w.Body.String())
	}
	var salesName string
	if err := pool.QueryRow(ctx,
		`SELECT name FROM widgets WHERE id = $1::uuid`, ids.salesWidget).Scan(&salesName); err != nil {
		t.Fatalf("read sales row: %v", err)
	}
	if salesName != "sales-1" {
		t.Errorf("sales row name = %q, want it untouched", salesName)
	}

	// 4. the identity plane, the personal table, and webapps writes: refused.
	refusals := []struct{ name, gql string }{
		{"users read", "query { users { id } }"},
		{"apiKeys read", "query { apiKeys { id } }"},
		{"memberships write", `mutation { updateMemberships(id: "11111111-1111-1111-1111-111111111111", input: {userId: "x"}) { id } }`},
		{"personal read", "query { profiles { id } }"},
		{"ensurePersonalGroup", "mutation { ensurePersonalGroup { id } }"},
		{"webapps write", `mutation { createWebApps(input: {groupId: "` + ids.acct + `"}) { id } }`},
	}
	for _, r := range refusals {
		w := query(tokens.AccessToken, r.gql)
		if !strings.Contains(w.Body.String(), "errors") {
			t.Errorf("%s was not refused: %d %s", r.name, w.Code, w.Body.String())
		}
	}
	// The gate refusals name the bound caller's limit; the webapps write
	// is refused by the permission engine's bound-safe rule.
	for _, name := range []string{"users read", "apiKeys read", "memberships write", "personal read", "ensurePersonalGroup"} {
		var gql string
		for _, r := range refusals {
			if r.name == name {
				gql = r.gql
			}
		}
		w := query(tokens.AccessToken, gql)
		if !strings.Contains(w.Body.String(), "NOT_AVAILABLE_TO_APP") {
			t.Errorf("%s: refusal does not name the bound limit: %s", name, w.Body.String())
		}
	}

	// 5. a refresh token exchanges for a new access token with the same
	// audience: the refreshed token still reaches the app host's /query.
	rw := postForm(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokens.RefreshToken},
		"client_id":     {clientID},
	})
	if rw.Code != http.StatusOK {
		t.Fatalf("refresh: %d %s", rw.Code, rw.Body.String())
	}
	var refreshed struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(rw.Body.Bytes(), &refreshed); err != nil {
		t.Fatalf("refresh response: %v", err)
	}
	if refreshed.AccessToken == "" || refreshed.RefreshToken == "" || refreshed.RefreshToken == tokens.RefreshToken {
		t.Fatalf("refreshed tokens = %+v", refreshed)
	}
	w = query(refreshed.AccessToken, "query { widgets { name } }")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "acct-1") {
		t.Errorf("refreshed token refused on the app host: %d %s", w.Code, w.Body.String())
	}

	// 6. revoking the grant on the main host refuses the refresh.
	var grantID string
	if err := pool.QueryRow(ctx,
		`SELECT id::text FROM oauthgrants WHERE user_id = $1::uuid`, ids.user).Scan(&grantID); err != nil {
		t.Fatalf("read grant: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle("DELETE /oauth/grants/{id}", authn.Middleware(http.HandlerFunc(grantsHandler{o}.revoke)))
	dreq := httptest.NewRequest(http.MethodDelete, "/oauth/grants/"+grantID, nil)
	dreq.Header.Set("Authorization", "Bearer "+sessTok)
	dw := httptest.NewRecorder()
	mux.ServeHTTP(dw, dreq)
	if dw.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", dw.Code, dw.Body.String())
	}
	rw2 := postForm(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshed.RefreshToken},
		"client_id":     {clientID},
	})
	if rw2.Code != http.StatusBadRequest || !strings.Contains(rw2.Body.String(), "invalid_grant") {
		t.Errorf("refresh after revoke: %d %s", rw2.Code, rw2.Body.String())
	}
}
