package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/mcp"
	"example.com/omni/internal/schemaops"
)

func TestMCPInstructionsNameEveryTool(t *testing.T) {
	if n := len(mcpInstructions); n >= 1200 {
		t.Errorf("instructions are %d chars, want < 1200", n)
	}
	for _, tl := range (&mcpTools{}).list() {
		if !strings.Contains(mcpInstructions, tl.Name) {
			t.Errorf("instructions do not name %s", tl.Name)
		}
	}
	for _, want := range []string{"omni://docs/schema-dsl", "schema_plan before schema_apply", "<handle>_<Table>", "search_*", "omni://docs/saved-views", "table:<Name>", "ticket-recipes", "it does not write application code", "call app_upload, PUT each file to the address it returns, then call app_publish", "never embed an API key"} {
		if !strings.Contains(mcpInstructions, want) {
			t.Errorf("instructions lack %q", want)
		}
	}
}

func TestMCPResourcesMatchGuide(t *testing.T) {
	res := mcpResources()
	if len(res) != 6 {
		t.Fatalf("%d resources, want 6", len(res))
	}
	if res[0].URI != "omni://docs/schema-dsl" || res[0].MIMEType != "text/markdown" {
		t.Errorf("first resource = %+v", res[0])
	}
	for _, r := range res {
		if r.Text == "" {
			t.Errorf("%s is empty", r.URI)
		}
		page := strings.TrimPrefix(r.URI, "omni://docs/")
		got, err := mcpGuide(context.Background(), page)
		if err != nil || got != r.Text {
			t.Errorf("guide(%s) differs from resource (err %v)", page, err)
		}
	}
	def, _ := mcpGuide(context.Background(), "")
	if def != res[0].Text {
		t.Error("default page is not schema-dsl")
	}
	if _, err := mcpGuide(context.Background(), "nope"); err == nil {
		t.Error("unknown page accepted")
	}
}

func TestMCPEndpointListsEightTools(t *testing.T) {
	srv := mcpServer(&mcpTools{guide: mcpGuide}, mcpResources())
	h := mcpHandler(srv)
	rpc := func(body string) map[string]any {
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	tools := rpc(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)["result"].(map[string]any)["tools"].([]any)
	var names []string
	for _, x := range tools {
		names = append(names, x.(map[string]any)["name"].(string))
	}
	if got := strings.Join(names, ","); got != "schema_get,schema_plan,schema_apply,query,mutate,schema_guide,app_upload,app_publish" {
		t.Errorf("tools = %s", got)
	}
	read := rpc(`{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"omni://docs/schema-dsl"}}`)
	text := read["result"].(map[string]any)["contents"].([]any)[0].(map[string]any)["text"].(string)
	guide := rpc(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"schema_guide","arguments":{}}}`)
	gtext := guide["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if text == "" || text != gtext {
		t.Error("schema_guide text differs from the schema-dsl resource")
	}
}

// A mutation over /mcp with an OAuth token is attributed to the client the
// person approved, not to whatever name the session announced.
func TestMCPMutationNamesTheTokenClient(t *testing.T) {
	var ip, src, msg string
	tools := &mcpTools{guide: mcpGuide, exec: func(ctx context.Context, q string, v map[string]any) *graphql.Result {
		ip, src, msg = engine.AuditProvenance(ctx)
		return &graphql.Result{Data: map[string]any{"createX": map[string]any{"id": "1"}}}
	}}
	h := mcpHandler(mcpServer(tools, mcpResources()))
	rpc := func(user auth.User, session, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		r.RemoteAddr = "203.0.113.9:1234"
		if session != "" {
			r.Header.Set(mcp.SessionHeader, session)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), user)))
		return w
	}
	oauthUser := auth.User{ID: "u1", Kind: "human", Client: "Claude Desktop"}
	init := rpc(oauthUser, "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"self-declared"}}}`)
	session := init.Header().Get(mcp.SessionHeader)
	call := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"mutate","arguments":{"query":"mutation { createX { id } }"}}}`
	if w := rpc(oauthUser, session, call); w.Code != 200 {
		t.Fatalf("call: %d %s", w.Code, w.Body)
	}
	if src != "mcp" || msg != "client: Claude Desktop" || ip != "203.0.113.9:1234" {
		t.Errorf("OAuth caller: source=%q message=%q ip=%q", src, msg, ip)
	}
	// An API-key caller keeps the session-name fallback.
	rpc(auth.User{ID: "u1", Kind: "human"}, session, call)
	if msg != "client: self-declared" {
		t.Errorf("API-key caller message = %q", msg)
	}
}

// A body over the limit is refused by name through mcpHandler and no tool
// runs; a body at the limit is dispatched.
func TestMCPHandlerBodyLimit(t *testing.T) {
	calls := 0
	srv := &mcp.Server{Tools: []mcp.Tool{{Name: "count", Call: func(context.Context, json.RawMessage) (string, error) {
		calls++
		return "ok", nil
	}}}}
	h := mcpHandler(srv)
	pad := func(n int) string {
		base := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"count"}}`
		return base + strings.Repeat(" ", n-len(base))
	}
	do := func(body string) map[string]any {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body)))
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %q: %v", w.Body.String(), err)
		}
		return out
	}
	out := do(pad(mcp.MaxBody + 1))
	e, _ := out["error"].(map[string]any)
	if e == nil || e["message"] != "request body exceeds 4194304 bytes" || out["id"] != nil || calls != 0 {
		t.Fatalf("over limit: out=%v calls=%d", out, calls)
	}
	if out = do(pad(mcp.MaxBody)); out["error"] != nil || calls != 1 {
		t.Fatalf("at limit: out=%v calls=%d", out, calls)
	}
}

