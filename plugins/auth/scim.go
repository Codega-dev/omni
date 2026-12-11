package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"example.com/omni/plugin"
)

// SCIM 2.0 push provisioning INTO the auth plugin (RFC 7643 schema,
// RFC 7644 protocol). The server's /scim/v2 route authenticates the
// IdP's per-connection token, caps the body, and dispatches here as
// auth.scim.request with its own identity; everything SCIM-shaped
// happens below.
//
// Ownership: discovering external users and groups is authentication
// and lives here (this handler plus the AuthExternalGroups /
// AuthExternalGroupMembers fragment tables, reached through GraphQL
// with the plugin's own key like every other plugin read/write).
// Mapping an external group to an omni group and role is authorization
// and lives in the core GroupMappings table, applied by scimreconcile.go.
//
// Identifiers: a SCIM user's id is the core Users.id; its externalId is
// written to OAuthIdentities as (provider = connection,
// subject = externalId) so a later OIDC login with subject_claim lands
// on the same row. A SCIM group's id is the AuthExternalGroups.id.
// DELETE never destroys: a user DELETE deactivates (disabled = true —
// data outlives the IdP's view of it) and a group DELETE drops the
// discovery rows, with membership cleanup owned by the reconciler.
//
// Error discipline: malformed IdP input is never a 500. The handler
// answers RFC 7644 §3.12.1 Error resources with 400/404/409/412 in the
// {status, etag, body} envelope; only the plugin's own faults (GraphQL
// down) return a Go error, which the server's route turns into a 500.
// Every write is idempotent: a conflict on the unique pair is success,
// as linkIdentity already does.

// scimDispatch is the envelope the server's /scim/v2 route sends. Path
// is relative to /scim/v2 with a leading slash and no query; body is
// the raw request JSON (null when the request had none).
type scimDispatch struct {
	Connection string          `json:"connection"`
	Method     string          `json:"method"`
	Path       string          `json:"path"`
	Query      string          `json:"query"`
	IfMatch    string          `json:"if_match"`
	Body       json.RawMessage `json:"body"`
}

// scimResponse is what auth.scim.request answers the route: the HTTP
// status to write, an optional ETag, and the raw SCIM+JSON body.
type scimResponse struct {
	Status int             `json:"status"`
	ETag   string          `json:"etag,omitempty"`
	Body   json.RawMessage `json:"body"`
}

func scimAnswer(status int, etag string, v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("auth.scim.request: encode response: %w", err)
	}
	return json.Marshal(scimResponse{Status: status, ETag: etag, Body: raw})
}

// scimError builds a RFC 7644 §3.12.1 Error resource. Status rides as a
// string, per the schema; scimType is omitted when empty.
func scimError(status int, scimType, detail string) map[string]any {
	e := map[string]any{
		"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:Error"},
		"status":  strconv.Itoa(status),
		"detail":  detail,
	}
	if scimType != "" {
		e["scimType"] = scimType
	}
	return e
}

// scimRequest is the handler entry point: parse the envelope, route on
// method + path, and always answer in-envelope (Go errors are reserved
// for the plugin's own faults).
func (e *engine) scimRequest(ctx context.Context, body []byte) ([]byte, error) {
	var req scimDispatch
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("auth.scim.request: malformed envelope: %w", err)
	}
	req.Connection = strings.TrimSpace(req.Connection)
	if req.Connection == "" {
		return nil, fmt.Errorf("auth.scim.request: envelope needs a connection")
	}
	s := &scimServer{connection: req.Connection, q: e.resolver.p, afterGroups: e.afterGroupsChanged}
	return s.route(ctx, req)
}

// afterGroupsFunc runs after any /Groups change that sticks, so the
// mapping reconciliation in scimreconcile.go stays beside the write.
type afterGroupsFunc func(ctx context.Context, connection string)

// scimServer carries one SCIM request's connection plus the GraphQL
// client (the plugin's own, via the resolver's handle) and the
// post-Groups hook.
type scimServer struct {
	connection  string
	q           *plugin.Plugin
	afterGroups afterGroupsFunc
}

func (s *scimServer) query(ctx context.Context, doc string, vars map[string]any, into any) error {
	return s.q.Query(ctx, doc, vars, into)
}

func (s *scimServer) mutate(ctx context.Context, doc string, vars map[string]any, into any) error {
	return s.q.Mutate(ctx, doc, vars, into)
}

// isConflict reports a unique/conflict GraphQL failure — the idempotent
// retry of a write that already landed. Callers treat it as success.
func isConflict(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "unique") ||
		strings.Contains(m, "conflict") ||
		strings.Contains(m, "duplicate")
}

func (s *scimServer) route(ctx context.Context, req scimDispatch) ([]byte, error) {
	path := "/" + strings.Trim(req.Path, "/")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	method := strings.ToUpper(strings.TrimSpace(req.Method))

	switch {
	case len(parts) == 1 && parts[0] == "ServiceProviderConfig" && method == "GET":
		return scimAnswer(200, "", serviceProviderConfig())
	case len(parts) == 1 && parts[0] == "ResourceTypes" && method == "GET":
		return scimAnswer(200, "", resourceTypes())
	case len(parts) == 1 && parts[0] == "Schemas" && method == "GET":
		return scimAnswer(200, "", schemaList())
	case len(parts) == 1 && parts[0] == "Users":
		switch method {
		case "GET":
			return s.usersList(ctx, req.Query)
		case "POST":
			return s.usersCreate(ctx, req.Body)
		}
	case len(parts) == 2 && parts[0] == "Users":
		switch method {
		case "GET":
			return s.usersGet(ctx, parts[1], req.IfMatch)
		case "PUT":
			return s.usersReplace(ctx, parts[1], req.Body, req.IfMatch)
		case "PATCH":
			return s.usersPatch(ctx, parts[1], req.Body, req.IfMatch)
		case "DELETE":
			return s.usersDelete(ctx, parts[1], req.IfMatch)
		}
	case len(parts) == 1 && parts[0] == "Groups":
		switch method {
		case "GET":
			return s.groupsList(ctx, req.Query)
		case "POST":
			return s.groupsCreate(ctx, req.Body)
		}
	case len(parts) == 2 && parts[0] == "Groups":
		switch method {
		case "GET":
			return s.groupsGet(ctx, parts[1], req.IfMatch)
		case "PUT":
			return s.groupsReplace(ctx, parts[1], req.Body, req.IfMatch)
		case "PATCH":
			return s.groupsPatch(ctx, parts[1], req.Body, req.IfMatch)
		case "DELETE":
			return s.groupsDelete(ctx, parts[1], req.IfMatch)
		}
	}
	return scimAnswer(404, "", scimError(404, "", fmt.Sprintf("unknown SCIM endpoint %s %s", method, req.Path)))
}

// ---------------------------------------------------------------------------
// Static discovery documents.
// ---------------------------------------------------------------------------

func serviceProviderConfig() map[string]any {
	return map[string]any{
		"schemas":        []string{"urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig"},
		"patch":          map[string]any{"supported": true},
		"bulk":           map[string]any{"supported": false, "maxOperations": 0, "maxPayloadSize": 0},
		"filter":         map[string]any{"supported": true, "maxResults": 200},
		"changePassword": map[string]any{"supported": false},
		"sort":           map[string]any{"supported": false},
		"etag":           map[string]any{"supported": true},
		"authenticationSchemes": []any{
			map[string]any{
				"type": "oauthbearertoken", "name": "OAuth Bearer Token",
				"description": "Per-connection SCIM token minted by `omni scim-token`; presented as a Bearer token on /scim/v2.",
			},
		},
	}
}

