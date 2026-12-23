package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/language/ast"
	"github.com/graphql-go/graphql/language/parser"
	"github.com/graphql-go/graphql/language/source"
	"github.com/jackc/pgx/v5"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/mcp"
	"example.com/omni/internal/pluginproto"
)

// mcpRequestKey carries the POST /mcp request in the context of a tool call,
// so the schema tools reach the same bearer-token gate the HTTP routes use.
type mcpRequestKey struct{}

func mcpRequest(ctx context.Context) *http.Request {
	if r, ok := ctx.Value(mcpRequestKey{}).(*http.Request); ok {
		return r
	}
	return &http.Request{Header: http.Header{}}
}

// mcpTools is the fixed set of omni's MCP tools, each a thin call into code
// that already serves the same operation over HTTP or GraphQL. The function
// fields are the seams: main wires the live ones, tests wire fakes.
type mcpTools struct {
	// schema is nil when the schema routes are disabled; the schema tools
	// then refuse rather than vanish, so the tool list is always the same.
	schema  *schemaServer
	readDSL func(ctx context.Context, fragment string) (string, *schemaFailure)
	plan    func(ctx context.Context, caller schemaCaller, req schemaRequest) (schemaResponse, *schemaFailure)
	apply   func(ctx context.Context, caller schemaCaller, req schemaRequest, remoteAddr string) (schemaResponse, applyRecord, *schemaFailure)
	audit   func(ctx context.Context, e adminAuditEvent)
	exec    func(ctx context.Context, query string, vars map[string]any) *graphql.Result
	guide   func(ctx context.Context, page string) (string, error)
	// plugins relays plugin-advertised tools; nil means none.
	plugins *mcpPlugins
	// limit cuts a result at this many bytes (MCP_RESULT_LIMIT).
	limit int
	// publisher is the appPublisher the route also uses; nil (a test) makes
	// the app tools refuse with "web app publishing is not available".
	publisher *appPublisher
}

// mcpSource is the audit source of every row written under a tool call.
const mcpSource = "mcp"

// mcpOwner is the owner reported for omni's own tools.
const mcpOwner = "omni"

// mcpClientNote is the audit message naming the MCP client, "" when unknown.
func mcpClientNote(ctx context.Context) string {
	if c := mcp.ClientName(ctx); c != "" {
		return "client: " + c
	}
	return ""
}

// isMutation reports whether the GraphQL document declares a mutation
// operation. A document that does not parse declares nothing: the executor
// reports its syntax error, and it cannot have written anything.
func isMutation(doc string) bool {
	d, err := parser.Parse(parser.ParseParams{Source: source.NewSource(&source.Source{Body: []byte(doc), Name: "mcp"})})
	if err != nil {
		return false
	}
	for _, def := range d.Definitions {
		if op, ok := def.(*ast.OperationDefinition); ok && op.Operation == ast.OperationTypeMutation {
			return true
		}
	}
	return false
}

// clip cuts text at the result limit (on a rune boundary) and appends a line
// saying so and pointing at pagination.
func (t *mcpTools) clip(text string) string {
	if t.limit <= 0 || len(text) <= t.limit {
		return text
	}
	cut := t.limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + fmt.Sprintf("\n[truncated at %d bytes of %d: narrow the request, or page with limit/offset]", t.limit, len(text))
}

func (t *mcpTools) tool(name, desc string, readOnly bool, schema string, fn func(ctx context.Context, args json.RawMessage) (string, error)) mcp.Tool {
	return mcp.Tool{
		Name: name, Description: desc, InputSchema: json.RawMessage(schema), ReadOnly: readOnly, Owner: mcpOwner,
		Call: func(ctx context.Context, args json.RawMessage) (string, error) {
			out, err := fn(ctx, args)
			if err != nil {
				return "", err
			}
			return t.clip(out), nil
		},
	}
}

