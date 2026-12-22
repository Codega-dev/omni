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
	// publisher is the shared appPublisher (nil disables app tools).
	publisher    *appPublisher
	appPublisher *appPublisher
	apps         *appPublisher
}

// appPublisher returns the shared publisher, whichever alias a caller set.
func (t *mcpTools) appPub() *appPublisher {
	if t == nil {
		return nil
	}
	if t.publisher != nil {
		return t.publisher
	}
	if t.appPublisher != nil {
		return t.appPublisher
	}
	return t.apps
}

// mcpSource is the audit source of every row written under a tool call.
const mcpSource = "mcp"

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
		Name: name, Description: desc, InputSchema: json.RawMessage(schema), ReadOnly: readOnly,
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
		{
			Name:        "app_upload",
			Description: "Create a web app version and mint a presigned upload address per file. PUT each file's bytes to the address it returns with the listed headers, then call app_publish with the version_id.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"group":{"type":"string","description":"group handle; empty or omitted means the main app (root group)"},"label":{"type":"string","description":"stored on the version"},"files":{"type":"array","minItems":1,"items":{"type":"object","properties":{"path":{"type":"string","description":"path inside the app with forward slashes"},"size_bytes":{"type":"integer","description":"file size in bytes"},"mime_type":{"type":"string","description":"optional MIME type; chosen by extension when omitted"}},"required":["path","size_bytes"]}}},"required":["files"]}`),
			ReadOnly:    false,
			Call: func(ctx context.Context, args json.RawMessage) (string, error) {
				return t.appUpload(ctx, args)
			},
		},
		t.tool("app_publish", "Confirm every uploaded file of a version and publish it live. Returns version_id, group_id and url.", false,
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
	tools     func() []pluginproto.ToolSpec
	authorize func(ctx context.Context, action, resource string) error
	call      func(ctx context.Context, handler string, body []byte) ([]byte, error)
	budget    func(handler string) time.Duration
	// serverOnly are handler prefixes never listed (auth.*).
	serverOnly []string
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
	if p == nil || p.tools == nil {
		return nil
	}
	calling, _ := ctx.Value(mcpCallKey{}).(bool)
	var out []mcp.Tool
	for _, spec := range p.tools() {
		if p.isServerOnly(spec.Name) {
			continue
		}
		if !calling && p.authorize != nil && p.authorize(ctx, "invoke", "handler:"+strings.ToLower(spec.Name)) != nil {
			continue
		}
		handler := spec.Name
		out = append(out, mcp.Tool{
			Name:        engine.MCPToolName(handler),
			Description: spec.Description,
			InputSchema: spec.InputSchema,
			ReadOnly:    spec.ReadOnly,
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

func mimeTypeForPath(p string) string {
	mt := mime.TypeByExtension(filepathExt(p))
	if mt == "" {
		mt = "application/octet-stream"
	}
	if i := strings.Index(mt, ";"); i >= 0 {
		mt = strings.TrimSpace(mt[:i])
	}
	return mt
}

func filepathExt(p string) string {
	// reuse path.Ext? mime expects leading dot; path.Ext returns it.
	return path.Ext(p)
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

func (t *mcpTools) appUpload(ctx context.Context, raw json.RawMessage) (string, error) {
	p := t.appPub()
	if p == nil {
		return "", errors.New("web app publishing is not available")
	}
	if p.appsDir == "" {
		return "", errors.New("OMNI_APPS_DIR is not set; publishing is disabled")
	}
	if p.store == nil {
		return "", errors.New("web app file storage is not configured")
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
		return "", errors.New("files is required")
	}

	appFiles := make([]appFile, len(a.Files))
	for i, f := range a.Files {
		appFiles[i] = appFile{Path: f.Path, Confirmed: true}
	}
	if err := validateVersionFiles(appFiles); err != nil {
		return "", err
	}
	for _, f := range a.Files {
		if f.SizeBytes == nil {
			return "", fmt.Errorf("size_bytes is required")
		}
		if *f.SizeBytes < 0 {
			return "", fmt.Errorf("size_bytes must be non-negative")
		}
	}

	u, ok := auth.UserFromContext(ctx)
	if !ok {
		return "", errors.New("sign in required")
	}

	groupID, err := t.resolveGroupID(ctx, a.Group)
	if err != nil {
		return "", err
	}

	input := map[string]any{"groupId": groupID, "createdBy": u.ID}
	if a.Label != "" {
		input["label"] = a.Label
	}
	res := t.exec(ctx, `mutation($input: WebAppVersionsCreateInput!) { createWebAppVersions(input: $input) { id } }`, map[string]any{"input": input})
	if res == nil {
		return "", errors.New("engine unavailable")
	}
	if res.HasErrors() {
		if len(res.Errors) > 0 {
			return "", errors.New(res.Errors[0].Message)
		}
		return "", errors.New("engine error")
	}
	data, _ := res.Data.(map[string]any)
	v, _ := data["createWebAppVersions"].(map[string]any)
	versionID, _ := v["id"].(string)
	if versionID == "" {
		return "", errors.New("create version returned no id")
	}

	filesResult := make([]map[string]any, 0, len(a.Files))
	for _, f := range a.Files {
		mt := f.MimeType
		if mt == "" {
			mt = mimeTypeForPath(f.Path)
		}
		size := int64(0)
		if f.SizeBytes != nil {
			size = *f.SizeBytes
		}
		filename := path.Base(f.Path)
		uploadInput := map[string]any{
			"groupId":   groupID,
			"versionId": versionID,
			"path":      f.Path,
			"filename":  filename,
			"mimeType":  mt,
			"sizeBytes": size,
		}
		ures := t.exec(ctx, `mutation($input: RequestUploadWebAppFilesInput!) { requestUploadWebAppFiles(input: $input) { id presignedURL method headers { name value } expiresAt } }`, map[string]any{"input": uploadInput})
		if ures == nil {
			return "", errors.New("engine unavailable")
		}
		if ures.HasErrors() {
			if len(ures.Errors) > 0 {
				return "", errors.New(ures.Errors[0].Message)
			}
			return "", errors.New("engine error")
		}
		udata, _ := ures.Data.(map[string]any)
		upload, _ := udata["requestUploadWebAppFiles"].(map[string]any)
		method, _ := upload["method"].(string)
		if method == "" {
			method = http.MethodPut
		}
		headers := make([]map[string]string, 0)
		if hs, ok := upload["headers"].([]interface{}); ok {
			for _, h := range hs {
				if hm, ok := h.(map[string]any); ok {
					headers = append(headers, map[string]string{"name": toString(hm["name"]), "value": toString(hm["value"])})
				}
			}
		}
		filesResult = append(filesResult, map[string]any{
			"path":       f.Path,
			"url":        upload["presignedURL"],
			"method":     method,
			"headers":    headers,
			"expires_at": upload["expiresAt"],
		})
	}

	result := map[string]any{
		"version_id": versionID,
		"group_id":   groupID,
		"files":      filesResult,
	}
	text, err := jsonText(result)
	if err != nil {
		return "", err
	}
	if t.limit > 0 && len(text) > t.limit {
		return "", fmt.Errorf("app_upload result for %d files is %d bytes, exceeding the limit of %d", len(a.Files), len(text), t.limit)
	}
	return text, nil
}

func (t *mcpTools) resolveGroupID(ctx context.Context, handle string) (string, error) {
	if handle == "" {
		res := t.exec(ctx, `query { groups(filter: {kind: {_eq: "system"}}) { id path } }`, nil)
		if res == nil {
			return "", errors.New("engine unavailable")
		}
		if res.HasErrors() {
			if len(res.Errors) > 0 {
				return "", errors.New(res.Errors[0].Message)
			}
			return "", errors.New("engine error")
		}
		data, _ := res.Data.(map[string]any)
		groups, _ := data["groups"].([]interface{})
		for _, g := range groups {
			gm, _ := g.(map[string]any)
			path, _ := gm["path"].(string)
			if path != rootGroupPath {
				continue
			}
			id, _ := gm["id"].(string)
			if id != "" {
				return id, nil
			}
		}
		return "", errors.New("root group not found")
	}
	res := t.exec(ctx, `query($h: String!) { groups(filter: {handle: {_eq: $h}}) { id } }`, map[string]any{"h": handle})
	if res == nil {
		return "", errors.New("engine unavailable")
	}
	if res.HasErrors() {
		if len(res.Errors) > 0 {
			return "", errors.New(res.Errors[0].Message)
		}
		return "", errors.New("engine error")
	}
	data, _ := res.Data.(map[string]any)
	groups, _ := data["groups"].([]interface{})
	if len(groups) == 0 {
		return "", fmt.Errorf("unknown group %q", handle)
	}
	gm, _ := groups[0].(map[string]any)
	id, _ := gm["id"].(string)
	if id == "" {
		return "", fmt.Errorf("unknown group %q", handle)
	}
	return id, nil
}

func (t *mcpTools) appPublish(ctx context.Context, raw json.RawMessage) (string, error) {
	p := t.appPub()
	if p == nil {
		return "", errors.New("web app publishing is not available")
	}
	if p.appsDir == "" {
		return "", errors.New("OMNI_APPS_DIR is not set; publishing is disabled")
	}
	if p.store == nil {
		return "", errors.New("web app file storage is not configured")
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

	// Confirm unconfirmed files.
	cres := t.exec(ctx, `query($v: ID!) { webAppFiles(filter: {versionId: {_eq: $v}, confirmedAt: {_is_null: true}}) { id path } }`, map[string]any{"v": a.VersionID})
	if cres == nil {
		return "", errors.New("engine unavailable")
	}
	if cres.HasErrors() {
		if len(cres.Errors) > 0 {
			return "", errors.New(cres.Errors[0].Message)
		}
		return "", errors.New("engine error")
	}
	cdata, _ := cres.Data.(map[string]any)
	unconfirmed, _ := cdata["webAppFiles"].([]interface{})
	for _, x := range unconfirmed {
		xm, _ := x.(map[string]any)
		id, _ := xm["id"].(string)
		path, _ := xm["path"].(string)
		cr := t.exec(ctx, `mutation($id: ID!) { confirmUploadWebAppFiles(id: $id) { id } }`, map[string]any{"id": id})
		if cr == nil {
			return "", errors.New("engine unavailable")
		}
		if cr.HasErrors() {
			if len(cr.Errors) > 0 {
				return "", fmt.Errorf("file %q: %s", path, cr.Errors[0].Message)
			}
			return "", fmt.Errorf("file %q: engine error", path)
		}
	}

	versionID, groupID, url, err := p.publish(ctx, u.ID, a.VersionID, mcpRequest(ctx).RemoteAddr, "mcp")
	if err != nil {
		if pe, ok := err.(*appPublishFailure); ok {
			return "", errors.New(pe.Message)
		}
		return "", err
	}
	result := map[string]any{
		"version_id": versionID,
		"group_id":   groupID,
		"url":        url,
	}
	return jsonText(result)
}