func resourceTypes() map[string]any {
	return listResponse(1, 2, []any{
		map[string]any{
			"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:ResourceType"},
			"id":      "User", "name": "User", "endpoint": "/Users",
			"schema": "urn:ietf:params:scim:schemas:core:2.0:User",
		},
		map[string]any{
			"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:ResourceType"},
			"id":      "Group", "name": "Group", "endpoint": "/Groups",
			"schema": "urn:ietf:params:scim:schemas:core:2.0:Group",
		},
	})
}

func schemaList() map[string]any {
	return listResponse(1, 2, []any{
		map[string]any{
			"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:Schema"},
			"id":      "urn:ietf:params:scim:schemas:core:2.0:User",
			"name":    "User", "description": "SCIM User (mapped onto core Users rows)",
			"attributes": []any{
				map[string]any{"name": "userName", "type": "string", "required": true},
				map[string]any{"name": "externalId", "type": "string"},
				map[string]any{"name": "emails", "type": "complex", "multiValued": true},
				map[string]any{"name": "active", "type": "boolean"},
			},
		},
		map[string]any{
			"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:Schema"},
			"id":      "urn:ietf:params:scim:schemas:core:2.0:Group",
			"name":    "Group", "description": "SCIM Group (mapped onto AuthExternalGroups rows)",
			"attributes": []any{
				map[string]any{"name": "displayName", "type": "string", "required": true},
				map[string]any{"name": "externalId", "type": "string"},
				map[string]any{"name": "members", "type": "complex", "multiValued": true},
			},
		},
	})
}

func listResponse(start, total int, resources []any) map[string]any {
	if resources == nil {
		resources = []any{}
	}
	return map[string]any{
		"schemas":      []string{"urn:ietf:params:scim:api:messages:2.0:ListResponse"},
		"totalResults": total, "startIndex": start, "itemsPerPage": len(resources),
		"Resources": resources,
	}
}

// ---------------------------------------------------------------------------
// Filter + paging.
// ---------------------------------------------------------------------------

// scimFilter is one parsed `attr eq "value"` expression.
type scimFilter struct {
	attr  string
	value string
}

// parseSCIMFilter parses the narrow filter dialect this handler speaks:
// exactly `attr eq "value"`. Anything else is a 400, never a 500.
func parseSCIMFilter(raw string) (scimFilter, []byte, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return scimFilter{}, nil, true
	}
	m := scimFilterRE.FindStringSubmatch(raw)
	if m == nil {
		resp, _ := scimAnswer(400, "", scimError(400, "invalidFilter",
			fmt.Sprintf("unsupported filter %q: only `<attr> eq \"value\"` is supported", raw)))
		return scimFilter{}, resp, false
	}
	unquoted, err := strconv.Unquote(`"` + m[2] + `"`)
	if err != nil {
		resp, _ := scimAnswer(400, "", scimError(400, "invalidFilter",
			fmt.Sprintf("unsupported filter %q: only `<attr> eq \"value\"` is supported", raw)))
		return scimFilter{}, resp, false
	}
	return scimFilter{attr: m[1], value: unquoted}, nil, true
}

var scimFilterRE = regexp.MustCompile(`^([A-Za-z]+)\s+eq\s+"((?:[^"\\]|\\.)*)"$`)

// scimPage parses startIndex/count. Defaults: start at 1, 100 per page,
// capped at 200 (the advertised maxResults).
func scimPage(raw string) (start, count int, errResp []byte, ok bool) {
	start, count = 1, 100
	if raw == "" {
		return start, count, nil, true
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", "unparseable query string"))
		return 0, 0, resp, false
	}
	if v := q.Get("startIndex"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", "startIndex must be an integer >= 1"))
			return 0, 0, resp, false
		}
		start = n
	}
	if v := q.Get("count"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", "count must be an integer >= 0"))
			return 0, 0, resp, false
		}
		count = n
		if count > 200 {
			count = 200
		}
	}
	f := q.Get("filter")
	_ = f
	return start, count, nil, true
}

func scimFilterValue(raw, key string) string {
	q, err := url.ParseQuery(raw)
	if err != nil {
		return ""
	}
	return q.Get(key)
}

// pageSlice applies startIndex/count to an in-memory list and reports
// the SCIM triple. IdP directories fit in one fetch; the handler caps
// the backing fetch instead of keysetting through GraphQL.
func pageSlice[T any](all []T, start, count int) (page []T, total int) {
	total = len(all)
	from := start - 1
	if from >= len(all) || count == 0 {
		return []T{}, total
	}
	to := from + count
	if to > len(all) {
		to = len(all)
	}
	return all[from:to], total
}

// ---------------------------------------------------------------------------
// Users. SCIM scope is kind-human accounts: service accounts (scim:,
// plugin:) are the plumbing, never the directory.
// ---------------------------------------------------------------------------

type scimUserRow struct {
	ID       string `json:"id"`
	Email    string `json:"email"`
	Disabled bool   `json:"disabled"`
	Kind     string `json:"kind"`
}

// isHuman reports whether the row is in SCIM scope. Service accounts
// (scim:, plugin:) are the plumbing, never the directory: a SCIM lookup
// that lands on one answers as if the row did not exist.
func (u *scimUserRow) isHuman() bool { return u != nil && u.Kind == "human" && u.Email != "" }

func (s *scimServer) fetchUser(ctx context.Context, id string) (*scimUserRow, error) {
	var out struct {
		Users []scimUserRow `json:"users"`
	}
	if err := s.query(ctx,
		`query($id: UUID!) { users(filter: { id: { _eq: $id } }) { id email disabled kind } }`,
		map[string]any{"id": id}, &out); err != nil {
		return nil, err
	}
	if len(out.Users) == 0 || !out.Users[0].isHuman() {
		return nil, nil
	}
	return &out.Users[0], nil
}

func (s *scimServer) fetchUserByEmail(ctx context.Context, email string) (*scimUserRow, error) {
	var out struct {
		Users []scimUserRow `json:"users"`
	}
	if err := s.query(ctx,
		`query($email: String!) { users(filter: { email: { _eq: $email } }) { id email disabled kind } }`,
		map[string]any{"email": email}, &out); err != nil {
		return nil, err
	}
	for i := range out.Users {
		if out.Users[i].isHuman() {
			return &out.Users[i], nil
		}
	}
	return nil, nil
}

// userExternalIDs maps user ids to their subject for this connection.
func (s *scimServer) userExternalIDs(ctx context.Context) (map[string]string, error) {
	var out struct {
		OAuthIdentities []struct {
			Subject string `json:"subject"`
			User    *struct {
				ID string `json:"id"`
			} `json:"user"`
		} `json:"oAuthIdentities"`
	}
	if err := s.query(ctx,
		`query($provider: String!) { oAuthIdentities(filter: { provider: { _eq: $provider } }) { subject user { id } } }`,
		map[string]any{"provider": s.connection}, &out); err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, oi := range out.OAuthIdentities {
		if oi.User != nil && oi.User.ID != "" {
			m[oi.User.ID] = oi.Subject
		}
	}
	return m, nil
}

func scimUserResource(u *scimUserRow, externalID string) map[string]any {
	active := !u.Disabled
	r := map[string]any{
		"schemas":  []string{"urn:ietf:params:scim:schemas:core:2.0:User"},
		"id":       u.ID,
		"userName": u.Email,
		"emails":   []any{map[string]any{"value": u.Email, "primary": true}},
		"active":   active,
		"meta":     map[string]any{"resourceType": "User"},
	}
	if externalID != "" {
		r["externalId"] = externalID
	}
	return r
}

func scimUserETag(u *scimUserRow) string {
	return fmt.Sprintf(`W/"user-%s-%t"`, u.ID, u.Disabled)
}