// list returns the eight tools in a stable order.
func (t *mcpTools) list() []mcp.Tool {
	return []mcp.Tool{
		t.tool("schema_get", "Read the schema DSL: the merged text with fragment markers, or one fragment's text.", true,
			`{"type":"object","properties":{"fragment":{"type":"string","description":"fragment name; omit for the merged schema"}}}`, t.schemaGet),
		t.tool("schema_plan", "Dry-run a fragment's DSL: the diff steps and whether any is destructive. Nothing is applied.", true,
			schemaArgsSchema, t.schemaPlan),
		t.tool("schema_apply", "Apply a fragment's DSL (replacing that fragment) and hot-reload the schema. Always schema_plan first. Destructive changes are refused unless backup-covered.", false,
			schemaArgsSchema, t.schemaApply),
		t.tool("query", "Run a read-only GraphQL document as the calling user. Mutations are refused; use mutate.", true,
			gqlArgsSchema, t.query),
		t.tool("mutate", "Run a GraphQL document, mutations allowed, as the calling user. Permissions, scoping, validation and events apply as always.", false,
			gqlArgsSchema, t.mutate),
		t.tool("schema_guide", "The reference pages (the same text served as omni://docs/<page> resources).", true,
			`{"type":"object","properties":{"page":{"type":"string","description":"schema-dsl (default), queries-and-filtering, mutations, user-tables, saved-views, ticket-recipes, tables (one line per table) or table:<Name> (one table's fields and examples)"}}}`, t.schemaGuide),
		t.tool("app_upload", "Create a web app version and request an upload address per file. Next: PUT each file's bytes to its url with the listed headers, then call app_publish with the version_id. The reply is never cut: a reply over the result limit is an error.", false,
			`{"type":"object","properties":{"group":{"type":"string","description":"group handle; omitted or empty means the main app (the root group)"},"label":{"type":"string","description":"stored on the version"},"files":{"type":"array","minItems":1,"items":{"type":"object","properties":{"path":{"type":"string","description":"path inside the app, forward slashes; one must be index.html"},"size_bytes":{"type":"integer","minimum":0},"mime_type":{"type":"string","description":"chosen by extension when omitted"}},"required":["path","size_bytes"]}}},"required":["files"]}`, t.appUpload),
		t.tool("app_publish", "Confirm every uploaded file of a version and make it the live app. Call it after the PUTs of app_upload. Returns version_id, group_id and url.", false,
			`{"type":"object","properties":{"version_id":{"type":"string"}},"required":["version_id"]}`, t.appPublish),
	}
}

const schemaArgsSchema = `{"type":"object","properties":{"fragment":{"type":"string","description":"the fragment to replace; a group's fragment is named for its handle"},"dsl":{"type":"string","description":"the fragment's full DSL text"}},"required":["fragment","dsl"]}`

const gqlArgsSchema = `{"type":"object","properties":{"query":{"type":"string","description":"a GraphQL document"},"variables":{"type":"object"}},"required":["query"]}`

func (t *mcpTools) schemaGet(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Fragment string `json:"fragment"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	if t.readDSL == nil {
		return "", errors.New("schema endpoints are not available")
	}
	dsl, fail := t.readDSL(ctx, a.Fragment)
	if fail != nil {
		return "", fail.err
	}
	return dsl, nil
}

// schemaCall decodes and authorizes a plan/apply request exactly as the HTTP
// routes do. allowDestructive is not an argument: it stays operator-only on
// the HTTP route.
func (t *mcpTools) schemaCall(ctx context.Context, raw json.RawMessage) (schemaRequest, schemaCaller, error) {
	var a struct {
		Fragment string `json:"fragment"`
		DSL      string `json:"dsl"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return schemaRequest{}, schemaCaller{}, err
	}
	if t.schema == nil {
		return schemaRequest{}, schemaCaller{}, errors.New("schema endpoints are not available")
	}
	if a.DSL == "" {
		return schemaRequest{}, schemaCaller{}, errors.New("dsl is required")
	}
	if a.Fragment == "" {
		return schemaRequest{}, schemaCaller{}, errors.New("fragment is required")
	}
	caller, code, msg := t.schema.authorizeSchemaRequest(ctx, mcpRequest(ctx), a.Fragment)
	if code != 0 {
		return schemaRequest{}, schemaCaller{}, errors.New(msg)
	}
	return schemaRequest{DSL: a.DSL, Fragment: a.Fragment}, caller, nil
}