// schema_get needs neither the plan nor the apply route: it answers when the
// schema server is nil, while plan and apply stay unavailable.
func TestMCPSchemaGetWithoutSchemaServer(t *testing.T) {
	read := func(context.Context, string) (string, *schemaFailure) { return "table T {}", nil }
	tools := newMCPTools(nil, nil, serverConfig{}, read)
	ctx := context.Background()
	var get mcp.Tool
	for _, tl := range tools.list() {
		if tl.Name == "schema_get" {
			get = tl
		}
	}
	out, err := get.Call(ctx, json.RawMessage(`{}`))
	if err != nil || out != "table T {}" {
		t.Fatalf("schema_get = %q, %v", out, err)
	}
	if tools.plan != nil || tools.apply != nil {
		t.Error("plan/apply wired without a schema server")
	}
}

// The table pages render from a small schema: a plain table (Groups), a
// table with an enum (Authors), and a @scoped table with an enum and foreign
// keys (Posts).
const mcpGuideTablesDSL = `
table Groups {
  id uuid pk default(gen_random_uuid())
  name text filter "group name"
}

table Users {
  id uuid pk default(gen_random_uuid())
  email text unique filter
}

table Authors {
  id uuid pk default(gen_random_uuid())
  email text unique filter "login email"
  name text ? filter
  kind enum(writer, editor) default('writer') filter
}

table Posts {
  id uuid pk default(gen_random_uuid())
  group_id uuid ->Groups.id
  author_id uuid ? ->Authors.id inverse(posts)
  title text filter "headline"
  status enum(draft, published) filter
  created_at timestamptz ? sort

  @scoped
}

table Notes {
  id uuid pk default(gen_random_uuid())
  recipient_id uuid ->Users.id
  body text filter

  @personal(recipient_id)
}

table Tickets {
  id uuid pk default(gen_random_uuid())
  group_id uuid ->Groups.id
  title text filter
  owner_user_id uuid ->Users.id
  state_id uuid ? filter

  @scoped
}

ticket Designs {
  name text filter
  design_kind enum(widget,card,page) filter
}
`

// mcpGuideStubDS answers the generated resolvers with empty results (echoing
// inserts) so the table-page examples execute, not just parse.
type mcpGuideStubDS struct{}

func (mcpGuideStubDS) List(ctx context.Context, t ir.TableDef, cols []string, opt engine.ListOptions) ([]map[string]any, error) {
	return []map[string]any{}, nil
}

func (mcpGuideStubDS) GetByID(ctx context.Context, t ir.TableDef, cols []string, id any) (map[string]any, error) {
	// Typed ticket creates read back through the kind's view, which a
	// stateless stub has no rows for. Return a stub row carrying the
	// requested id so those examples execute instead of failing as
	// "not visible through its view". Plain-table byID examples (none
	// in the guide) would simply resolve to this stub row too. A nil
	// id (no ltree hook in this harness to mint one) becomes the stub
	// UUID so a non-nullable id still resolves.
	if id == nil || strings.TrimSpace(fmt.Sprint(id)) == "" || strings.TrimSpace(fmt.Sprint(id)) == "<nil>" {
		id = "00000000-0000-0000-0000-000000000001"
	}
	row := map[string]any{}
	for _, c := range cols {
		if f, ok := t.FieldsByName[c]; ok {
			if f.Name == "id" {
				row[c] = id
				continue
			}
			if f.Nullable {
				row[c] = nil
				continue
			}
			row[c] = mcpGuideStubValue(*f)
			continue
		}
		row[c] = nil
	}
	if _, ok := row["id"]; !ok {
		row["id"] = id
	}
	return row, nil
}