// checkIfMatch enforces If-Match against the current etag. Empty
// If-Match or "*" always passes; a mismatch is a 412 in-envelope.
func checkIfMatch(ifMatch, etag string) []byte {
	ifMatch = strings.TrimSpace(ifMatch)
	if ifMatch == "" || ifMatch == "*" {
		return nil
	}
	if ifMatch != etag {
		resp, _ := scimAnswer(412, "", scimError(412, "", "If-Match precondition failed: the resource changed"))
		return resp
	}
	return nil
}

// scimUserInput is the writable slice of a SCIM User body.
type scimUserInput struct {
	UserName   string
	Email      string
	ExternalID string
	Active     *bool
}

func parseSCIMUserInput(raw json.RawMessage) (scimUserInput, []byte, bool) {
	var in scimUserInput
	if len(raw) == 0 {
		resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", "user body is required"))
		return in, resp, false
	}
	var body struct {
		UserName   string `json:"userName"`
		ExternalID string `json:"externalId"`
		Active     *bool  `json:"active"`
		Emails     []struct {
			Value   string `json:"value"`
			Primary *bool  `json:"primary"`
		} `json:"emails"`
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	_ = dec
	if err := json.Unmarshal(raw, &body); err != nil {
		resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", fmt.Sprintf("user body is not valid SCIM: %v", err)))
		return in, resp, false
	}
	in.UserName = strings.TrimSpace(body.UserName)
	in.ExternalID = strings.TrimSpace(body.ExternalID)
	in.Active = body.Active
	for _, em := range body.Emails {
		em.Value = strings.TrimSpace(em.Value)
		if em.Value == "" {
			continue
		}
		if em.Primary != nil && *em.Primary {
			in.Email = strings.ToLower(em.Value)
			break
		}
		if in.Email == "" {
			in.Email = strings.ToLower(em.Value)
		}
	}
	if in.Email == "" && in.UserName != "" {
		in.Email = strings.ToLower(in.UserName)
	}
	return in, nil, true
}

func (s *scimServer) usersList(ctx context.Context, rawQuery string) ([]byte, error) {
	start, count, errResp, ok := scimPage(rawQuery)
	if !ok {
		return errResp, nil
	}
	f, errResp, ok := parseSCIMFilter(scimFilterValue(rawQuery, "filter"))
	if !ok {
		return errResp, nil
	}
	extIDs, err := s.userExternalIDs(ctx)
	if err != nil {
		return nil, err
	}
	render := func(u *scimUserRow) any { return scimUserResource(u, extIDs[u.ID]) }

	switch {
	case f.attr == "":
		var out struct {
			Users []scimUserRow `json:"users"`
		}
		if err := s.query(ctx,
			`query { users(filter: { kind: { _eq: human } }, limit: 10000) { id email disabled } }`,
			nil, &out); err != nil {
			return nil, err
		}
		page, total := pageSlice(out.Users, start, count)
		res := make([]any, 0, len(page))
		for i := range page {
			res = append(res, render(&page[i]))
		}
		return scimAnswer(200, "", listResponse(start, total, res))
	case f.attr == "userName":
		u, err := s.fetchUserByEmail(ctx, strings.ToLower(f.value))
		if err != nil {
			return nil, err
		}
		if u == nil {
			return scimAnswer(200, "", listResponse(start, 0, nil))
		}
		return scimAnswer(200, "", listResponse(start, 1, []any{render(u)}))
	case f.attr == "externalId":
		var linked struct {
			OAuthIdentities []struct {
				User *struct {
					ID string `json:"id"`
				} `json:"user"`
			} `json:"oAuthIdentities"`
		}
		if err := s.query(ctx,
			`query($provider: String!, $subject: String!) { oAuthIdentities(filter: { provider: { _eq: $provider }, subject: { _eq: $subject } }) { user { id } } }`,
			map[string]any{"provider": s.connection, "subject": f.value}, &linked); err != nil {
			return nil, err
		}
		if len(linked.OAuthIdentities) == 0 || linked.OAuthIdentities[0].User == nil {
			return scimAnswer(200, "", listResponse(start, 0, nil))
		}
		u, err := s.fetchUser(ctx, linked.OAuthIdentities[0].User.ID)
		if err != nil {
			return nil, err
		}
		if u == nil {
			return scimAnswer(200, "", listResponse(start, 0, nil))
		}
		return scimAnswer(200, "", listResponse(start, 1, []any{render(u)}))
	default:
		return scimAnswer(400, "", scimError(400, "invalidFilter",
			fmt.Sprintf("unsupported user filter attribute %q: userName and externalId are supported", f.attr)))
	}
}

// usersCreate provisions (or adopts) the user the IdP pushes. The write
// is idempotent: an externalId already linked, or an email already
// present, converges onto that row instead of failing.
func (s *scimServer) usersCreate(ctx context.Context, raw json.RawMessage) ([]byte, error) {
	in, errResp, ok := parseSCIMUserInput(raw)
	if !ok {
		return errResp, nil
	}
	if in.Email == "" || !strings.Contains(in.Email, "@") {
		return scimAnswer(400, "", scimError(400, "invalidValue", "userName (or a primary email) is required"))
	}
	u, created, errResp, err := s.findOrProvisionUser(ctx, in)
	if err != nil {
		return nil, err
	}
	if errResp != nil {
		return errResp, nil
	}
	extIDs, err := s.userExternalIDs(ctx)
	if err != nil {
		return nil, err
	}
	status := 201
	if !created {
		status = 200
	}
	return scimAnswer(status, scimUserETag(u), scimUserResource(u, extIDs[u.ID]))
}

// findOrProvisionUser resolves in to its Users row, creating, adopting,
// and activating as the body says. Returns the row and whether it was
// created; errResp carries an in-envelope refusal (409).
func (s *scimServer) findOrProvisionUser(ctx context.Context, in scimUserInput) (u *scimUserRow, created bool, errResp []byte, err error) {
	// 1. Already linked on (connection, externalId): that row wins.
	if in.ExternalID != "" {
		var linked struct {
			OAuthIdentities []struct {
				User *struct {
					ID string `json:"id"`
				} `json:"user"`
			} `json:"oAuthIdentities"`
		}
		if qerr := s.query(ctx,
			`query($provider: String!, $subject: String!) { oAuthIdentities(filter: { provider: { _eq: $provider }, subject: { _eq: $subject } }) { user { id } } }`,
			map[string]any{"provider": s.connection, "subject": in.ExternalID}, &linked); qerr != nil {
			return nil, false, nil, qerr
		}
		if len(linked.OAuthIdentities) > 0 && linked.OAuthIdentities[0].User != nil {
			var ferr error
			u, ferr = s.fetchUser(ctx, linked.OAuthIdentities[0].User.ID)
			if ferr != nil {
				return nil, false, nil, ferr
			}
			if u == nil {
				resp, _ := scimAnswer(404, "", scimError(404, "", "externalId links to a user that no longer exists"))
				return nil, false, resp, nil
			}
		}
	}
	// 2. Same email: the pushed directory adopts the row.
	if u == nil {
		var qerr error
		u, qerr = s.fetchUserByEmail(ctx, in.Email)
		if qerr != nil {
			return nil, false, nil, qerr
		}
	}
	// 3. Otherwise create (kind defaults to human).
	if u == nil {
		var createdOut struct {
			CreateUsers *scimUserRow `json:"createUsers"`
		}
		if merr := s.mutate(ctx,
			`mutation($email: String!) { createUsers(input: { email: $email }) { id email disabled } }`,
			map[string]any{"email": in.Email}, &createdOut); merr != nil {
			if isConflict(merr) {
				// Raced with another push: re-read the row it made.
				u, merr = s.fetchUserByEmail(ctx, in.Email)
				if merr != nil {
					return nil, false, nil, merr
				}
				if u == nil {
					return nil, false, nil, fmt.Errorf("auth.scim.request: user create conflicted but the row is missing")
				}
			} else {
				return nil, false, nil, merr
			}
		} else {
			if createdOut.CreateUsers == nil {
				return nil, false, nil, fmt.Errorf("auth.scim.request: create user: empty response")
			}
			u = createdOut.CreateUsers
			created = true
		}
	}
	// externalId lands on the row (conflict = a racing push won: success).
	if in.ExternalID != "" {
		var linkOut map[string]any
		if lerr := s.mutate(ctx,
			`mutation($userID: UUID!, $provider: String!, $subject: String!, $email: String) { createOAuthIdentities(input: { userId: $userID, provider: $provider, subject: $subject, email: $email }) { id } }`,
			map[string]any{"userID": u.ID, "provider": s.connection, "subject": in.ExternalID, "email": in.Email}, &linkOut); lerr != nil {
			if !isConflict(lerr) {
				return nil, false, nil, lerr
			}
			// The pair linked elsewhere: it must be this row, else 409.
			var linked struct {
				OAuthIdentities []struct {
					User *struct {
						ID string `json:"id"`
					} `json:"user"`
				} `json:"oAuthIdentities"`
			}
			if qerr := s.query(ctx,
				`query($provider: String!, $subject: String!) { oAuthIdentities(filter: { provider: { _eq: $provider }, subject: { _eq: $subject } }) { user { id } } }`,
				map[string]any{"provider": s.connection, "subject": in.ExternalID}, &linked); qerr != nil {
				return nil, false, nil, qerr
			}
			if len(linked.OAuthIdentities) == 0 || linked.OAuthIdentities[0].User == nil ||
				linked.OAuthIdentities[0].User.ID != u.ID {
				resp, _ := scimAnswer(409, "", scimError(409, "uniqueness", "externalId is already linked to another user"))
				return nil, false, resp, nil
			}
		}
	}
	// Email and active converge onto the body.
	updates := map[string]any{}
	if !strings.EqualFold(u.Email, in.Email) {
		updates["email"] = in.Email
	}
	if in.Active != nil && u.Disabled == *in.Active {
		updates["disabled"] = !*in.Active
	}
	if len(updates) > 0 {
		var updated struct {
			UpdateUsers *scimUserRow `json:"updateUsers"`
		}
		if uerr := s.mutate(ctx,
			`mutation($id: ID!, $in: UsersUpdateInput!) { updateUsers(id: $id, input: $in) { id email disabled } }`,
			map[string]any{"id": u.ID, "in": updates}, &updated); uerr != nil {
			return nil, false, nil, uerr
		}
		if updated.UpdateUsers == nil {
			return nil, false, nil, fmt.Errorf("auth.scim.request: update user: empty response")
		}
		u = updated.UpdateUsers
	}
	// A PUT-style body without active but a disabled row re-enables:
	// callers say so explicitly; create/PUT converge here.
	_ = created
	return u, created, nil, nil
}

func (s *scimServer) usersGet(ctx context.Context, id string, ifMatch string) ([]byte, error) {
	u, err := s.fetchUser(ctx, id)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return scimAnswer(404, "", scimError(404, "", "user not found"))
	}
	extIDs, err := s.userExternalIDs(ctx)
	if err != nil {
		return nil, err
	}
	res := scimUserResource(u, extIDs[u.ID])
	if resp := checkIfMatch(ifMatch, scimUserETag(u)); resp != nil {
		return resp, nil
	}
	return scimAnswer(200, scimUserETag(u), res)
}

