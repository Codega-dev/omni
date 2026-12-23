package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/gqlerrors"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/mcp"
	"example.com/omni/internal/pluginproto"
)

func TestIsMutation(t *testing.T) {
	cases := []struct {
		doc  string
		want bool
	}{
		{`{ users { id } }`, false},
		{`query Q { users { id } }`, false},
		{`mutation { createUser(input: {}) { id } }`, true},
		{`mutation M($x: Int) { a }`, true},
		{`query A { a } mutation B { b }`, true},
		{`subscription { s }`, false},
		{`this is not graphql {{`, false},
		{``, false},
	}
	for _, c := range cases {
		if got := isMutation(c.doc); got != c.want {
			t.Errorf("isMutation(%q) = %v, want %v", c.doc, got, c.want)
		}
	}
}

// mcpCtx is a tool-call context: the POST /mcp request (bearer included),
// the session's client name.
func mcpCtx(client string) context.Context {
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("Authorization", "Bearer user-key")
	r.RemoteAddr = "203.0.113.9:1234"
	ctx := context.WithValue(context.Background(), mcpRequestKey{}, r)
	return mcp.WithClientName(ctx, client)
}

func toolByName(t *testing.T, tools *mcpTools, name string) mcp.Tool {
	t.Helper()
	for _, tl := range tools.list() {
		if tl.Name == name {
			return tl
		}
	}
	t.Fatalf("no tool %q", name)
	return mcp.Tool{}
}

func call(t *testing.T, tools *mcpTools, ctx context.Context, name, args string) (string, error) {
	t.Helper()
	return toolByName(t, tools, name).Call(ctx, json.RawMessage(args))
}

func TestMCPToolSet(t *testing.T) {
	var names []string
	for _, tl := range (&mcpTools{}).list() {
		names = append(names, tl.Name)
	}
	want := "schema_get schema_plan schema_apply query mutate schema_guide app_upload app_publish"
	if got := strings.Join(names, " "); got != want {
		t.Fatalf("tools = %q, want %q", got, want)
	}
}

func TestMCPSchemaGetReturnsMarkers(t *testing.T) {
	tools := &mcpTools{readDSL: func(ctx context.Context, frag string) (string, *schemaFailure) {
		if frag != "" {
			return "table acme_X {}", nil
		}
		return "# --- fragment: core ---\ntable A {}\n# --- fragment: acme ---\ntable acme_X {}\n", nil
	}}
	out, err := call(t, tools, mcpCtx(""), "schema_get", `{}`)
	if err != nil || !strings.Contains(out, "# --- fragment: acme ---") {
		t.Fatalf("merged = %q, %v", out, err)
	}
	out, _ = call(t, tools, mcpCtx(""), "schema_get", `{"fragment":"acme"}`)
	if out != "table acme_X {}" {
		t.Fatalf("fragment = %q", out)
	}
}

func TestMCPSchemaPlanGroupFragmentDestructive(t *testing.T) {
	ss := withGroupFragments(groupTestServer(auth.User{ID: "u-alice"}, map[string]bool{"system.acme": true}, "role-acme"), "acme:G")
	var gotCaller schemaCaller
	var gotReq schemaRequest
	tools := &mcpTools{schema: ss, plan: func(ctx context.Context, c schemaCaller, r schemaRequest) (schemaResponse, *schemaFailure) {
		gotCaller, gotReq = c, r
		return schemaResponse{Destructive: true}, nil
	}}
	out, err := call(t, tools, mcpCtx(""), "schema_plan", `{"fragment":"acme","dsl":"table acme_X { id uuid pk }"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"destructive": true`) {
		t.Errorf("plan = %s", out)
	}
	if gotCaller.userID != "u-alice" || gotReq.Fragment != "acme" || gotReq.AllowDestructive {
		t.Errorf("caller %+v req %+v", gotCaller, gotReq)
	}
}

func TestMCPSchemaApplyWithoutGrantIsGateError(t *testing.T) {
	ss := withGroupFragments(groupTestServer(auth.User{ID: "u-bob"}, map[string]bool{}, ""), "acme:G")
	tools := &mcpTools{schema: ss, apply: func(context.Context, schemaCaller, schemaRequest, string) (schemaResponse, applyRecord, *schemaFailure) {
		t.Fatal("apply ran without a grant")
		return schemaResponse{}, applyRecord{}, nil
	}}
	_, err := call(t, tools, mcpCtx(""), "schema_apply", `{"fragment":"acme","dsl":"table acme_X { id uuid pk }"}`)
	if err == nil || err.Error() != "no grant reaching the group" {
		t.Fatalf("err = %v, want the gate's message", err)
	}
}