func (t *mcpTools) schemaPlan(ctx context.Context, raw json.RawMessage) (string, error) {
	req, caller, err := t.schemaCall(ctx, raw)
	if err != nil {
		return "", err
	}
	res, fail := t.plan(ctx, caller, req)
	if fail != nil {
		return "", fail.err
	}
	return jsonText(res)
}

func (t *mcpTools) schemaApply(ctx context.Context, raw json.RawMessage) (string, error) {
	req, caller, err := t.schemaCall(ctx, raw)
	if err != nil {
		return "", err
	}
	addr := mcpRequest(ctx).RemoteAddr
	res, rec, fail := t.apply(ctx, caller, req, addr)
	if rec.Message != "" && t.audit != nil {
		msg := rec.Message
		if note := mcpClientNote(ctx); note != "" {
			msg += "; " + note
		}
		t.audit(ctx, adminAuditEvent{Action: "schema.apply", ResourceType: "schema", Message: msg, Source: mcpSource, RequestIP: addr, ActorID: rec.ActorID})
	}
	if fail != nil {
		return "", fail.err
	}
	return jsonText(res)
}

func (t *mcpTools) query(ctx context.Context, raw json.RawMessage) (string, error) {
	return t.run(ctx, raw, false)
}

func (t *mcpTools) mutate(ctx context.Context, raw json.RawMessage) (string, error) {
	return t.run(ctx, raw, true)
}

// run executes a document through the engine as the authenticated caller,
// with the trail stamped source = mcp and the client's name.
func (t *mcpTools) run(ctx context.Context, raw json.RawMessage, allowMutation bool) (string, error) {
	var a struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	if a.Query == "" {
		return "", errors.New("query is required")
	}
	if !allowMutation && isMutation(a.Query) {
		return "", errors.New("this document is a mutation: use mutate")
	}
	ctx = engine.WithAuditRequest(ctx, mcpRequest(ctx).RemoteAddr, mcpSource)
	ctx = engine.WithAuditMessage(ctx, mcpClientNote(ctx))
	res := t.exec(ctx, a.Query, a.Variables)
	out, err := jsonText(res)
	if err != nil {
		return "", err
	}
	if res.HasErrors() {
		return "", errors.New(out)
	}
	return out, nil
}