func (s *scimServer) usersReplace(ctx context.Context, id string, raw json.RawMessage, ifMatch string) ([]byte, error) {
	u, err := s.fetchUser(ctx, id)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return scimAnswer(404, "", scimError(404, "", "user not found"))
	}
	if resp := checkIfMatch(ifMatch, scimUserETag(u)); resp != nil {
		return resp, nil
	}
	in, errResp, ok := parseSCIMUserInput(raw)
	if !ok {
		return errResp, nil
	}
	if in.Email == "" || !strings.Contains(in.Email, "@") {
		return scimAnswer(400, "", scimError(400, "invalidValue", "userName (or a primary email) is required"))
	}
	// PUT targets the row in the path; an externalId naming another
	// row's link is a 409, never a merge.
	if in.ExternalID != "" {
		var linked struct {
			OAuthIdentities []struct {
				User *struct {
					ID string `json:"id"`
				} `json:"user"`
			} `json:"oAuthIdentities"`
		}
		if qerr := s.query(ctx,
			`query($provider: String!, $subject: String!) { oAuthIdentities(filter: { provider: { _eq: $provider }, subject: { _eq: $subject } }) { user { id } } }`,
			map[string]any{"provider": s.connection, "subject": in.ExternalID}, &linked); qerr != nil {
			return nil, qerr
		}
		if len(linked.OAuthIdentities) > 0 && linked.OAuthIdentities[0].User != nil &&
			linked.OAuthIdentities[0].User.ID != id {
			return scimAnswer(409, "", scimError(409, "uniqueness", "externalId is already linked to another user"))
		}
	}
	nu, _, errResp, err := s.convergeUserRow(ctx, u, id, in)
	if err != nil {
		return nil, err
	}
	if errResp != nil {
		return errResp, nil
	}
	u = nu
	extIDs, err := s.userExternalIDs(ctx)
	if err != nil {
		return nil, err
	}
	return scimAnswer(200, scimUserETag(u), scimUserResource(u, extIDs[u.ID]))
}

// convergeUserRow links in.ExternalID to id (409 when it names another
// row) and converges email/active onto the body.
func (s *scimServer) convergeUserRow(ctx context.Context, u *scimUserRow, id string, in scimUserInput) (*scimUserRow, bool, []byte, error) {
	if in.ExternalID != "" {
		var linkOut map[string]any
		if lerr := s.mutate(ctx,
			`mutation($userID: UUID!, $provider: String!, $subject: String!, $email: String) { createOAuthIdentities(input: { userId: $userID, provider: $provider, subject: $subject, email: $email }) { id } }`,
			map[string]any{"userID": id, "provider": s.connection, "subject": in.ExternalID, "email": in.Email}, &linkOut); lerr != nil && !isConflict(lerr) {
			return nil, false, nil, lerr
		}
	}
	updates := map[string]any{}
	if !strings.EqualFold(u.Email, in.Email) {
		updates["email"] = in.Email
	}
	if in.Active != nil && u.Disabled == *in.Active {
		updates["disabled"] = !*in.Active
	}
	if len(updates) > 0 {
		var updated struct {
			UpdateUsers *scimUserRow `json:"updateUsers"`
		}
		if uerr := s.mutate(ctx,
			`mutation($id: ID!, $in: UsersUpdateInput!) { updateUsers(id: $id, input: $in) { id email disabled } }`,
			map[string]any{"id": id, "in": updates}, &updated); uerr != nil {
			return nil, false, nil, uerr
		}
		if updated.UpdateUsers == nil {
			return nil, false, nil, fmt.Errorf("auth.scim.request: update user: empty response")
		}
		u = updated.UpdateUsers
	}
	return u, false, nil, nil
}

// scimPatchOp is one RFC 7644 §3.5.2 operation.
type scimPatchOp struct {
	Op    string          `json:"op"`
	Path  string          `json:"path"`
	Value json.RawMessage `json:"value"`
}

