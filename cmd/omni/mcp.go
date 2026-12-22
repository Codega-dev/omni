package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"example.com/omni/docs"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/mcp"
)

// mcpInstructions is what the server tells a connecting model about itself.
// It names no plugin that may not be installed.
const mcpInstructions = `omni is a schema-driven datastore. Tools: schema_get reads the schema DSL; schema_plan dry-runs a fragment; schema_apply applies it; query reads rows (GraphQL); mutate writes rows; schema_guide returns the reference pages. Read the omni://docs/schema-dsl resource (or schema_guide) before writing DSL. Always schema_plan before schema_apply. Your tables live in your group's fragment and are named <handle>_<Table>. If a search_* tool is listed, use it for questions about this deployment's data before guessing. To give someone a screen, write a saved view and read omni://docs/saved-views first. For one table's fields and examples call schema_guide with page table:<Name>; ticket-recipes covers filing, commenting and moving tickets. This server changes data, tables and views; it does not write application code. To put an already built web app on this server call app_upload, PUT each file to the address it returns, then call app_publish. Generated programs must sign the user in and never embed an API key or this session's token.`

// mcpServer builds omni's MCP endpoint: the protocol server over the fixed
// tool set. It is a second wire format over the engine, like the OpenAI
// shape on /v1/chat/completions — not a plugin. Plugin tools (any plugin's,
// mci's included) are listed beside the engine tools.
func mcpServer(tools *mcpTools, resources []mcp.Resource) *mcp.Server {
	set := withTokenClient(tools.list())
	return &mcp.Server{
		Name:         "omni",
		Version:      "1",
		Instructions: mcpInstructions,
		Tools:        set,
		Resources:    resources,
		ToolsFor: func(ctx context.Context) []mcp.Tool {
			return append(append([]mcp.Tool(nil), set...), withTokenClient(tools.pluginTools(ctx))...)
		},
	}
}

// withTokenClient makes a tool call's client name the OAuth token's "client"
// claim when the caller presented one: the claim is what the person approved
// at consent, so it outranks the free-text name an MCP session announces in
// initialize (which is all an API-key caller has).
func withTokenClient(tools []mcp.Tool) []mcp.Tool {
	out := make([]mcp.Tool, len(tools))
	for i, t := range tools {
		call := t.Call
		t.Call = func(ctx context.Context, args json.RawMessage) (string, error) {
			if u, ok := auth.UserFromContext(ctx); ok && u.Client != "" {
				ctx = mcp.WithClientName(ctx, u.Client)
			}
			return call(ctx, args)
		}
		out[i] = t
	}
	return out
}

// mcpHandler is the POST /mcp handler: the request rides in the tool
// context so the schema tools meet the same bearer gate as the HTTP routes.
//
// **invariant:** no fresh sign-in travels over MCP. A request carrying a
// signing proof is refused rather than run without it, and the relay tools use
// (PluginHTTPHandler.Call) cannot vouch for one.
func mcpHandler(srv *mcp.Server) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values(engine.SigningProofHeader)) > 0 {
			http.Error(w, "a signing proof is not accepted on /mcp: a person signs in their own client", http.StatusBadRequest)
			return
		}
		ctx := context.WithValue(r.Context(), mcpRequestKey{}, r)
		if r.Body != nil {
			raw, err := mcp.ReadBody(r.Body)
			if err != nil {
				mcp.WriteBodyError(w, err)
				return
			}
			var env struct {
				Method string `json:"method"`
			}
			if json.Unmarshal(raw, &env) == nil && env.Method == "tools/call" {
				ctx = context.WithValue(ctx, mcpCallKey{}, true)
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		srv.ServeHTTP(w, r.WithContext(ctx))
	})
}

// newMCPTools wires the live tools over the engine and the schema server.
// ss may be nil when the schema routes are disabled.
func newMCPTools(eng *engine.Engine, ss *schemaServer, cfg serverConfig, args ...any) *mcpTools {
	var readDSL func(context.Context, string) (string, *schemaFailure)
	var pub *appPublisher
	for _, a := range args {
		switch v := a.(type) {
		case func(context.Context, string) (string, *schemaFailure):
			readDSL = v
		case *appPublisher:
			pub = v
		}
	}
	t := &mcpTools{schema: ss, exec: eng.Execute, limit: cfg.MCPResultLimit, guide: makeGuide(readDSL), readDSL: readDSL}
	if pub != nil {
		t.publisher = pub
		t.appPublisher = pub
		t.apps = pub
	}
	if ss != nil {
		t.plan = ss.plan
		t.apply = ss.apply
		t.audit = func(ctx context.Context, e adminAuditEvent) { auditAdmin(ctx, ss.ddl, nil, e) }
	}
	return t
}

// mcpPages are the embedded reference pages, in the order resources/list
// names them; the first is the schema_guide default.
var mcpPages = []struct{ name, desc string }{
	{"schema-dsl", "The schema DSL: tables, fields, directives, fragments"},
	{"queries-and-filtering", "Reading rows: queries, filters, ordering, pagination"},
	{"mutations", "Writing rows: create, update, delete, bulk and events"},
	{"user-tables", "Tables a group declares in its own fragment"},
	{"saved-views", "Saved views: writing a screen garnish opens, and publishing it"},
	{"ticket-recipes", "Tickets: filing, commenting and moving tickets"},
}

func mcpPageText(page string) (string, error) {
	b, err := docs.Pages.ReadFile("kb/" + page + ".md")
	if err != nil {
		return "", fmt.Errorf("unknown page %q", page)
	}
	return string(b), nil
}

// mcpGuide returns a reference page ("" means schema-dsl): the same text
// resources/read serves, for clients without resource support.
func mcpGuide(_ context.Context, page string) (string, error) {
	if page == "" {
		page = mcpPages[0].name
	}
	known := false
	for _, p := range mcpPages {
		known = known || p.name == page
	}
	if !known {
		names := make([]string, len(mcpPages))
		for i, p := range mcpPages {
			names[i] = p.name
		}
		return "", fmt.Errorf("unknown page %q; pages: %s", page, strings.Join(names, ", "))
	}
	return mcpPageText(page)
}

// mcpResources lists the reference pages as omni://docs/<page> resources.
func mcpResources() []mcp.Resource {
	var out []mcp.Resource
	for _, p := range mcpPages {
		text, err := mcpPageText(p.name)
		if err != nil {
			continue
		}
		out = append(out, mcp.Resource{URI: "omni://docs/" + p.name, Name: p.name, Description: p.desc, MIMEType: "text/markdown", Text: text})
	}
	return out
}