func TestMCPSchemaApplyAuditsWithMCPSource(t *testing.T) {
	ss := withGroupFragments(groupTestServer(auth.User{ID: "u-alice"}, map[string]bool{"system.acme": true}, "r"), "acme:G")
	var ev adminAuditEvent
	tools := &mcpTools{schema: ss,
		apply: func(context.Context, schemaCaller, schemaRequest, string) (schemaResponse, applyRecord, *schemaFailure) {
			return schemaResponse{}, applyRecord{Message: "applied 1 steps", ActorID: "u-alice"}, nil
		},
		audit: func(_ context.Context, e adminAuditEvent) { ev = e },
	}
	if _, err := call(t, tools, mcpCtx("claude-code"), "schema_apply", `{"fragment":"acme","dsl":"table acme_X { id uuid pk }","allowDestructive":true}`); err != nil {
		t.Fatal(err)
	}
	if ev.Source != "mcp" || !strings.Contains(ev.Message, "client: claude-code") {
		t.Errorf("audit event = %+v", ev)
	}
}

func TestMCPQueryRefusesMutation(t *testing.T) {
	tools := &mcpTools{exec: func(context.Context, string, map[string]any) *graphql.Result {
		t.Fatal("executor ran a mutation under query")
		return nil
	}}
	_, err := call(t, tools, mcpCtx(""), "query", `{"query":"mutation { a }"}`)
	if err == nil || !strings.Contains(err.Error(), "use mutate") {
		t.Fatalf("err = %v", err)
	}
}

func TestMCPMutateStampsAuditProvenance(t *testing.T) {
	var ip, src, msg string
	tools := &mcpTools{exec: func(ctx context.Context, q string, v map[string]any) *graphql.Result {
		ip, src, msg = engine.AuditProvenance(ctx)
		return &graphql.Result{Data: map[string]any{"createX": map[string]any{"id": "1"}}}
	}}
	out, err := call(t, tools, mcpCtx("claude-code"), "mutate", `{"query":"mutation { createX { id } }","variables":{"a":1}}`)
	if err != nil || !strings.Contains(out, `"createX"`) {
		t.Fatalf("out %q err %v", out, err)
	}
	if src != "mcp" || msg != "client: claude-code" || ip != "203.0.113.9:1234" {
		t.Errorf("provenance ip=%q source=%q message=%q", ip, src, msg)
	}
	// query uses the same stamp for reads.
	if _, err := call(t, tools, mcpCtx(""), "query", `{"query":"{ x }"}`); err != nil || src != "mcp" || msg != "" {
		t.Errorf("query: err %v source %q message %q", err, src, msg)
	}
}

func TestMCPGraphQLErrorIsToolError(t *testing.T) {
	tools := &mcpTools{exec: func(context.Context, string, map[string]any) *graphql.Result {
		return &graphql.Result{Errors: gqlerrors.FormattedErrors{{Message: "boom"}}}
	}}
	_, err := call(t, tools, mcpCtx(""), "query", `{"query":"{ x }"}`)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
}

func TestMCPLongResultIsCut(t *testing.T) {
	tools := &mcpTools{limit: 100, readDSL: func(context.Context, string) (string, *schemaFailure) {
		return strings.Repeat("é", 500), nil
	}}
	out, err := call(t, tools, mcpCtx(""), "schema_get", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "[truncated at 100 bytes of 1000") || !strings.Contains(out, "limit/offset") {
		t.Errorf("suffix missing: %q", out[len(out)-120:])
	}
	if !utf8.ValidString(out) {
		t.Error("cut split a rune")
	}
	if i := strings.Index(out, "\n[truncated"); i > 100 {
		t.Errorf("cut at %d, want <= 100", i)
	}
}

func TestMCPServerConfigLimit(t *testing.T) {
	if got := serverConfigFrom(map[string]string{}).MCPResultLimit; got != 262144 {
		t.Errorf("default = %d", got)
	}
	if got := serverConfigFrom(map[string]string{"MCP_RESULT_LIMIT": "1000"}).MCPResultLimit; got != 1000 {
		t.Errorf("ini = %d", got)
	}
	if got := serverConfigFrom(map[string]string{"MCP_RESULT_LIMIT": "x"}).MCPResultLimit; got != 262144 {
		t.Errorf("garbage = %d", got)
	}
}