func parseSCIMPatch(raw json.RawMessage) ([]scimPatchOp, []byte, bool) {
	if len(raw) == 0 {
		resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", "patch body is required"))
		return nil, resp, false
	}
	var body struct {
		Schemas    []string      `json:"schemas"`
		Operations []scimPatchOp `json:"Operations"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", fmt.Sprintf("patch body is not valid SCIM: %v", err)))
		return nil, resp, false
	}
	if len(body.Operations) == 0 {
		resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", "patch needs at least one Operation"))
		return nil, resp, false
	}
	return body.Operations, nil, true
}

func (s *scimServer) usersPatch(ctx context.Context, id string, raw json.RawMessage, ifMatch string) ([]byte, error) {
	u, err := s.fetchUser(ctx, id)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return scimAnswer(404, "", scimError(404, "", "user not found"))
	}
	if resp := checkIfMatch(ifMatch, scimUserETag(u)); resp != nil {
		return resp, nil
	}
	ops, errResp, ok := parseSCIMPatch(raw)
	if !ok {
		return errResp, nil
	}
	in := scimUserInput{Email: u.Email, Active: boolPtr(!u.Disabled)}
	extIDs, err := s.userExternalIDs(ctx)
	if err != nil {
		return nil, err
	}
	in.ExternalID = extIDs[id]
	for _, op := range ops {
		switch strings.ToLower(op.Op) {
		case "replace":
			if errResp := applyUserReplaceOp(&in, op); errResp != nil {
				return errResp, nil
			}
		case "add":
			if errResp := applyUserAddOp(&in, op); errResp != nil {
				return errResp, nil
			}
		case "remove":
			if errResp := applyUserRemoveOp(&in, op); errResp != nil {
				return errResp, nil
			}
		default:
			return scimAnswer(400, "", scimError(400, "invalidValue", fmt.Sprintf("unsupported patch op %q", op.Op)))
		}
	}
	if in.Email == "" || !strings.Contains(in.Email, "@") {
		return scimAnswer(400, "", scimError(400, "invalidValue", "patch leaves the user without a usable email"))
	}
	nu, _, errResp, err := s.convergeUserRow(ctx, u, id, in)
	if err != nil {
		return nil, err
	}
	if errResp != nil {
		return errResp, nil
	}
	u = nu
	extIDs, err = s.userExternalIDs(ctx)
	if err != nil {
		return nil, err
	}
	return scimAnswer(200, scimUserETag(u), scimUserResource(u, extIDs[u.ID]))
}

func boolPtr(b bool) *bool { return &b }

func applyUserReplaceOp(in *scimUserInput, op scimPatchOp) []byte {
	path := strings.TrimSpace(op.Path)
	if path == "" {
		var v struct {
			UserName string `json:"userName"`
			Active   *bool  `json:"active"`
		}
		if err := json.Unmarshal(op.Value, &v); err != nil {
			resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", "replace value is not a user object"))
			return resp
		}
		if strings.TrimSpace(v.UserName) != "" {
			in.Email = strings.ToLower(strings.TrimSpace(v.UserName))
		}
		if v.Active != nil {
			in.Active = v.Active
		}
		return nil
	}
	switch strings.ToLower(path) {
	case "active":
		var v bool
		if err := json.Unmarshal(op.Value, &v); err != nil {
			resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", "active must be a boolean"))
			return resp
		}
		in.Active = &v
	case "username", "emails.value":
		var v string
		if err := json.Unmarshal(op.Value, &v); err != nil || strings.TrimSpace(v) == "" {
			resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", "replacement email must be a non-empty string"))
			return resp
		}
		in.Email = strings.ToLower(strings.TrimSpace(v))
	case "externalid":
		var v string
		if err := json.Unmarshal(op.Value, &v); err != nil {
			resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", "externalId must be a string"))
			return resp
		}
		in.ExternalID = strings.TrimSpace(v)
	default:
		resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", fmt.Sprintf("unsupported user patch path %q", op.Path)))
		return resp
	}
	return nil
}

func applyUserAddOp(in *scimUserInput, op scimPatchOp) []byte {
	path := strings.ToLower(strings.TrimSpace(op.Path))
	if path != "" && path != "emails" {
		resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", fmt.Sprintf("unsupported user add path %q", op.Path)))
		return resp
	}
	var vals []struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(op.Value, &vals); err != nil {
		var single struct {
			Value string `json:"value"`
		}
		if serr := json.Unmarshal(op.Value, &single); serr != nil || strings.TrimSpace(single.Value) == "" {
			resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", "add value must be an email object or list"))
			return resp
		}
		vals = []struct {
			Value string `json:"value"`
		}{single}
	}
	for _, v := range vals {
		if strings.TrimSpace(v.Value) != "" {
			in.Email = strings.ToLower(strings.TrimSpace(v.Value))
		}
	}
	return nil
}

func applyUserRemoveOp(in *scimUserInput, op scimPatchOp) []byte {
	path := strings.ToLower(strings.TrimSpace(op.Path))
	if path != "emails" && !strings.HasPrefix(path, "emails[") {
		resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", fmt.Sprintf("unsupported user remove path %q", op.Path)))
		return resp
	}
	// Removing the only email would orphan the row; refuse, never 500.
	resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", "emails cannot be removed: a user needs its login email"))
	return resp
}

// usersDelete deactivates: data outlives the IdP's view of it, and a
// later push or OIDC login with the same externalId lands on the same
// row. Removing a user from every group leaves the account alone —
// deactivation is only ever active:false (or DELETE).
func (s *scimServer) usersDelete(ctx context.Context, id string, ifMatch string) ([]byte, error) {
	u, err := s.fetchUser(ctx, id)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return scimAnswer(404, "", scimError(404, "", "user not found"))
	}
	if resp := checkIfMatch(ifMatch, scimUserETag(u)); resp != nil {
		return resp, nil
	}
	if !u.Disabled {
		var updated struct {
			UpdateUsers *scimUserRow `json:"updateUsers"`
		}
		if uerr := s.mutate(ctx,
			`mutation($id: ID!) { updateUsers(id: $id, input: { disabled: true }) { id email disabled } }`,
			map[string]any{"id": id}, &updated); uerr != nil {
			return nil, uerr
		}
	}
	return scimAnswer(204, "", map[string]any{})
}

// ---------------------------------------------------------------------------
// Groups. A SCIM group's id is the AuthExternalGroups.id; externalId is
// the IdP-side key it pushes (defaulting to the assigned id).
// ---------------------------------------------------------------------------

type scimGroupRow struct {
	ID          string  `json:"id"`
	ExternalID  string  `json:"externalId"`
	DisplayName string  `json:"displayName"`
	MemberCount int     `json:"memberCount"`
	LastSeenAt  *string `json:"lastSeenAt"`
	UpdatedAt   *string `json:"updatedAt"`
}

type scimGroupMemberRow struct {
	ID              string `json:"id"`
	ExternalGroupID string `json:"externalGroupId"`
	UserID          string `json:"userId"`
}

func (s *scimServer) fetchGroup(ctx context.Context, id string) (*scimGroupRow, error) {
	var out struct {
		AuthExternalGroups []scimGroupRow `json:"authExternalGroups"`
	}
	if err := s.query(ctx,
		`query($id: UUID!) { authExternalGroups(filter: { id: { _eq: $id } }) { id externalId displayName memberCount lastSeenAt updatedAt } }`,
		map[string]any{"id": id}, &out); err != nil {
		return nil, err
	}
	if len(out.AuthExternalGroups) == 0 {
		return nil, nil
	}
	g := out.AuthExternalGroups[0]
	return &g, nil
}

func (s *scimServer) fetchGroupByExternalID(ctx context.Context, externalID string) (*scimGroupRow, error) {
	var out struct {
		AuthExternalGroups []scimGroupRow `json:"authExternalGroups"`
	}
	if err := s.query(ctx,
		`query($connection: String!, $externalID: String!) { authExternalGroups(filter: { connection: { _eq: $connection }, externalId: { _eq: $externalID } }) { id externalId displayName memberCount lastSeenAt updatedAt } }`,
		map[string]any{"connection": s.connection, "externalID": externalID}, &out); err != nil {
		return nil, err
	}
	if len(out.AuthExternalGroups) == 0 {
		return nil, nil
	}
	g := out.AuthExternalGroups[0]
	return &g, nil
}

func (s *scimServer) groupMemberIDs(ctx context.Context, groupID string) ([]string, error) {
	var out struct {
		AuthExternalGroupMembers []scimGroupMemberRow `json:"authExternalGroupMembers"`
	}
	if err := s.query(ctx,
		`query($groupID: UUID!) { authExternalGroupMembers(filter: { externalGroupId: { _eq: $groupID } }, limit: 10000) { id externalGroupId userId } }`,
		map[string]any{"groupID": groupID}, &out); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out.AuthExternalGroupMembers))
	for _, m := range out.AuthExternalGroupMembers {
		ids = append(ids, m.UserID)
	}
	return ids, nil
}

func (s *scimServer) userEmails(ctx context.Context, ids []string) (map[string]string, error) {
	m := map[string]string{}
	if len(ids) == 0 {
		return m, nil
	}
	var out struct {
		Users []scimUserRow `json:"users"`
	}
	if err := s.query(ctx,
		`query($ids: [UUID!]!) { users(filter: { id: { _in: $ids } }, limit: 10000) { id email disabled } }`,
		map[string]any{"ids": ids}, &out); err != nil {
		return nil, err
	}
	for _, u := range out.Users {
		m[u.ID] = u.Email
	}
	return m, nil
}

func scimGroupResource(g *scimGroupRow, memberIDs []string, emails map[string]string) map[string]any {
	members := make([]any, 0, len(memberIDs))
	for _, id := range memberIDs {
		m := map[string]any{"value": id}
		if em, ok := emails[id]; ok && em != "" {
			m["display"] = em
		}
		members = append(members, m)
	}
	r := map[string]any{
		"schemas":     []string{"urn:ietf:params:scim:schemas:core:2.0:Group"},
		"id":          g.ID,
		"displayName": g.DisplayName,
		"members":     members,
		"meta":        map[string]any{"resourceType": "Group"},
	}
	if g.ExternalID != "" {
		r["externalId"] = g.ExternalID
	}
	return r
}

func scimGroupETag(g *scimGroupRow, memberCount int) string {
	return fmt.Sprintf(`W/"group-%s-%d"`, g.ID, memberCount)
}

func (s *scimServer) groupsList(ctx context.Context, rawQuery string) ([]byte, error) {
	start, count, errResp, ok := scimPage(rawQuery)
	if !ok {
		return errResp, nil
	}
	f, errResp, ok := parseSCIMFilter(scimFilterValue(rawQuery, "filter"))
	if !ok {
		return errResp, nil
	}
	var rows []scimGroupRow
	switch {
	case f.attr == "":
		var out struct {
			AuthExternalGroups []scimGroupRow `json:"authExternalGroups"`
		}
		if err := s.query(ctx,
			`query($connection: String!) { authExternalGroups(filter: { connection: { _eq: $connection } }, limit: 10000) { id externalId displayName memberCount lastSeenAt updatedAt } }`,
			map[string]any{"connection": s.connection}, &out); err != nil {
			return nil, err
		}
		rows = out.AuthExternalGroups
	case f.attr == "displayName":
		var out struct {
			AuthExternalGroups []scimGroupRow `json:"authExternalGroups"`
		}
		if err := s.query(ctx,
			`query($connection: String!, $name: String!) { authExternalGroups(filter: { connection: { _eq: $connection }, displayName: { _eq: $name } }) { id externalId displayName memberCount lastSeenAt updatedAt } }`,
			map[string]any{"connection": s.connection, "name": f.value}, &out); err != nil {
			return nil, err
		}
		rows = out.AuthExternalGroups
	default:
		return scimAnswer(400, "", scimError(400, "invalidFilter",
			fmt.Sprintf("unsupported group filter attribute %q: displayName is supported", f.attr)))
	}
	page, total := pageSlice(rows, start, count)
	res := make([]any, 0, len(page))
	for i := range page {
		members, err := s.groupMemberIDs(ctx, page[i].ID)
		if err != nil {
			return nil, err
		}
		emails, err := s.userEmails(ctx, members)
		if err != nil {
			return nil, err
		}
		res = append(res, scimGroupResource(&page[i], members, emails))
	}
	return scimAnswer(200, "", listResponse(start, total, res))
}

// scimGroupInput is the writable slice of a SCIM Group body.
type scimGroupInput struct {
	DisplayName string
	ExternalID  string
	Members     []string
	MembersSet  bool
}

func parseSCIMGroupInput(raw json.RawMessage) (scimGroupInput, []byte, bool) {
	var in scimGroupInput
	if len(raw) == 0 {
		resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", "group body is required"))
		return in, resp, false
	}
	var body struct {
		DisplayName string `json:"displayName"`
		ExternalID  string `json:"externalId"`
		Members     []struct {
			Value string `json:"value"`
		} `json:"members"`
		MembersRaw json.RawMessage `json:"-"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", fmt.Sprintf("group body is not valid SCIM: %v", err)))
		return in, resp, false
	}
	in.DisplayName = strings.TrimSpace(body.DisplayName)
	in.ExternalID = strings.TrimSpace(body.ExternalID)
	// members present (even empty) means "the IdP enumerated the set".
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err == nil {
		if _, ok := rawMap["members"]; ok {
			in.MembersSet = true
		}
	}
	for _, m := range body.Members {
		if strings.TrimSpace(m.Value) != "" {
			in.Members = append(in.Members, strings.TrimSpace(m.Value))
		}
	}
	return in, nil, true
}