func (mcpGuideStubDS) ListByForeignKey(ctx context.Context, t ir.TableDef, cols []string, fkCol string, fkValue any) ([]map[string]any, error) {
	return []map[string]any{}, nil
}

func (mcpGuideStubDS) LookupByIDs(ctx context.Context, t ir.TableDef, cols []string, ids []any) ([]map[string]any, error) {
	return []map[string]any{}, nil
}

func (mcpGuideStubDS) Insert(ctx context.Context, t ir.TableDef, values map[string]any, returningCols []string) (map[string]any, error) {
	row := map[string]any{}
	for _, c := range returningCols {
		if v, ok := values[c]; ok {
			row[c] = v
			continue
		}
		if f, ok := t.FieldsByName[c]; !ok || f.Nullable {
			row[c] = nil
			continue
		}
		row[c] = mcpGuideStubValue(*t.FieldsByName[c])
	}
	return row, nil
}

func (mcpGuideStubDS) Update(ctx context.Context, t ir.TableDef, id any, values map[string]any, returningCols []string) (map[string]any, error) {
	// Echo like an insert so the update examples execute; the id the
	// caller addressed is always present in the row.
	if _, ok := values["id"]; !ok {
		values = maps.Clone(values)
		values["id"] = id
	}
	return mcpGuideStubDS{}.Insert(ctx, t, values, returningCols)
}

func (mcpGuideStubDS) Delete(ctx context.Context, t ir.TableDef, id any) error {
	return nil
}

func (mcpGuideStubDS) Aggregate(ctx context.Context, t ir.TableDef, numericCols, orderableCols []string, opt engine.ListOptions) (map[string]any, error) {
	return map[string]any{"count": 0}, nil
}

func (mcpGuideStubDS) GroupBy(ctx context.Context, t ir.TableDef, byCols, numericCols, orderableCols []string, opt engine.ListOptions) ([]map[string]any, error) {
	return []map[string]any{}, nil
}

func mcpGuideStubValue(f ir.FieldDef) any {
	switch f.Type.Base {
	case "int":
		return 0
	case "decimal":
		return 0.0
	case "bool":
		return false
	case "uuid":
		return "00000000-0000-0000-0000-000000000001"
	case "date":
		return "2026-01-02"
	case "time":
		return "15:04:05"
	case "timestamptz":
		return time.Now().UTC()
	case "jsonb":
		return map[string]any{}
	case "ltree":
		return "root.stub"
	case "vector":
		return []any{0.5}
	case "enum":
		if len(f.Type.EnumValues) > 0 {
			return f.Type.EnumValues[0]
		}
		return "stub"
	default:
		return "stub"
	}
}

// mcpGuideExamples extracts the ```graphql blocks from a table page.
func mcpGuideExamples(t *testing.T, page string) []string {
	t.Helper()
	var out []string
	for _, chunk := range strings.Split(page, "```graphql") {
		i := strings.Index(chunk, "```")
		if i < 0 {
			continue
		}
		if ex := strings.TrimSpace(chunk[:i]); ex != "" {
			out = append(out, ex)
		}
	}
	return out
}

