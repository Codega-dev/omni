package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"example.com/omni/plugin"
)

// Stateful fake GraphQL for the SCIM tests: a mini in-memory
// implementation of exactly the documents scim.go and scimreconcile.go
// send. Unmatched documents fail the test (like the canned fake in
// handlers_test.go) so a new document without fake support is loud.
type scimFake struct {
	t    *testing.T
	mu   sync.Mutex
	next int

	users       map[string]*fakeUser
	links       map[string]string // provider + "\x00" + subject -> user id
	groups      map[string]*fakeGroup
	gmembers    map[string]*fakeGMember
	mappings    map[string]*fakeMapping
	memberships map[string]*fakeMembership
}

type fakeUser struct {
	id, email, kind string
	disabled        bool
}

type fakeGroup struct {
	id, connection, externalID, displayName string
	memberCount                             int
	lastSeenAt                              string
}

type fakeGMember struct {
	id, externalGroupID, userID, connection string
}

type fakeMapping struct {
	id, connection, externalID, groupID, groupRoleID string
}

type fakeMembership struct {
	id, userID, groupID, groupRoleID, origin string
}

func newSCIMFake(t *testing.T) *scimFake {
	return &scimFake{
		t:           t,
		users:       map[string]*fakeUser{},
		links:       map[string]string{},
		groups:      map[string]*fakeGroup{},
		gmembers:    map[string]*fakeGMember{},
		mappings:    map[string]*fakeMapping{},
		memberships: map[string]*fakeMembership{},
	}
}