func (s *scimServer) groupsCreate(ctx context.Context, raw json.RawMessage) ([]byte, error) {
	in, errResp, ok := parseSCIMGroupInput(raw)
	if !ok {
		return errResp, nil
	}
	if in.DisplayName == "" {
		return scimAnswer(400, "", scimError(400, "invalidValue", "displayName is required"))
	}
	// Idempotent: an externalId already pushed converges onto its row;
	// without one, a same-named row of this connection does.
	var g *scimGroupRow
	if in.ExternalID != "" {
		var err error
		g, err = s.fetchGroupByExternalID(ctx, in.ExternalID)
		if err != nil {
			return nil, err
		}
	} else {
		var out struct {
			AuthExternalGroups []scimGroupRow `json:"authExternalGroups"`
		}
		if err := s.query(ctx,
			`query($connection: String!, $name: String!) { authExternalGroups(filter: { connection: { _eq: $connection }, displayName: { _eq: $name } }) { id externalId displayName memberCount lastSeenAt updatedAt } }`,
			map[string]any{"connection": s.connection, "name": in.DisplayName}, &out); err != nil {
			return nil, err
		}
		if len(out.AuthExternalGroups) > 0 {
			g = &out.AuthExternalGroups[0]
		}
	}
	created := false
	if g == nil {
		now := time.Now().UTC().Format(time.RFC3339)
		// A POST without an externalId still needs a unique
		// (connection, external_id) pair at create time (the row's
		// own id is only known after). The pending key is
		// deterministic in the display name so a racing push
		// converges onto the winner instead of doubling; the row
		// is re-keyed to its own id immediately below.
		effExternal := in.ExternalID
		if effExternal == "" {
			effExternal = "pending:" + s.connection + ":" + in.DisplayName
		}
		var createdOut struct {
			CreateAuthExternalGroups *scimGroupRow `json:"createAuthExternalGroups"`
		}
		if merr := s.mutate(ctx,
			`mutation($connection: String!, $externalID: String!, $displayName: String!, $now: DateTime!) { createAuthExternalGroups(input: { connection: $connection, externalId: $externalID, displayName: $displayName, memberCount: 0, lastSeenAt: $now }) { id externalId displayName memberCount lastSeenAt updatedAt } }`,
			map[string]any{
				"connection": s.connection, "externalID": effExternal,
				"displayName": in.DisplayName, "now": now,
			}, &createdOut); merr != nil {
			if isConflict(merr) {
				// Raced with another push for the same pair.
				g, merr = s.fetchGroupByExternalID(ctx, effExternal)
				if merr != nil {
					return nil, merr
				}
				if g == nil {
					return nil, fmt.Errorf("auth.scim.request: group create conflicted but the row is missing")
				}
			} else {
				return nil, merr
			}
		} else {
			if createdOut.CreateAuthExternalGroups == nil {
				return nil, fmt.Errorf("auth.scim.request: create group: empty response")
			}
			g = createdOut.CreateAuthExternalGroups
			created = true
		}
		// A POST without an externalId keys the row by its own id, so
		// the unique (connection, external_id) pair stays meaningful
		// and a later PUT/PATCH/DELETE addresses it.
		if created && in.ExternalID == "" {
			var updated struct {
				UpdateAuthExternalGroups *scimGroupRow `json:"updateAuthExternalGroups"`
			}
			if uerr := s.mutate(ctx,
				`mutation($id: ID!, $in: AuthExternalGroupsUpdateInput!) { updateAuthExternalGroups(id: $id, input: $in) { id externalId displayName memberCount lastSeenAt updatedAt } }`,
				map[string]any{"id": g.ID, "in": map[string]any{"externalId": g.ID}}, &updated); uerr != nil {
				return nil, uerr
			}
			if updated.UpdateAuthExternalGroups != nil {
				g = updated.UpdateAuthExternalGroups
			}
		}
	}
	if in.DisplayName != "" && in.DisplayName != g.DisplayName {
		if errResp, err := s.setGroupDisplayName(ctx, g.ID, in.DisplayName); err != nil {
			return nil, err
		} else if errResp != nil {
			return errResp, nil
		}
		g.DisplayName = in.DisplayName
	}
	if in.MembersSet {
		if errResp, err := s.setGroupMembers(ctx, g.ID, in.Members); err != nil {
			return nil, err
		} else if errResp != nil {
			return errResp, nil
		}
	}
	if errResp, err := s.touchGroup(ctx, g); err != nil {
		return nil, err
	} else if errResp != nil {
		return errResp, nil
	}
	members, err := s.groupMemberIDs(ctx, g.ID)
	if err != nil {
		return nil, err
	}
	emails, err := s.userEmails(ctx, members)
	if err != nil {
		return nil, err
	}
	s.runAfterGroups(ctx)
	status := 201
	if !created {
		status = 200
	}
	return scimAnswer(status, scimGroupETag(g, len(members)), scimGroupResource(g, members, emails))
}