func TestMCPGuideTableExamplesValidate(t *testing.T) {
	read := func(context.Context, string) (string, *schemaFailure) { return mcpGuideTablesDSL, nil }
	tools := &mcpTools{guide: makeGuide(read), readDSL: read}
	parsed, err := schemaops.Parse([]byte(mcpGuideTablesDSL))
	if err != nil {
		t.Fatalf("parse test DSL: %v", err)
	}
	schema, err := engine.BuildGraphQLSchema(parsed, mcpGuideStubDS{}, nil, engine.NewHooks())
	if err != nil {
		t.Fatalf("build schema: %v", err)
	}
	for _, table := range []string{"Groups", "Users", "Authors", "Posts", "Notes", "Tickets", "Designs"} {
		page, err := call(t, tools, mcpCtx(""), "schema_guide", `{"page":"table:`+table+`"}`)
		if err != nil {
			t.Fatalf("table:%s: %v", table, err)
		}
		blocks := mcpGuideExamples(t, page)
		if len(blocks) != 4 {
			t.Fatalf("table:%s: %d examples, want 4:\n%s", table, len(blocks), page)
		}
		for _, q := range blocks {
			res := graphql.Do(graphql.Params{Schema: schema, RequestString: q, Context: context.Background()})
			if res.HasErrors() {
				t.Errorf("table:%s: example does not validate: %s: %v", table, q, res.Errors)
			}
		}
	}
	page, err := call(t, tools, mcpCtx(""), "schema_guide", `{"page":"table:Posts"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"groupId: UUID, optional (set by the server), -> Groups.id",
		"authorId: UUID, optional",
		"title: String, required",
		"status: enum(draft, published), required",
		"filterable", "sortable",
		"@scoped", "group_id",
		"server fills it when you belong to exactly one group",
		"relation field: author",
		"createPosts", "updatePosts", "deletePosts", "posts(filter:",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("table:Posts lacks %q", want)
		}
	}
	authors, err := call(t, tools, mcpCtx(""), "schema_guide", `{"page":"table:Authors"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"inverse field: posts",
		"from Posts.author_id",
	} {
		if !strings.Contains(authors, want) {
			t.Errorf("table:Authors lacks %q:\n%s", want, authors)
		}
	}
	designs, err := call(t, tools, mcpCtx(""), "schema_guide", `{"page":"table:Designs"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"groupId: UUID, optional (set by the server)",
		"ownerUserId: UUID, optional (set by the server)",
		"title: String, required",
		"name: String, required",
		"designKind: enum(widget, card, page), required",
	} {
		if !strings.Contains(designs, want) {
			t.Errorf("table:Designs lacks %q", want)
		}
	}
	blocks := mcpGuideExamples(t, designs)
	var createEx string
	for _, b := range blocks {
		if strings.Contains(b, "createDesigns") {
			createEx = b
		}
	}
	if createEx == "" {
		t.Fatal("table:Designs has no createDesigns example")
	}
	for _, want := range []string{"title:", "name:", "designKind:"} {
		if !strings.Contains(createEx, want) {
			t.Errorf("createDesigns example lacks %q:\n%s", want, createEx)
		}
	}
	for _, notWant := range []string{"groupId", "ownerUserId"} {
		if strings.Contains(createEx, notWant) {
			t.Errorf("createDesigns example should omit stamped %q:\n%s", notWant, createEx)
		}
	}
	notes, err := call(t, tools, mcpCtx(""), "schema_guide", `{"page":"table:Notes"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"recipientId: UUID, required",
		"@personal(recipient_id)",
		"the server sets the owner",
		"createNotes", "updateNotes", "deleteNotes",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("table:Notes lacks %q", want)
		}
	}
}

func TestMCPGuideTablesPage(t *testing.T) {
	read := func(context.Context, string) (string, *schemaFailure) { return mcpGuideTablesDSL, nil }
	tools := &mcpTools{guide: makeGuide(read), readDSL: read}
	ctx := mcpCtx("")
	page, err := call(t, tools, ctx, "schema_guide", `{"page":"tables"}`)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(page), "\n")
	seen := map[string]bool{}
	for _, l := range lines[1:] {
		name := strings.SplitN(l, ":", 2)[0]
		name = strings.SplitN(name, " ", 2)[0]
		seen[name] = true
	}
	for _, want := range []string{"Groups", "Users", "Authors", "Posts", "Notes", "Tickets", "Designs"} {
		if !seen[want] {
			t.Errorf("tables page lacks a line for %s:\n%s", want, page)
		}
	}
	lower, err := call(t, tools, ctx, "schema_guide", `{"page":"table:posts"}`)
	if err != nil {
		t.Fatalf("lowercase lookup: %v", err)
	}
	upper, err := call(t, tools, ctx, "schema_guide", `{"page":"table:Posts"}`)
	if err != nil {
		t.Fatal(err)
	}
	if lower != upper {
		t.Error("table:posts differs from table:Posts")
	}
	_, err = call(t, tools, ctx, "schema_guide", `{"page":"table:Nope"}`)
	if err == nil {
		t.Fatal("unknown table accepted")
	}
	for _, want := range []string{"Groups", "Users", "Authors", "Posts", "Notes", "Tickets", "Designs"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("unknown-table error does not list %s: %v", want, err)
		}
	}
}