func (f *scimFake) newID(prefix string) string {
	f.next++
	return prefix + "-" + itoa(f.next)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func (f *scimFake) addUser(email string) *fakeUser {
	u := &fakeUser{id: f.newID("u"), email: strings.ToLower(email), kind: "human"}
	f.users[u.id] = u
	return u
}

func writeData(w http.ResponseWriter, v any) {
	raw, _ := json.Marshal(map[string]any{"data": v})
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

func writeGQLError(w http.ResponseWriter, msg string) {
	raw, _ := json.Marshal(map[string]any{"errors": []map[string]string{{"message": msg}}})
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

func (f *scimFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		f.t.Errorf("decode gql request: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	vars := req.Variables
	str := func(k string) string {
		s, _ := vars[k].(string)
		return s
	}
	q := req.Query

	userJSON := func(u *fakeUser) map[string]any {
		return map[string]any{"id": u.id, "email": u.email, "disabled": u.disabled, "kind": u.kind}
	}
	groupJSON := func(g *fakeGroup) map[string]any {
		return map[string]any{"id": g.id, "externalId": g.externalID, "displayName": g.displayName,
			"memberCount": g.memberCount, "lastSeenAt": g.lastSeenAt, "updatedAt": "2026-10-28T00:00:00Z"}
	}

	switch {
	// -- users --
	case strings.Contains(q, "createUsers("):
		email := strings.ToLower(str("email"))
		for _, u := range f.users {
			if u.email == email {
				writeGQLError(w, `duplicate key value violates unique constraint "users_email_key"`)
				return
			}
		}
		u := &fakeUser{id: f.newID("u"), email: email, kind: "human"}
		f.users[u.id] = u
		writeData(w, map[string]any{"createUsers": userJSON(u)})
	case strings.Contains(q, "updateUsers("):
		u, ok := f.users[str("id")]
		if !ok {
			writeGQLError(w, "user not found")
			return
		}
		if in, ok := vars["in"].(map[string]any); ok {
			if em, ok := in["email"].(string); ok {
				u.email = strings.ToLower(em)
			}
			if d, ok := in["disabled"].(bool); ok {
				u.disabled = d
			}
		} else if strings.Contains(q, "disabled: true") {
			u.disabled = true
		}
		writeData(w, map[string]any{"updateUsers": userJSON(u)})
	case strings.Contains(q, "users(filter: { email:"):
		email := strings.ToLower(str("email"))
		var out []any
		for _, u := range f.users {
			if u.email == email {
				out = append(out, userJSON(u))
			}
		}
		if out == nil {
			out = []any{}
		}
		writeData(w, map[string]any{"users": out})
	case strings.Contains(q, "users(filter: { id: { _in:"):
		var ids []string
		switch v := vars["ids"].(type) {
		case []any:
			for _, e := range v {
				if s, ok := e.(string); ok {
					ids = append(ids, s)
				}
			}
		case []string:
			ids = v
		}
		var out []any
		for _, id := range ids {
			if u, ok := f.users[id]; ok {
				out = append(out, userJSON(u))
			}
		}
		if out == nil {
			out = []any{}
		}
		writeData(w, map[string]any{"users": out})
	case strings.Contains(q, "users(filter: { id:"):
		var out []any
		if u, ok := f.users[str("id")]; ok {
			out = append(out, userJSON(u))
		}
		if out == nil {
			out = []any{}
		}
		writeData(w, map[string]any{"users": out})
	case strings.Contains(q, "users(filter: { kind:"):
		var out []any
		for _, u := range f.users {
			if u.kind == "human" {
				out = append(out, userJSON(u))
			}
		}
		if out == nil {
			out = []any{}
		}
		writeData(w, map[string]any{"users": out})
	// -- oauth identities --
	case strings.Contains(q, "createOAuthIdentities("):
		key := str("provider") + "\x00" + str("subject")
		if _, dup := f.links[key]; dup {
			writeGQLError(w, `duplicate key value violates unique constraint "oauthidentities_provider_subject_key"`)
			return
		}
		f.links[key] = str("userID")
		writeData(w, map[string]any{"createOAuthIdentities": map[string]any{"id": f.newID("oi")}})
	case strings.Contains(q, "oAuthIdentities(") && strings.Contains(q, "subject: { _eq:"):
		key := str("provider") + "\x00" + str("subject")
		var out []any
		if uid, ok := f.links[key]; ok {
			out = append(out, map[string]any{"user": map[string]any{"id": uid}})
		}
		if out == nil {
			out = []any{}
		}
		writeData(w, map[string]any{"oAuthIdentities": out})
	case strings.Contains(q, "oAuthIdentities("):
		prov := str("provider")
		var out []any
		for key, uid := range f.links {
			parts := strings.SplitN(key, "\x00", 2)
			if len(parts) != 2 || parts[0] != prov {
				continue
			}
			out = append(out, map[string]any{"subject": parts[1], "user": map[string]any{"id": uid}})
		}
		if out == nil {
			out = []any{}
		}
		writeData(w, map[string]any{"oAuthIdentities": out})
	// -- external groups --
	case strings.Contains(q, "createAuthExternalGroups("):
		conn, ext := str("connection"), str("externalID")
		for _, g := range f.groups {
			if g.connection == conn && g.externalID == ext {
				writeGQLError(w, `duplicate key value violates unique constraint "authexternalgroups_connection_external_id_key"`)
				return
			}
		}
		g := &fakeGroup{id: f.newID("g"), connection: conn, externalID: ext,
			displayName: str("displayName"), lastSeenAt: "2026-10-28T00:00:00Z"}
		f.groups[g.id] = g
		writeData(w, map[string]any{"createAuthExternalGroups": groupJSON(g)})
	case strings.Contains(q, "updateAuthExternalGroups("):
		g, ok := f.groups[str("id")]
		if !ok {
			writeGQLError(w, "group not found")
			return
		}
		if in, ok := vars["in"].(map[string]any); ok {
			if v, ok := in["externalId"].(string); ok {
				g.externalID = v
			}
			if v, ok := in["displayName"].(string); ok {
				g.displayName = v
			}
			if v, ok := in["memberCount"].(float64); ok {
				g.memberCount = int(v)
			}
			if v, ok := in["lastSeenAt"].(string); ok {
				g.lastSeenAt = v
			}
		}
		writeData(w, map[string]any{"updateAuthExternalGroups": groupJSON(g)})
	case strings.Contains(q, "deleteAuthExternalGroups("):
		delete(f.groups, str("id"))
		writeData(w, map[string]any{"deleteAuthExternalGroups": true})
	case strings.Contains(q, "authExternalGroups(filter: { id:"):
		var out []any
		if g, ok := f.groups[str("id")]; ok {
			out = append(out, groupJSON(g))
		}
		if out == nil {
			out = []any{}
		}
		writeData(w, map[string]any{"authExternalGroups": out})
	case strings.Contains(q, "authExternalGroups(") && strings.Contains(q, "externalId: { _eq:"):
		var out []any
		for _, g := range f.groups {
			if g.connection == str("connection") && g.externalID == str("externalID") {
				out = append(out, groupJSON(g))
			}
		}
		if out == nil {
			out = []any{}
		}
		writeData(w, map[string]any{"authExternalGroups": out})
	case strings.Contains(q, "authExternalGroups(") && strings.Contains(q, "displayName: { _eq:"):
		var out []any
		for _, g := range f.groups {
			if g.connection == str("connection") && g.displayName == str("name") {
				out = append(out, groupJSON(g))
			}
		}
		if out == nil {
			out = []any{}
		}
		writeData(w, map[string]any{"authExternalGroups": out})
	case strings.Contains(q, "authExternalGroups("):
		var out []any
		for _, g := range f.groups {
			if str("connection") == "" || g.connection == str("connection") {
				out = append(out, groupJSON(g))
			}
		}
		if out == nil {
			out = []any{}
		}
		writeData(w, map[string]any{"authExternalGroups": out})
	// -- external group members --
	case strings.Contains(q, "createAuthExternalGroupMembers("):
		gid, uid := str("groupID"), str("userID")
		for _, m := range f.gmembers {
			if m.externalGroupID == gid && m.userID == uid {
				writeGQLError(w, `duplicate key value violates unique constraint "authexternalgroupmembers_external_group_id_user_id_key"`)
				return
			}
		}
		m := &fakeGMember{id: f.newID("gm"), externalGroupID: gid, userID: uid, connection: str("connection")}
		f.gmembers[m.id] = m
		writeData(w, map[string]any{"createAuthExternalGroupMembers": map[string]any{"id": m.id}})
	case strings.Contains(q, "deleteAuthExternalGroupMembers("):
		delete(f.gmembers, str("id"))
		writeData(w, map[string]any{"deleteAuthExternalGroupMembers": true})
	case strings.Contains(q, "authExternalGroupMembers(filter: { externalGroupId:"):
		var out []any
		for _, m := range f.gmembers {
			if m.externalGroupID == str("groupID") {
				out = append(out, map[string]any{"id": m.id, "externalGroupId": m.externalGroupID, "userId": m.userID})
			}
		}
		if out == nil {
			out = []any{}
		}
		writeData(w, map[string]any{"authExternalGroupMembers": out})
	case strings.Contains(q, "authExternalGroupMembers("):
		var out []any
		for _, m := range f.gmembers {
			if m.connection == str("connection") {
				out = append(out, map[string]any{"externalGroupId": m.externalGroupID, "userId": m.userID})
			}
		}
		if out == nil {
			out = []any{}
		}
		writeData(w, map[string]any{"authExternalGroupMembers": out})
	// -- mappings --
	case strings.Contains(q, "groupMappings(filter:"):
		var out []any
		for _, m := range f.mappings {
			if m.connection == str("connection") {
				out = append(out, map[string]any{"id": m.id, "connection": m.connection,
					"externalId": m.externalID, "groupId": m.groupID, "groupRoleId": m.groupRoleID})
			}
		}
		if out == nil {
			out = []any{}
		}
		writeData(w, map[string]any{"groupMappings": out})
	case strings.Contains(q, "groupMappings("):
		seen := map[string]bool{}
		var out []any
		for _, m := range f.mappings {
			if !seen[m.connection] {
				seen[m.connection] = true
				out = append(out, map[string]any{"connection": m.connection})
			}
		}
		if out == nil {
			out = []any{}
		}
		writeData(w, map[string]any{"groupMappings": out})
	// -- memberships --
	case strings.Contains(q, "createMemberships("):
		m := &fakeMembership{id: f.newID("ms"), userID: str("userID"),
			groupID: str("groupID"), groupRoleID: str("roleID"), origin: str("origin")}
		f.memberships[m.id] = m
		writeData(w, map[string]any{"createMemberships": map[string]any{"id": m.id}})
	case strings.Contains(q, "deleteMemberships("):
		delete(f.memberships, str("id"))
		writeData(w, map[string]any{"deleteMemberships": true})
	case strings.Contains(q, "memberships("):
		var out []any
		for _, m := range f.memberships {
			if m.origin == str("origin") {
				out = append(out, map[string]any{"id": m.id, "userId": m.userID,
					"groupId": m.groupID, "groupRoleId": m.groupRoleID})
			}
		}
		if out == nil {
			out = []any{}
		}
		writeData(w, map[string]any{"memberships": out})
	default:
		f.t.Errorf("unmatched query: %s", q)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errors":[{"message":"unmatched"}]}`))
	}
}

func scimTestEngine(t *testing.T, fake *scimFake) (*engine, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	p, err := plugin.New(plugin.Credentials{Endpoint: srv.URL, APIKey: "test-key"})
	if err != nil {
		t.Fatalf("plugin.New: %v", err)
	}
	reg := NewRegistry()
	eng := &engine{registry: reg, resolver: NewResolver(p)}
	return eng, srv
}

// scimCall dispatches one envelope through the handler and decodes the
// {status, etag, body} answer.
func scimCall(t *testing.T, eng *engine, connection, method, path, query string, body any) (int, string, map[string]any) {
	t.Helper()
	var rawBody json.RawMessage
	if body != nil {
		switch b := body.(type) {
		case string:
			rawBody = json.RawMessage(b)
		default:
			var err error
			rawBody, err = json.Marshal(b)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
		}
	}
	env, _ := json.Marshal(map[string]any{
		"connection": connection, "method": method, "path": path,
		"query": query, "body": rawBody,
	})
	raw, err := eng.scimRequest(context.Background(), env)
	if err != nil {
		t.Fatalf("scimRequest %s %s: %v", method, path, err)
	}
	var resp struct {
		Status int             `json:"status"`
		ETag   string          `json:"etag"`
		Body   json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode scim response: %v", err)
	}
	var decoded map[string]any
	if len(resp.Body) > 0 {
		if err := json.Unmarshal(resp.Body, &decoded); err != nil {
			t.Fatalf("decode scim body: %v", err)
		}
	}
	return resp.Status, resp.ETag, decoded
}

func scimErrorStatus(t *testing.T, body map[string]any) string {
	t.Helper()
	schemas, _ := body["schemas"].([]any)
	if len(schemas) == 0 || schemas[0] != "urn:ietf:params:scim:api:messages:2.0:Error" {
		t.Fatalf("not an Error resource: %v", body)
	}
	s, _ := body["status"].(string)
	return s
}

func TestSCIMDiscovery(t *testing.T) {
	fake := newSCIMFake(t)
	eng, _ := scimTestEngine(t, fake)

	status, _, body := scimCall(t, eng, "entra", "GET", "/ServiceProviderConfig", "", nil)
	if status != 200 {
		t.Fatalf("ServiceProviderConfig: %d %v", status, body)
	}
	patch, _ := body["patch"].(map[string]any)
	if patch["supported"] != true {
		t.Fatalf("patch must be supported: %v", body)
	}
	if bulk, _ := body["bulk"].(map[string]any); bulk["supported"] != false {
		t.Fatalf("bulk must not be supported: %v", body)
	}
	if sort, _ := body["sort"].(map[string]any); sort["supported"] != false {
		t.Fatalf("sort must not be supported: %v", body)
	}

	status, _, _ = scimCall(t, eng, "entra", "GET", "/ResourceTypes", "", nil)
	if status != 200 {
		t.Fatalf("ResourceTypes: %d", status)
	}
	status, _, _ = scimCall(t, eng, "entra", "GET", "/Schemas", "", nil)
	if status != 200 {
		t.Fatalf("Schemas: %d", status)
	}
	status, _, body = scimCall(t, eng, "entra", "GET", "/Nope", "", nil)
	if status != 404 || scimErrorStatus(t, body) != "404" {
		t.Fatalf("unknown endpoint: %d %v", status, body)
	}
}

func TestSCIMUserCreateFilterPatch(t *testing.T) {
	fake := newSCIMFake(t)
	eng, _ := scimTestEngine(t, fake)

	status, etag, body := scimCall(t, eng, "entra", "POST", "/Users", "", map[string]any{
		"schemas":    []string{"urn:ietf:params:scim:schemas:core:2.0:User"},
		"userName":   "Ada@Example.COM",
		"externalId": "ext-1",
		"active":     true,
	})
	if status != 201 || etag == "" {
		t.Fatalf("create: %d %v", status, body)
	}
	id, _ := body["id"].(string)
	if id == "" || body["userName"] != "ada@example.com" || body["externalId"] != "ext-1" {
		t.Fatalf("create resource: %v", body)
	}

	status, _, body = scimCall(t, eng, "entra", "GET", "/Users", `filter=userName+eq+%22ada%40example.com%22`, nil)
	if status != 200 || int(body["totalResults"].(float64)) != 1 {
		t.Fatalf("filter userName: %d %v", status, body)
	}
	status, _, body = scimCall(t, eng, "entra", "GET", "/Users", `filter=externalId+eq+%22ext-1%22`, nil)
	if status != 200 || int(body["totalResults"].(float64)) != 1 {
		t.Fatalf("filter externalId: %d %v", status, body)
	}

	status, _, body = scimCall(t, eng, "entra", "PATCH", "/Users/"+id, "", map[string]any{
		"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"},
		"Operations": []map[string]any{
			{"op": "replace", "path": "active", "value": false},
		},
	})
	if status != 200 || body["active"] != false {
		t.Fatalf("patch active: %d %v", status, body)
	}

	status, _, body = scimCall(t, eng, "entra", "GET", "/Users/"+id, "", nil)
	if status != 200 || body["active"] != false {
		t.Fatalf("get after patch: %d %v", status, body)
	}

	status, _, body = scimCall(t, eng, "entra", "GET", "/Users", `filter=nickname+eq+%22ada%22`, nil)
	if status != 400 || scimErrorStatus(t, body) != "400" {
		t.Fatalf("bad filter attr: %d %v", status, body)
	}
	status, _, body = scimCall(t, eng, "entra", "GET", "/Users/u-missing", "", nil)
	if status != 404 || scimErrorStatus(t, body) != "404" {
		t.Fatalf("missing user: %d %v", status, body)
	}
}

func TestSCIMUserIdempotentAndConflict(t *testing.T) {
	fake := newSCIMFake(t)
	eng, _ := scimTestEngine(t, fake)

	_, _, first := scimCall(t, eng, "entra", "POST", "/Users", "", map[string]any{
		"userName": "ada@example.com", "externalId": "ext-1", "active": true,
	})
	id := first["id"].(string)

	// Same externalId re-pushed: converged, not doubled.
	status, _, second := scimCall(t, eng, "entra", "POST", "/Users", "", map[string]any{
		"userName": "ada@example.com", "externalId": "ext-1", "active": true,
	})
	if status != 200 || second["id"] != id {
		t.Fatalf("idempotent re-push: %d %v", status, second)
	}

	// Same email without externalId: adopts the row, links it.
	status, _, third := scimCall(t, eng, "entra", "POST", "/Users", "", map[string]any{
		"userName": "ada@example.com", "active": true,
	})
	if status != 200 || third["id"] != id {
		t.Fatalf("email adopt: %d %v", status, third)
	}

	other := fake.addUser("grace@example.com")
	status, _, body := scimCall(t, eng, "entra", "PUT", "/Users/"+other.id, "", map[string]any{
		"userName": "grace@example.com", "externalId": "ext-1", "active": true,
	})
	if status != 409 || scimErrorStatus(t, body) != "409" {
		t.Fatalf("externalId of another user: %d %v", status, body)
	}
}

func TestSCIMUserDeleteDeactivates(t *testing.T) {
	fake := newSCIMFake(t)
	eng, _ := scimTestEngine(t, fake)

	_, _, created := scimCall(t, eng, "entra", "POST", "/Users", "", map[string]any{
		"userName": "ada@example.com", "externalId": "ext-1", "active": true,
	})
	id := created["id"].(string)

	status, _, _ := scimCall(t, eng, "entra", "DELETE", "/Users/"+id, "", nil)
	if status != 204 {
		t.Fatalf("delete: %d", status)
	}
	status, _, body := scimCall(t, eng, "entra", "GET", "/Users/"+id, "", nil)
	if status != 200 || body["active"] != false {
		t.Fatalf("row survives deactivated: %d %v", status, body)
	}
}

func TestSCIMGroupMemberLifecycle(t *testing.T) {
	fake := newSCIMFake(t)
	eng, _ := scimTestEngine(t, fake)
	u1 := fake.addUser("ada@example.com")
	u2 := fake.addUser("grace@example.com")

	status, _, body := scimCall(t, eng, "entra", "POST", "/Groups", "", map[string]any{
		"displayName": "eng",
		"members":     []map[string]any{{"value": u1.id}},
	})
	if status != 201 {
		t.Fatalf("group create: %d %v", status, body)
	}
	gid := body["id"].(string)
	if len(body["members"].([]any)) != 1 {
		t.Fatalf("group members: %v", body)
	}

	status, _, body = scimCall(t, eng, "entra", "PATCH", "/Groups/"+gid, "", map[string]any{
		"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"},
		"Operations": []map[string]any{
			{"op": "add", "path": "members", "value": []map[string]any{{"value": u2.id}}},
		},
	})
	if status != 200 || len(body["members"].([]any)) != 2 {
		t.Fatalf("member add: %d %v", status, body)
	}

	status, _, body = scimCall(t, eng, "entra", "PATCH", "/Groups/"+gid, "", map[string]any{
		"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"},
		"Operations": []map[string]any{
			{"op": "remove", "path": `members[value eq "` + u1.id + `"]`},
		},
	})
	if status != 200 || len(body["members"].([]any)) != 1 {
		t.Fatalf("member remove: %d %v", status, body)
	}

	// Idempotent create on the display name converges onto the row.
	status, _, again := scimCall(t, eng, "entra", "POST", "/Groups", "", map[string]any{
		"displayName": "eng",
	})
	if status != 200 || again["id"] != gid {
		t.Fatalf("group re-push: %d %v", status, again)
	}

	status, _, body = scimCall(t, eng, "entra", "GET", "/Groups", `filter=displayName+eq+%22eng%22`, nil)
	if status != 200 || int(body["totalResults"].(float64)) != 1 {
		t.Fatalf("group filter: %d %v", status, body)
	}

	status, _, _ = scimCall(t, eng, "entra", "DELETE", "/Groups/"+gid, "", nil)
	if status != 204 {
		t.Fatalf("group delete: %d", status)
	}
	status, _, body = scimCall(t, eng, "entra", "GET", "/Groups/"+gid, "", nil)
	if status != 404 || scimErrorStatus(t, body) != "404" {
		t.Fatalf("group gone: %d %v", status, body)
	}
}

func TestSCIMReconcileOriginDiscipline(t *testing.T) {
	fake := newSCIMFake(t)
	eng, _ := scimTestEngine(t, fake)
	u1 := fake.addUser("ada@example.com")
	u2 := fake.addUser("grace@example.com")
	u3 := fake.addUser("hopper@example.com")

	fake.groups["g-1"] = &fakeGroup{id: "g-1", connection: "entra", externalID: "ext-eng", displayName: "eng"}
	fake.gmembers["gm-1"] = &fakeGMember{id: "gm-1", externalGroupID: "g-1", userID: u1.id, connection: "entra"}
	fake.gmembers["gm-2"] = &fakeGMember{id: "gm-2", externalGroupID: "g-1", userID: u2.id, connection: "entra"}
	fake.mappings["mp-1"] = &fakeMapping{id: "mp-1", connection: "entra", externalID: "ext-eng", groupID: "grp", groupRoleID: "role"}
	// Managed rows: u1 implied (kept), u3 stale (removed).
	fake.memberships["ms-1"] = &fakeMembership{id: "ms-1", userID: u1.id, groupID: "grp", groupRoleID: "role", origin: "connection:entra"}
	fake.memberships["ms-2"] = &fakeMembership{id: "ms-2", userID: u3.id, groupID: "grp", groupRoleID: "role", origin: "connection:entra"}
	// A hand-made membership for the same user, group and role survives.
	fake.memberships["ms-3"] = &fakeMembership{id: "ms-3", userID: u2.id, groupID: "grp", groupRoleID: "role", origin: ""}
	// Another connection's row is never touched.
	fake.memberships["ms-4"] = &fakeMembership{id: "ms-4", userID: u3.id, groupID: "grp", groupRoleID: "role", origin: "connection:other"}

	if err := eng.applySCIMMappings(context.Background(), "entra"); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if _, ok := fake.memberships["ms-1"]; !ok {
		t.Fatal("implied managed row must be kept")
	}
	if _, ok := fake.memberships["ms-2"]; ok {
		t.Fatal("stale managed row must be removed")
	}
	if _, ok := fake.memberships["ms-3"]; !ok {
		t.Fatal("hand-made membership for the same user, group and role must survive")
	}
	if _, ok := fake.memberships["ms-4"]; !ok {
		t.Fatal("another connection's row must survive")
	}
	found := false
	for _, m := range fake.memberships {
		if m.userID == u2.id && m.origin == "connection:entra" {
			found = true
		}
	}
	if !found {
		t.Fatal("implied u2 membership with the sync origin must be ensured")
	}
}

func TestSCIMMalformedAndPrecondition(t *testing.T) {
	fake := newSCIMFake(t)
	eng, _ := scimTestEngine(t, fake)

	// Not JSON at all.
	env, _ := json.Marshal(map[string]any{
		"connection": "entra", "method": "POST", "path": "/Users", "body": json.RawMessage(`{`),
	})
	if _, err := eng.scimRequest(context.Background(), env); err == nil {
		t.Fatal("invalid JSON body must fail")
	} else {
		// The envelope itself is malformed here (body must be valid
		// JSON to embed): the failure is a Go error, never a 500 to
		// an IdP — the server route only forwards valid JSON.
		_ = err
	}

	// Valid JSON, invalid SCIM.
	status, _, body := scimCall(t, eng, "entra", "POST", "/Users", "", map[string]any{})
	if status != 400 || scimErrorStatus(t, body) != "400" {
		t.Fatalf("empty user: %d %v", status, body)
	}
	status, _, body = scimCall(t, eng, "entra", "POST", "/Groups", "", map[string]any{"members": []any{}})
	if status != 400 || scimErrorStatus(t, body) != "400" {
		t.Fatalf("nameless group: %d %v", status, body)
	}

	_, _, created := scimCall(t, eng, "entra", "POST", "/Users", "", map[string]any{
		"userName": "ada@example.com", "active": true,
	})
	id := created["id"].(string)
	status, _, body = scimCall(t, eng, "entra", "GET", "/Users/"+id, "", nil)
	if status != 200 {
		t.Fatalf("get: %d", status)
	}

	// If-Match mismatch is a 412 in-envelope.
	env, _ = json.Marshal(map[string]any{
		"connection": "entra", "method": "GET", "path": "/Users/" + id,
		"if_match": `"W/"stale"`, "body": nil,
	})
	raw, err := eng.scimRequest(context.Background(), env)
	if err != nil {
		t.Fatalf("if-match: %v", err)
	}
	var resp struct {
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || resp.Status != 412 {
		t.Fatalf("if-match mismatch: %v %s", err, raw)
	}
}