func (s *scimServer) groupsGet(ctx context.Context, id string, ifMatch string) ([]byte, error) {
	g, err := s.fetchGroup(ctx, id)
	if err != nil {
		return nil, err
	}
	if g == nil {
		return scimAnswer(404, "", scimError(404, "", "group not found"))
	}
	members, err := s.groupMemberIDs(ctx, g.ID)
	if err != nil {
		return nil, err
	}
	emails, err := s.userEmails(ctx, members)
	if err != nil {
		return nil, err
	}
	if resp := checkIfMatch(ifMatch, scimGroupETag(g, len(members))); resp != nil {
		return resp, nil
	}
	return scimAnswer(200, scimGroupETag(g, len(members)), scimGroupResource(g, members, emails))
}

func (s *scimServer) groupsReplace(ctx context.Context, id string, raw json.RawMessage, ifMatch string) ([]byte, error) {
	g, err := s.fetchGroup(ctx, id)
	if err != nil {
		return nil, err
	}
	if g == nil {
		return scimAnswer(404, "", scimError(404, "", "group not found"))
	}
	members, err := s.groupMemberIDs(ctx, g.ID)
	if err != nil {
		return nil, err
	}
	if resp := checkIfMatch(ifMatch, scimGroupETag(g, len(members))); resp != nil {
		return resp, nil
	}
	in, errResp, ok := parseSCIMGroupInput(raw)
	if !ok {
		return errResp, nil
	}
	if in.DisplayName == "" {
		return scimAnswer(400, "", scimError(400, "invalidValue", "displayName is required"))
	}
	if in.DisplayName != g.DisplayName {
		if errResp, err := s.setGroupDisplayName(ctx, g.ID, in.DisplayName); err != nil {
			return nil, err
		} else if errResp != nil {
			return errResp, nil
		}
		g.DisplayName = in.DisplayName
	}
	// PUT replaces the whole resource: members present (even empty)
	// means the IdP enumerated the set; absent means "leave it".
	if in.MembersSet {
		if errResp, err := s.setGroupMembers(ctx, g.ID, in.Members); err != nil {
			return nil, err
		} else if errResp != nil {
			return errResp, nil
		}
	}
	if errResp, err := s.touchGroup(ctx, g); err != nil {
		return nil, err
	} else if errResp != nil {
		return errResp, nil
	}
	members, err = s.groupMemberIDs(ctx, g.ID)
	if err != nil {
		return nil, err
	}
	emails, err := s.userEmails(ctx, members)
	if err != nil {
		return nil, err
	}
	s.runAfterGroups(ctx)
	return scimAnswer(200, scimGroupETag(g, len(members)), scimGroupResource(g, members, emails))
}

func (s *scimServer) groupsPatch(ctx context.Context, id string, raw json.RawMessage, ifMatch string) ([]byte, error) {
	g, err := s.fetchGroup(ctx, id)
	if err != nil {
		return nil, err
	}
	if g == nil {
		return scimAnswer(404, "", scimError(404, "", "group not found"))
	}
	members, err := s.groupMemberIDs(ctx, g.ID)
	if err != nil {
		return nil, err
	}
	if resp := checkIfMatch(ifMatch, scimGroupETag(g, len(members))); resp != nil {
		return resp, nil
	}
	ops, errResp, ok := parseSCIMPatch(raw)
	if !ok {
		return errResp, nil
	}
	have := map[string]bool{}
	for _, m := range members {
		have[m] = true
	}
	touched := false
	for _, op := range ops {
		switch strings.ToLower(op.Op) {
		case "add", "remove", "replace":
		default:
			return scimAnswer(400, "", scimError(400, "invalidValue", fmt.Sprintf("unsupported patch op %q", op.Op)))
		}
		path := strings.TrimSpace(op.Path)
		lower := strings.ToLower(path)
		if lower != "members" && !strings.HasPrefix(lower, "members[") {
			return scimAnswer(400, "", scimError(400, "invalidValue", fmt.Sprintf("unsupported group patch path %q: only members is supported", op.Path)))
		}
		target := memberPathValue(path)
		vals, errResp := patchMemberValues(op)
		if errResp != nil {
			return errResp, nil
		}
		switch strings.ToLower(op.Op) {
		case "add":
			for _, v := range vals {
				if !have[v] {
					have[v] = true
					touched = true
				}
			}
		case "remove":
			if target != "" {
				if have[target] {
					delete(have, target)
					touched = true
				}
				continue
			}
			if len(vals) == 0 {
				// remove members (no filter, no values): clear the set.
				if len(have) > 0 {
					have = map[string]bool{}
					touched = true
				}
				continue
			}
			for _, v := range vals {
				if have[v] {
					delete(have, v)
					touched = true
				}
			}
		case "replace":
			if target != "" {
				return scimAnswer(400, "", scimError(400, "invalidValue", "replace with a member filter is not supported: replace the members list"))
			}
			nh := map[string]bool{}
			for _, v := range vals {
				nh[v] = true
			}
			have = nh
			touched = true
		}
	}
	if touched {
		next := make([]string, 0, len(have))
		for id := range have {
			next = append(next, id)
		}
		if errResp, err := s.setGroupMembers(ctx, g.ID, next); err != nil {
			return nil, err
		} else if errResp != nil {
			return errResp, nil
		}
		if errResp, err := s.touchGroup(ctx, g); err != nil {
			return nil, err
		} else if errResp != nil {
			return errResp, nil
		}
	}
	members, err = s.groupMemberIDs(ctx, g.ID)
	if err != nil {
		return nil, err
	}
	emails, err := s.userEmails(ctx, members)
	if err != nil {
		return nil, err
	}
	s.runAfterGroups(ctx)
	return scimAnswer(200, scimGroupETag(g, len(members)), scimGroupResource(g, members, emails))
}