// fakePlugins is a plugin side with one open tool, one gated tool and an
// auth.* tool; allow decides who may invoke what.
func fakePlugins(allow func(resource string) bool, call func(handler string, body []byte) ([]byte, error)) *mcpPlugins {
	obj := json.RawMessage(`{"type":"object"}`)
	return &mcpPlugins{
		tools: func() []pluginproto.ToolSpec {
			return []pluginproto.ToolSpec{
				{Name: "search.query", Description: "search", InputSchema: obj, ReadOnly: true},
				{Name: "gpu.run", Description: "gated", InputSchema: obj},
				{Name: "auth.resolve", Description: "server only", InputSchema: obj},
			}
		},
		authorize: func(_ context.Context, _, res string) error {
			if allow(res) {
				return nil
			}
			return errors.New("denied")
		},
		call: func(ctx context.Context, handler string, body []byte) ([]byte, error) {
			if !allow("handler:" + handler) {
				return nil, engine.ErrNotAuthorized
			}
			return call(handler, body)
		},
		budget:     func(string) time.Duration { return 30 * time.Second },
		serverOnly: []string{"auth."},
	}
}

func pluginToolNames(tools *mcpTools, ctx context.Context) []string {
	var names []string
	for _, tl := range tools.pluginTools(ctx) {
		names = append(names, tl.Name)
	}
	return names
}

func TestMCPPluginToolsListedByGrant(t *testing.T) {
	echo := func(string, []byte) ([]byte, error) { return nil, nil }
	tools := &mcpTools{plugins: fakePlugins(func(r string) bool { return r == "handler:search.query" }, echo)}
	got := strings.Join(pluginToolNames(tools, mcpCtx("c")), ",")
	if got != "search_query" {
		t.Errorf("restricted caller lists %q, want search_query", got)
	}
	tools = &mcpTools{plugins: fakePlugins(func(string) bool { return true }, echo)}
	got = strings.Join(pluginToolNames(tools, mcpCtx("c")), ",")
	if got != "gpu_run,search_query" {
		t.Errorf("admitted caller lists %q (auth.* must never list)", got)
	}
}