func (t *mcpTools) schemaGuide(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Page string `json:"page"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	if t.guide == nil {
		return "", errors.New("no guide available")
	}
	return t.guide(ctx, a.Page)
}

func decodeArgs(raw json.RawMessage, into any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

func jsonText(v any) (string, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// mcpPlugins is the seam to the plugin side: what the router advertises and
// the one relay the /plugin proxy also uses. main wires the live router and
// shim; tests wire fakes.
type mcpPlugins struct {
	// tools is the unpaired spec seam; listed carries each handler's
	// authenticated identity and supersedes it.
	tools  func() []pluginproto.ToolSpec
	listed func() []engine.ListedTool
	// owner resolves an authenticated plugin identity to its approved
	// plugin name; empty reports no owner.
	owner     func(ctx context.Context, identity string) string
	authorize func(ctx context.Context, action, resource string) error
	call      func(ctx context.Context, handler string, body []byte) ([]byte, error)
	budget    func(handler string) time.Duration
	// serverOnly are handler prefixes never listed (auth.*).
	serverOnly []string
}

// listedTools returns the advertised tools with the identity that holds
// each handler. When only the legacy spec seam is set the identity is
// unknown ("").
func (p *mcpPlugins) listedTools() []engine.ListedTool {
	if p.listed != nil {
		return p.listed()
	}
	if p.tools == nil {
		return nil
	}
	specs := p.tools()
	out := make([]engine.ListedTool, len(specs))
	for i, spec := range specs {
		out[i] = engine.ListedTool{ToolSpec: spec}
	}
	return out
}

func (p *mcpPlugins) isServerOnly(handler string) bool {
	for _, pre := range p.serverOnly {
		if strings.HasPrefix(handler, pre) {
			return true
		}
	}
	return false
}

// mcpCallKey marks a context whose request is a tools/call. A call resolves
// against every advertised plugin tool, so a caller the grant excludes gets
// the relay's "not authorized" as isError content instead of a protocol
// error; a listing shows only the tools the caller may call.
type mcpCallKey struct{}

// pluginTools returns the plugin tools for this request, after the engine
// tools. Listing filters by Authorize(invoke, handler:<name>); the call path
// does not filter, because the relay authorizes again.
func (t *mcpTools) pluginTools(ctx context.Context) []mcp.Tool {
	p := t.plugins
	if p == nil {
		return nil
	}
	specs := p.listedTools()
	if len(specs) == 0 {
		return nil
	}
	calling, _ := ctx.Value(mcpCallKey{}).(bool)
	owners := map[string]string{}
	ownerOf := func(identity string) string {
		if p.owner == nil || identity == "" {
			return ""
		}
		if name, ok := owners[identity]; ok {
			return name
		}
		name := p.owner(ctx, identity)
		owners[identity] = name
		return name
	}
	var out []mcp.Tool
	for _, spec := range specs {
		if p.isServerOnly(spec.Name) {
			continue
		}
		if !calling && p.authorize != nil && p.authorize(ctx, "invoke", "handler:"+strings.ToLower(spec.Name)) != nil {
			continue
		}
		handler := spec.Name
		owner := ownerOf(spec.Identity)
		if owner == mcpOwner {
			// A plugin that took the name "omni" is never reported as
			// omni's own tool.
			owner = ""
		}
		out = append(out, mcp.Tool{
			Name:        engine.MCPToolName(handler),
			Description: spec.Description,
			InputSchema: spec.InputSchema,
			ReadOnly:    spec.ReadOnly,
			Owner:       owner,
			Call: func(ctx context.Context, args json.RawMessage) (string, error) {
				return t.callPlugin(ctx, handler, args)
			},
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// pluginText is the MCP text for a plugin tool's result: a text tool's
// result arrives as one JSON string (the frame only carries JSON, see
// plugin.resultJSON) and is unwrapped to that text; any other JSON passes
// through as written.
func pluginText(out []byte) string {
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s
		}
	}
	return string(out)
}

// callPlugin relays one tool call: the arguments are the JSON body, the
// response bytes are the text. Failures become isError text a model can
// branch on.
func (t *mcpTools) callPlugin(ctx context.Context, handler string, args json.RawMessage) (string, error) {
	body := []byte(args)
	if len(body) == 0 || string(body) == "null" {
		body = []byte("{}")
	}
	out, err := t.plugins.call(ctx, handler, body)
	var rpcErr *engine.PluginRPCError
	switch {
	case err == nil:
		return t.clip(pluginText(out)), nil
	case errors.As(err, &rpcErr):
		b, _ := json.Marshal(map[string]string{"code": rpcErr.Code, "message": rpcErr.Message})
		return "", errors.New(string(b))
	case errors.Is(err, engine.ErrNotAuthorized):
		return "", fmt.Errorf("not authorized to invoke %s", handler)
	case errors.Is(err, engine.ErrServerOnly):
		return "", fmt.Errorf("%s is not callable", handler)
	case errors.Is(err, engine.ErrNoHandler):
		return "", errors.New("plugin not attached")
	case errors.Is(err, context.DeadlineExceeded):
		if t.plugins.budget != nil {
			return "", fmt.Errorf("plugin handler timed out after %s", t.plugins.budget(handler))
		}
		return "", errors.New("plugin handler timed out")
	}
	return "", err
}

// errAppPublishingUnavailable is what the app tools answer when no
// appPublisher is wired (a test, or a server without the publish plane).
var errAppPublishingUnavailable = errors.New("web app publishing is not available")

// appPublishingOff refuses with the route's messages when publishing is off on
// this server (OMNI_APPS_DIR empty, or no file storage), and returns the
// publisher otherwise.
func (t *mcpTools) appPublishingOff() (*appPublisher, error) {
	p := t.publisher
	if p == nil {
		return nil, errAppPublishingUnavailable
	}
	if p.appsDir == "" {
		return nil, errors.New("OMNI_APPS_DIR is not set; publishing is disabled")
	}
	if p.store == nil {
		return nil, errors.New("web app file storage is not configured")
	}
	return p, nil
}

// appMimeType is the type a file is stored under when the caller names none:
// by extension with parameters stripped, application/octet-stream otherwise
// (the choice `omni app publish` makes).
func appMimeType(rel string) string {
	mt := mime.TypeByExtension(path.Ext(rel))
	if mt == "" {
		mt = "application/octet-stream"
	}
	if i := strings.Index(mt, ";"); i >= 0 {
		mt = strings.TrimSpace(mt[:i])
	}
	return mt
}

// engineAs runs a document through the engine as the caller, with the trail
// stamped source = mcp and the client's name, and returns the result's data.
// An engine error is returned as an error carrying the first message.
func (t *mcpTools) engineAs(ctx context.Context, query string, vars map[string]any) (map[string]any, error) {
	ctx = engine.WithAuditRequest(ctx, mcpRequest(ctx).RemoteAddr, mcpSource)
	ctx = engine.WithAuditMessage(ctx, mcpClientNote(ctx))
	res := t.exec(ctx, query, vars)
	if res == nil {
		return nil, errors.New("engine unavailable")
	}
	if res.HasErrors() {
		if len(res.Errors) > 0 {
			return nil, errors.New(res.Errors[0].Message)
		}
		return nil, errors.New("engine error")
	}
	data, _ := res.Data.(map[string]any)
	return data, nil
}

// appUpload creates a web app version for a group and requests one upload
// address per file, all through the engine as the caller. Every check that
// needs no row runs first, so a refused call writes nothing.
func (t *mcpTools) appUpload(ctx context.Context, raw json.RawMessage) (string, error) {
	if _, err := t.appPublishingOff(); err != nil {
		return "", err
	}
	var a struct {
		Group string `json:"group"`
		Label string `json:"label"`
		Files []struct {
			Path      string `json:"path"`
			SizeBytes *int64 `json:"size_bytes"`
			MimeType  string `json:"mime_type"`
		} `json:"files"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	if len(a.Files) == 0 {
		return "", errors.New("files is required: name at least one file")
	}
	set := make([]appFile, len(a.Files))
	for i, f := range a.Files {
		set[i] = appFile{Path: f.Path, Confirmed: true}
	}
	if err := validateVersionFiles(set); err != nil {
		return "", err
	}
	for _, f := range a.Files {
		if f.SizeBytes == nil {
			return "", fmt.Errorf("file %q: size_bytes is required", f.Path)
		}
		if *f.SizeBytes < 0 {
			return "", fmt.Errorf("file %q: size_bytes must not be negative", f.Path)
		}
	}
	u, ok := auth.UserFromContext(ctx)
	if !ok {
		return "", errors.New("sign in required")
	}
	groupID, err := t.appGroupID(ctx, a.Group)
	if err != nil {
		return "", err
	}

	input := map[string]any{"groupId": groupID, "createdBy": u.ID}
	if a.Label != "" {
		input["label"] = a.Label
	}
	data, err := t.engineAs(ctx, `mutation($input: WebAppVersionsCreateInput!) { createWebAppVersions(input: $input) { id } }`, map[string]any{"input": input})
	if err != nil {
		return "", err
	}
	created, _ := data["createWebAppVersions"].(map[string]any)
	versionID, _ := created["id"].(string)
	if versionID == "" {
		return "", errors.New("create version returned no id")
	}

	files := make([]map[string]any, 0, len(a.Files))
	for _, f := range a.Files {
		mt := f.MimeType
		if mt == "" {
			mt = appMimeType(f.Path)
		}
		data, err := t.engineAs(ctx, `mutation($input: RequestUploadWebAppFilesInput!) { requestUploadWebAppFiles(input: $input) { id presignedURL method headers { name value } expiresAt } }`,
			map[string]any{"input": map[string]any{
				"groupId":   groupID,
				"versionId": versionID,
				"path":      f.Path,
				"filename":  path.Base(f.Path),
				"mimeType":  mt,
				"sizeBytes": *f.SizeBytes,
			}})
		if err != nil {
			return "", fmt.Errorf("file %q: %w", f.Path, err)
		}
		up, _ := data["requestUploadWebAppFiles"].(map[string]any)
		method, _ := up["method"].(string)
		if method == "" {
			method = http.MethodPut
		}
		headers := []map[string]any{}
		if hs, ok := up["headers"].([]any); ok {
			for _, h := range hs {
				if hm, ok := h.(map[string]any); ok {
					headers = append(headers, map[string]any{"name": hm["name"], "value": hm["value"]})
				}
			}
		}
		files = append(files, map[string]any{
			"path":       f.Path,
			"url":        up["presignedURL"],
			"method":     method,
			"headers":    headers,
			"expires_at": up["expiresAt"],
		})
	}

	// The reply carries presigned addresses: cut, they are broken, so an
	// oversized reply is an error and never goes through clip().
	b, err := json.Marshal(map[string]any{"version_id": versionID, "group_id": groupID, "files": files})
	if err != nil {
		return "", err
	}
	if t.limit > 0 && len(b) > t.limit {
		return "", fmt.Errorf("app_upload result for %d files is %d bytes, over the result limit of %d; the version %s is created but unpublished", len(a.Files), len(b), t.limit, versionID)
	}
	return string(b), nil
}