// memberPathValue extracts the value from a `members[value eq "x"]`
// path, or "" when the path names the whole list.
func memberPathValue(path string) string {
	m := memberPathRE.FindStringSubmatch(strings.TrimSpace(path))
	if m == nil {
		return ""
	}
	unquoted, err := strconv.Unquote(`"` + m[1] + `"`)
	if err != nil {
		return ""
	}
	return unquoted
}

var memberPathRE = regexp.MustCompile(`(?i)^members\[\s*value\s+eq\s+"((?:[^"\\]|\\.)*)"\s*\]$`)

func patchMemberValues(op scimPatchOp) ([]string, []byte) {
	if len(op.Value) == 0 {
		return nil, nil
	}
	var list []struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(op.Value, &list); err != nil {
		var single struct {
			Value string `json:"value"`
		}
		if serr := json.Unmarshal(op.Value, &single); serr != nil || strings.TrimSpace(single.Value) == "" {
			resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", "member values must be [{value}]"))
			return nil, resp
		}
		list = []struct {
			Value string `json:"value"`
		}{single}
	}
	var out []string
	for _, m := range list {
		if strings.TrimSpace(m.Value) != "" {
			out = append(out, strings.TrimSpace(m.Value))
		}
	}
	return out, nil
}

func (s *scimServer) groupsDelete(ctx context.Context, id string, ifMatch string) ([]byte, error) {
	g, err := s.fetchGroup(ctx, id)
	if err != nil {
		return nil, err
	}
	if g == nil {
		return scimAnswer(404, "", scimError(404, "", "group not found"))
	}
	members, err := s.groupMemberIDs(ctx, g.ID)
	if err != nil {
		return nil, err
	}
	if resp := checkIfMatch(ifMatch, scimGroupETag(g, len(members))); resp != nil {
		return resp, nil
	}
	var doomed struct {
		AuthExternalGroupMembers []scimGroupMemberRow `json:"authExternalGroupMembers"`
	}
	if err := s.query(ctx,
		`query($groupID: UUID!) { authExternalGroupMembers(filter: { externalGroupId: { _eq: $groupID } }, limit: 10000) { id } }`,
		map[string]any{"groupID": g.ID}, &doomed); err != nil {
		return nil, err
	}
	for _, m := range doomed.AuthExternalGroupMembers {
		var gone map[string]any
		if derr := s.mutate(ctx,
			`mutation($id: ID!) { deleteAuthExternalGroupMembers(id: $id) }`,
			map[string]any{"id": m.ID}, &gone); derr != nil {
			return nil, derr
		}
	}
	var gone map[string]any
	if derr := s.mutate(ctx,
		`mutation($id: ID!) { deleteAuthExternalGroups(id: $id) }`,
		map[string]any{"id": g.ID}, &gone); derr != nil {
		return nil, derr
	}
	s.runAfterGroups(ctx)
	return scimAnswer(204, "", map[string]any{})
}

// setGroupDisplayName renames the discovery row. The external_id never
// moves: it is the IdP-side key, not the label.
func (s *scimServer) setGroupDisplayName(ctx context.Context, id, name string) ([]byte, error) {
	var updated struct {
		UpdateAuthExternalGroups *scimGroupRow `json:"updateAuthExternalGroups"`
	}
	if err := s.mutate(ctx,
		`mutation($id: ID!, $in: AuthExternalGroupsUpdateInput!) { updateAuthExternalGroups(id: $id, input: $in) { id } }`,
		map[string]any{"id": id, "in": map[string]any{"displayName": name}}, &updated); err != nil {
		return nil, err
	}
	return nil, nil
}

// setGroupMembers converges the discovery membership to exactly want:
// missing member rows are created (conflict = success), surplus rows
// are deleted. Every value must be a Users id of a row that exists;
// unknown ids are a 400 naming the value, never a dangling pointer.
func (s *scimServer) setGroupMembers(ctx context.Context, groupID string, want []string) ([]byte, error) {
	wantSet := map[string]bool{}
	for _, id := range want {
		wantSet[id] = true
	}
	if len(wantSet) > 0 {
		ids := make([]string, 0, len(wantSet))
		for id := range wantSet {
			ids = append(ids, id)
		}
		var out struct {
			Users []struct {
				ID string `json:"id"`
			} `json:"users"`
		}
		if err := s.query(ctx,
			`query($ids: [UUID!]!) { users(filter: { id: { _in: $ids } }, limit: 10000) { id } }`,
			map[string]any{"ids": ids}, &out); err != nil {
			return nil, err
		}
		known := map[string]bool{}
		for _, u := range out.Users {
			known[u.ID] = true
		}
		for id := range wantSet {
			if !known[id] {
				resp, _ := scimAnswer(400, "", scimError(400, "invalidValue", fmt.Sprintf("member %q is not a known user", id)))
				return resp, nil
			}
		}
	}
	var have struct {
		AuthExternalGroupMembers []scimGroupMemberRow `json:"authExternalGroupMembers"`
	}
	if err := s.query(ctx,
		`query($groupID: UUID!) { authExternalGroupMembers(filter: { externalGroupId: { _eq: $groupID } }, limit: 10000) { id externalGroupId userId } }`,
		map[string]any{"groupID": groupID}, &have); err != nil {
		return nil, err
	}
	for _, m := range have.AuthExternalGroupMembers {
		if wantSet[m.UserID] {
			delete(wantSet, m.UserID)
			continue
		}
		var gone map[string]any
		if derr := s.mutate(ctx,
			`mutation($id: ID!) { deleteAuthExternalGroupMembers(id: $id) }`,
			map[string]any{"id": m.ID}, &gone); derr != nil {
			return nil, derr
		}
	}
	for id := range wantSet {
		var made map[string]any
		if merr := s.mutate(ctx,
			`mutation($groupID: UUID!, $userID: UUID!, $connection: String!) { createAuthExternalGroupMembers(input: { externalGroupId: $groupID, userId: $userID, connection: $connection }) { id } }`,
			map[string]any{"groupID": groupID, "userID": id, "connection": s.connection}, &made); merr != nil && !isConflict(merr) {
			return nil, merr
		}
	}
	return nil, nil
}

// touchGroup refreshes the discovery row's counters after a change that
// stuck: member_count and last_seen_at.
func (s *scimServer) touchGroup(ctx context.Context, g *scimGroupRow) ([]byte, error) {
	members, err := s.groupMemberIDs(ctx, g.ID)
	if err != nil {
		return nil, err
	}
	var updated struct {
		UpdateAuthExternalGroups *scimGroupRow `json:"updateAuthExternalGroups"`
	}
	if err := s.mutate(ctx,
		`mutation($id: ID!, $in: AuthExternalGroupsUpdateInput!) { updateAuthExternalGroups(id: $id, input: $in) { id } }`,
		map[string]any{"id": g.ID, "in": map[string]any{
			"memberCount": len(members),
			"lastSeenAt":  time.Now().UTC().Format(time.RFC3339),
		}}, &updated); err != nil {
		return nil, err
	}
	return nil, nil
}

func (s *scimServer) runAfterGroups(ctx context.Context) {
	if s.afterGroups != nil {
		s.afterGroups(ctx, s.connection)
	}
}