func TestMCPPluginToolCallThroughEndpoint(t *testing.T) {
	var gotBody string
	call := func(h string, body []byte) ([]byte, error) {
		gotBody = string(body)
		switch h {
		case "gpu.run":
			return nil, &engine.PluginRPCError{Code: "NOT_ALLOWED", Message: "nope"}
		case "search.query":
			return []byte(`{"hits":[1]}`), nil
		}
		return nil, engine.ErrNoHandler
	}
	tools := &mcpTools{guide: mcpGuide, plugins: fakePlugins(func(r string) bool { return r != "handler:gpu.run" && r != "handler:auth.resolve" }, call)}
	h := mcpHandler(mcpServer(tools, nil))
	rpc := func(body string) map[string]any {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body)))
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	result := func(out map[string]any) (string, bool) {
		res, ok := out["result"].(map[string]any)
		if !ok {
			t.Fatalf("no result: %v", out)
		}
		isErr, _ := res["isError"].(bool)
		return res["content"].([]any)[0].(map[string]any)["text"].(string), isErr
	}
	list := rpc(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)["result"].(map[string]any)["tools"].([]any)
	for _, x := range list {
		if n := x.(map[string]any)["name"].(string); n == "gpu_run" || n == "auth_resolve" {
			t.Errorf("tools/list shows %s to an unadmitted caller", n)
		}
	}
	text, isErr := result(rpc(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"search_query","arguments":{"q":"x"}}}`))
	if isErr || text != `{"hits":[1]}` || gotBody != `{"q":"x"}` {
		t.Errorf("search call = %q isError=%v body=%q", text, isErr, gotBody)
	}
	// Unlisted for this caller, called anyway: isError, not a result.
	text, isErr = result(rpc(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"gpu_run","arguments":{}}}`))
	if !isErr || !strings.Contains(text, "not authorized") {
		t.Errorf("unauthorized call = %q isError=%v", text, isErr)
	}
	// auth.* is never callable.
	out := rpc(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"auth_resolve","arguments":{}}}`)
	if out["error"] == nil {
		if _, isErr = result(out); !isErr {
			t.Error("auth_resolve was callable")
		}
	}
}

// A text tool's result arrives as one JSON string (plugin.resultJSON); the
// model must see the text itself, not a quoted, escaped JSON literal. JSON
// results pass through as written.
func TestMCPPluginTextToolResultIsUnwrapped(t *testing.T) {
	cases := []struct{ out, want string }{
		{`"Found 2 hits.\nRead more with search_read."`, "Found 2 hits.\nRead more with search_read."},
		{`{"hits":[1]}`, `{"hits":[1]}`},
		{`null`, `null`},
	}
	for _, c := range cases {
		call := func(string, []byte) ([]byte, error) { return []byte(c.out), nil }
		tools := &mcpTools{plugins: fakePlugins(func(string) bool { return true }, call)}
		got, err := tools.callPlugin(mcpCtx("c"), "search.query", json.RawMessage(`{}`))
		if err != nil {
			t.Fatalf("callPlugin(%s): %v", c.out, err)
		}
		if got != c.want {
			t.Errorf("callPlugin(%s) = %q, want %q", c.out, got, c.want)
		}
	}
}

func TestMCPPluginCallErrorShapes(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&engine.PluginRPCError{Code: "NOT_ALLOWED", Message: "nope"}, `{"code":"NOT_ALLOWED","message":"nope"}`},
		{engine.ErrNoHandler, "plugin not attached"},
		{context.DeadlineExceeded, "plugin handler timed out after 30s"},
	}
	for _, c := range cases {
		tools := &mcpTools{plugins: fakePlugins(func(string) bool { return true }, func(string, []byte) ([]byte, error) { return nil, c.err })}
		_, err := tools.callPlugin(mcpCtx("c"), "search.query", nil)
		if err == nil || err.Error() != c.want {
			t.Errorf("%v -> %v, want %q", c.err, err, c.want)
		}
	}
}

// tools/list advertises annotations.readOnlyHint on the read-only engine
// tools and on read-only plugin tools, and on nothing else.
func TestMCPToolsListReadOnlyHints(t *testing.T) {
	tools := &mcpTools{guide: mcpGuide, plugins: fakePlugins(func(string) bool { return true }, func(string, []byte) ([]byte, error) { return []byte(`{}`), nil })}
	h := mcpHandler(mcpServer(tools, nil))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	byName := map[string]map[string]any{}
	for _, x := range out["result"].(map[string]any)["tools"].([]any) {
		m := x.(map[string]any)
		byName[m["name"].(string)] = m
	}
	readOnly := func(name string) bool {
		ann, _ := byName[name]["annotations"].(map[string]any)
		hint, _ := ann["readOnlyHint"].(bool)
		return hint
	}
	for _, name := range []string{"schema_get", "schema_plan", "query", "schema_guide", "search_query"} {
		if _, ok := byName[name]; !ok {
			t.Errorf("tools/list lacks %s", name)
		} else if !readOnly(name) {
			t.Errorf("%s lacks annotations.readOnlyHint", name)
		}
	}
	for _, name := range []string{"mutate", "schema_apply", "gpu_run"} {
		if _, ok := byName[name]; !ok {
			t.Errorf("tools/list lacks %s", name)
		} else if readOnly(name) {
			t.Errorf("%s must not carry readOnlyHint", name)
		}
	}
}

// tools/list names each tool's owner: omni for its own tools, the
// identity's resolved plugin name for a plugin tool (even one named
// mci.x), and no _meta when the identity or resolved name is unknown.
func TestMCPToolsListOwnerMeta(t *testing.T) {
	specs := []engine.ListedTool{
		{ToolSpec: pluginproto.ToolSpec{Name: "search.query", Description: "search"}, Identity: "id-search"},
		{ToolSpec: pluginproto.ToolSpec{Name: "mci.x", Description: "mci"}, Identity: "id-other"},
		{ToolSpec: pluginproto.ToolSpec{Name: "unknown.y", Description: "unknown"}, Identity: "id-unknown"},
		{ToolSpec: pluginproto.ToolSpec{Name: "shadow.z", Description: "omni plugin"}, Identity: "id-omni"},
	}
	tools := &mcpTools{guide: mcpGuide, plugins: &mcpPlugins{
		listed: func() []engine.ListedTool { return specs },
		owner: func(_ context.Context, id string) string {
			return map[string]string{"id-search": "search", "id-other": "other", "id-omni": "omni"}[id]
		},
		authorize: func(context.Context, string, string) error { return nil },
	}}
	h := mcpHandler(mcpServer(tools, nil))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	byName := map[string]map[string]any{}
	for _, x := range out["result"].(map[string]any)["tools"].([]any) {
		m := x.(map[string]any)
		byName[m["name"].(string)] = m
	}
	ownerOf := func(name string) (string, bool) {
		meta, ok := byName[name]["_meta"].(map[string]any)
		if !ok {
			return "", false
		}
		v, ok := meta["omni/owner"].(string)
		return v, ok
	}
	for _, name := range []string{"schema_get", "schema_plan", "schema_apply", "query", "mutate", "schema_guide", "app_upload", "app_publish"} {
		if got, ok := ownerOf(name); !ok || got != "omni" {
			t.Errorf("%s owner = %q (ok=%v), want omni", name, got, ok)
		}
	}
	for name, want := range map[string]string{"search_query": "search", "mci_x": "other"} {
		if got, ok := ownerOf(name); !ok || got != want {
			t.Errorf("%s owner = %q (ok=%v), want %q", name, got, ok, want)
		}
	}
	for _, name := range []string{"unknown_y", "shadow_z"} {
		if meta, ok := byName[name]["_meta"]; ok {
			t.Errorf("%s carries _meta = %v, want none", name, meta)
		}
	}
}