// appGroupID resolves the group an upload targets: the root group when the
// handle is empty, the group with that handle otherwise.
func (t *mcpTools) appGroupID(ctx context.Context, handle string) (string, error) {
	if handle == "" {
		data, err := t.engineAs(ctx, `query { groups(filter: {kind: {_eq: "system"}}) { id path } }`, nil)
		if err != nil {
			return "", err
		}
		groups, _ := data["groups"].([]any)
		for _, g := range groups {
			gm, _ := g.(map[string]any)
			if p, _ := gm["path"].(string); p != rootGroupPath {
				continue
			}
			if id, _ := gm["id"].(string); id != "" {
				return id, nil
			}
		}
		return "", errors.New("root group not found")
	}
	data, err := t.engineAs(ctx, `query($h: String!) { groups(filter: {handle: {_eq: $h}}) { id } }`, map[string]any{"h": handle})
	if err != nil {
		return "", err
	}
	groups, _ := data["groups"].([]any)
	if len(groups) > 0 {
		gm, _ := groups[0].(map[string]any)
		if id, _ := gm["id"].(string); id != "" {
			return id, nil
		}
	}
	return "", fmt.Errorf("unknown group %q", handle)
}

// appPublish confirms every unconfirmed file of the version as the caller,
// then runs the publish the route runs, with audit source mcp.
func (t *mcpTools) appPublish(ctx context.Context, raw json.RawMessage) (string, error) {
	p, err := t.appPublishingOff()
	if err != nil {
		return "", err
	}
	var a struct {
		VersionID string `json:"version_id"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	if a.VersionID == "" {
		return "", errors.New("version_id is required")
	}
	u, ok := auth.UserFromContext(ctx)
	if !ok {
		return "", errors.New("sign in required")
	}
	if _, err := p.versionGroup(ctx, a.VersionID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", errors.New("unknown version")
		}
		return "", errors.New("version lookup failed")
	}

	vid, _ := json.Marshal(a.VersionID)
	data, err := t.engineAs(ctx, `query { webAppFiles(filter: {versionId: {_eq: `+string(vid)+`}}) { id path confirmedAt } }`, nil)
	if err != nil {
		return "", err
	}
	rows, _ := data["webAppFiles"].([]any)
	for _, r := range rows {
		row, _ := r.(map[string]any)
		if row["confirmedAt"] != nil {
			continue
		}
		id, _ := row["id"].(string)
		rel, _ := row["path"].(string)
		if _, err := t.engineAs(ctx, `mutation($id: ID!) { confirmUploadWebAppFiles(id: $id) { id } }`, map[string]any{"id": id}); err != nil {
			return "", fmt.Errorf("file %q was not confirmed: %w", rel, err)
		}
	}

	versionID, groupID, url, err := p.publish(ctx, u.ID, a.VersionID, mcpRequest(ctx).RemoteAddr, mcpSource)
	if err != nil {
		var pf *appPublishFailure
		if errors.As(err, &pf) {
			return "", errors.New(pf.Message)
		}
		return "", err
	}
	return jsonText(map[string]any{"version_id": versionID, "group_id": groupID, "url": url})
}
